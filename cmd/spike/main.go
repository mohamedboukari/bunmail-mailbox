// Command spike is the throwaway go-imap v2 experiment for issue #1: one
// in-memory test mailbox served over TLS, so real mail apps can be pointed at
// it. It exists to judge the server side of go-imap v2 and is not production
// code: nothing here is meant to survive (see docs/spikes/0001-go-imap-v2.md).
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// spikeUser is the one test account.
const spikeUser = "test@example.com"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("spike failed", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	addr := flag.String("addr", "127.0.0.1:1993", "host:port for the TLS listener")
	host := flag.String("host", "localhost", "extra host name or IP to put in the self-signed certificate")
	deliverEvery := flag.Duration("deliver-every", 30*time.Second, "how often a new message lands in INBOX (0 turns it off)")
	debug := flag.Bool("debug", false, "dump the raw IMAP traffic to stderr (includes the password)")
	flag.Parse()

	// A fresh password per run, so the spike never has a credential in code.
	secret := make([]byte, 12)
	if _, err := rand.Read(secret); err != nil {
		return fmt.Errorf("generate password: %w", err)
	}
	password := hex.EncodeToString(secret)

	cert, err := selfSignedCert(*host)
	if err != nil {
		return err
	}
	server, user, err := newSpikeServer(password, &cert, logger)
	if err != nil {
		return err
	}
	if *debug {
		// Options are read when a connection starts, so this is still in time.
		server.options.DebugWriter = os.Stderr
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listener, err := tls.Listen("tcp", *addr, server.options.TLSConfig)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	// The password is printed on purpose: this is a local test account that
	// lives for one run.
	fmt.Fprintf(os.Stderr, "\nIMAP over TLS on %s\n  user:     %s\n  password: %s\n  (self-signed certificate: accept it in the mail app)\n\n",
		listener.Addr(), spikeUser, password)

	if *deliverEvery > 0 {
		go deliverLoop(ctx, user, *deliverEvery, logger)
	}

	served := make(chan error, 1)
	go func() { served <- server.imap.Serve(listener) }()

	select {
	case err := <-served:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
		// go-imap v2 has no graceful shutdown: Close drops every connection.
		if err := server.imap.Close(); err != nil {
			return fmt.Errorf("close: %w", err)
		}
		return nil
	}
}

// spikeServer keeps the go-imap server next to the options it was built
// with, because imapserver.Server does not expose them.
type spikeServer struct {
	imap    *imapserver.Server
	options *imapserver.Options
}

// newSpikeServer builds the in-memory backend (go-imap's own imapmemserver)
// with one user, the standard folders and a few messages.
func newSpikeServer(password string, cert *tls.Certificate, logger *slog.Logger) (*spikeServer, *imapmemserver.User, error) {
	user := imapmemserver.NewUser(spikeUser, password)

	folders := &folderList{special: map[string]imap.MailboxAttr{
		"Sent":    imap.MailboxAttrSent,
		"Drafts":  imap.MailboxAttrDrafts,
		"Trash":   imap.MailboxAttrTrash,
		"Junk":    imap.MailboxAttrJunk,
		"Archive": imap.MailboxAttrArchive,
	}}
	for _, name := range []string{"INBOX", "Sent", "Drafts", "Trash", "Junk", "Archive"} {
		if err := user.Create(name, nil); err != nil {
			return nil, nil, fmt.Errorf("create %s: %w", name, err)
		}
		folders.add(name)
	}
	for i := 1; i <= 3; i++ {
		if err := deliver(user, fmt.Sprintf("Seed message %d", i)); err != nil {
			return nil, nil, err
		}
	}

	backend := imapmemserver.New()
	backend.AddUser(user)

	options := &imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			session, ok := backend.NewSession().(imapserver.SessionIMAP4rev2)
			if !ok {
				return nil, nil, errors.New("imapmemserver session does not implement IMAP4rev2")
			}
			return &spikeSession{SessionIMAP4rev2: session, folders: folders}, nil, nil
		},
		// Everything the MVP list in docs/plan.md needs from the library.
		// IDLE, ENABLE, UNSELECT and SASL-IR are always on in go-imap.
		Caps: imap.CapSet{
			imap.CapIMAP4rev1:    {},
			imap.CapIMAP4rev2:    {},
			imap.CapNamespace:    {},
			imap.CapUIDPlus:      {},
			imap.CapMove:         {},
			imap.CapESearch:      {},
			imap.CapListExtended: {},
			imap.CapListStatus:   {},
			imap.CapStatusSize:   {},
			imap.CapSpecialUse:   {},
		},
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{*cert},
			MinVersion:   tls.VersionTLS12,
		},
		Logger: slogPrintf{logger},
	}
	return &spikeServer{imap: imapserver.New(options), options: options}, user, nil
}

// folderList is the set of folder names with their SPECIAL-USE attribute.
// imapmemserver drops the special use it is given at CREATE and offers no way
// to list its folders from outside, so the spike keeps its own list.
type folderList struct {
	mutex   sync.Mutex
	names   []string
	special map[string]imap.MailboxAttr
}

func (f *folderList) add(name string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if !slices.Contains(f.names, name) {
		f.names = append(f.names, name)
	}
}

func (f *folderList) remove(name string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.names = slices.DeleteFunc(f.names, func(n string) bool { return n == name })
}

func (f *folderList) snapshot() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return slices.Clone(f.names)
}

// spikeSession is the imapmemserver session with LIST replaced, which is the
// one part a real backend has to do differently: mail apps find Sent, Trash
// and the others through SPECIAL-USE attributes, and several of them only
// send a plain LIST, so the attributes are returned on every LIST and not
// only when RETURN (SPECIAL-USE) asks for them.
type spikeSession struct {
	imapserver.SessionIMAP4rev2
	folders *folderList
}

// List implements imapserver.Session.
func (s *spikeSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	if len(patterns) == 0 {
		// LIST "" "" only asks for the hierarchy delimiter.
		return s.SessionIMAP4rev2.List(w, ref, patterns, options)
	}
	for _, name := range s.folders.snapshot() {
		matches := slices.ContainsFunc(patterns, func(pattern string) bool {
			return imapserver.MatchList(name, '/', ref, pattern)
		})
		special, isSpecial := s.folders.special[name]
		if !matches || (options.SelectSpecialUse && !isSpecial) {
			continue
		}

		// Every folder counts as subscribed, so apps that only show
		// subscribed folders (LSUB) see them all.
		data := imap.ListData{Mailbox: name, Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrSubscribed}}
		if isSpecial {
			data.Attrs = append(data.Attrs, special)
		}
		if options.ReturnStatus != nil {
			status, err := s.Status(name, options.ReturnStatus)
			if err != nil {
				return err
			}
			data.Status = status
		}
		if err := w.WriteList(&data); err != nil {
			return err
		}
	}
	return nil
}

// Create implements imapserver.Session.
func (s *spikeSession) Create(mailbox string, options *imap.CreateOptions) error {
	if err := s.SessionIMAP4rev2.Create(mailbox, options); err != nil {
		return err
	}
	s.folders.add(strings.TrimRight(mailbox, "/"))
	return nil
}

// Delete implements imapserver.Session.
func (s *spikeSession) Delete(mailbox string) error {
	if err := s.SessionIMAP4rev2.Delete(mailbox); err != nil {
		return err
	}
	s.folders.remove(mailbox)
	return nil
}

// Rename implements imapserver.Session.
func (s *spikeSession) Rename(mailbox, newName string, options *imap.RenameOptions) error {
	if err := s.SessionIMAP4rev2.Rename(mailbox, newName, options); err != nil {
		return err
	}
	s.folders.remove(mailbox)
	s.folders.add(newName)
	return nil
}

// slogPrintf adapts slog to the Printf-only logger go-imap accepts.
type slogPrintf struct{ logger *slog.Logger }

// Printf implements imapserver.Logger.
func (l slogPrintf) Printf(format string, args ...any) {
	l.logger.Warn("go-imap", "message", fmt.Sprintf(format, args...))
}

// deliverLoop drops a new message into INBOX at every tick, to watch IDLE
// push it to a connected mail app.
func deliverLoop(ctx context.Context, user *imapmemserver.User, every time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := deliver(user, fmt.Sprintf("New mail %d", n)); err != nil {
				logger.ErrorContext(ctx, "deliver failed", "error", err)
				continue
			}
			logger.InfoContext(ctx, "delivered a message to INBOX", "number", n)
		}
	}
}

// deliver appends one small message to INBOX, as ingest will do.
func deliver(user *imapmemserver.User, subject string) error {
	raw := testMessage(subject)
	if _, err := user.Append("INBOX", bytes.NewReader(raw), &imap.AppendOptions{Time: time.Now()}); err != nil {
		return fmt.Errorf("deliver %q: %w", subject, err)
	}
	return nil
}

// testMessage builds a minimal RFC 5322 message with CRLF line endings.
func testMessage(subject string) []byte {
	now := time.Now()
	return fmt.Appendf(nil, "From: Spike <spike@example.com>\r\n"+
		"To: Test <%s>\r\n"+
		"Subject: %s\r\n"+
		"Date: %s\r\n"+
		"Message-ID: <%d@spike.example.com>\r\n"+
		"MIME-Version: 1.0\r\n"+
		"Content-Type: text/plain; charset=utf-8\r\n"+
		"\r\n"+
		"Hello from the go-imap v2 spike.\r\n",
		spikeUser, subject, now.Format(time.RFC1123Z), now.UnixNano())
}

// selfSignedCert makes a one day certificate for localhost, 127.0.0.1 and
// the given extra host.
func selfSignedCert(host string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate serial: %w", err)
	}

	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "bunmail-mailbox spike"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = append(template.IPAddresses, ip)
	} else if host != "" && host != "localhost" {
		template.DNSNames = append(template.DNSNames, host)
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("create certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, errors.Join(errors.New("parse certificate"), err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}
