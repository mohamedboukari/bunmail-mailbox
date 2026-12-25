package imapserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

const (
	testAddress  = "alice@example.com"
	testPassword = "test-password-not-a-real-one"
)

// connectionsPerClient is the limit for one client in the tests.
const connectionsPerClient = 10

var testLogin = users.Login{UserID: 7, AppPasswordID: 9}

// fakeAccounts knows one user.
type fakeAccounts struct {
	mutex sync.Mutex
	// down is returned by every call when it is set.
	down    error
	revoked bool
	checks  int
	// locked refuses every login when it is set. repeated is the password that
	// was wrong a moment ago.
	locked   *users.LockedError
	repeated string
	// clients has the client of each login.
	clients []netip.Prefix
}

func (f *fakeAccounts) set(change func(*fakeAccounts)) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	change(f)
}

func (f *fakeAccounts) Authenticate(ctx context.Context, client netip.Prefix, address, password string) (users.Login, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if _, limited := ctx.Deadline(); !limited {
		return users.Login{}, errors.New("no time limit")
	}
	f.clients = append(f.clients, client)
	switch {
	case f.down != nil:
		return users.Login{}, f.down
	case f.locked != nil:
		return users.Login{}, f.locked
	case f.repeated != "" && password == f.repeated:
		return users.Login{}, users.ErrRepeatedLogin
	}
	if address != testAddress || password != testPassword {
		return users.Login{}, users.ErrBadLogin
	}
	return testLogin, nil
}

func (f *fakeAccounts) LoginActive(_ context.Context, login users.Login) (bool, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.checks++
	return !f.revoked && login == testLogin, f.down
}

// fakeFolders has the folder INBOX when it was given one, or fails.
type fakeFolders struct {
	down  error
	inbox mailboxes.Status
}

func (f *fakeFolders) List(context.Context, int64) ([]mailboxes.Mailbox, error) {
	return nil, f.down
}

func (f *fakeFolders) Status(context.Context, int64, string) (mailboxes.Status, error) {
	if f.down != nil {
		return mailboxes.Status{}, f.down
	}
	if f.inbox.ID == 0 {
		return mailboxes.Status{}, mailboxes.ErrNoMailbox
	}
	return f.inbox, nil
}

// fakeMessages has one message with UID 1, or fails.
type fakeMessages struct {
	mutex   sync.Mutex
	down    error
	message messages.Message
	raw     messages.Raw
	// flagged is set after the message got other flags, gone after it was
	// removed, and listDown while the lists of messages cannot be read.
	flagged, gone, listDown bool
	// diskFull makes an upload fail, and appended has the size of each one that
	// did not.
	diskFull bool
	appended []int64
	// slow is how long it takes to look for changes, and looks counts that.
	slow  time.Duration
	looks int
	// signals has the channel of each watcher.
	signals []chan struct{}
}

func (f *fakeMessages) set(change func(*fakeMessages)) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	change(f)
}

func (f *fakeMessages) UIDs(context.Context, int64, int64) ([]uint32, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if f.listDown {
		return nil, errors.New("query was cancelled")
	}
	if f.gone {
		return nil, f.down
	}
	return []uint32{1}, f.down
}

// Changes has the arrival of the message as MODSEQ 1, and its end as 3.
func (f *fakeMessages) Changes(_ context.Context, _, _, since int64) (messages.Changes, error) {
	f.mutex.Lock()
	f.looks++
	slow := f.slow
	f.mutex.Unlock()
	time.Sleep(slow)
	f.mutex.Lock()
	defer f.mutex.Unlock()
	switch {
	case f.down != nil:
		return messages.Changes{}, f.down
	case f.gone:
		return messages.Changes{ModSeq: 3}, nil
	case f.flagged && since < 2:
		return messages.Changes{ModSeq: 2, Count: 1, Messages: []messages.MessageFlags{{UID: 1}}}, nil
	case since == 0:
		return messages.Changes{ModSeq: 1, Count: 1, Messages: []messages.MessageFlags{{UID: 1}}}, nil
	default:
		return messages.Changes{ModSeq: since}, nil
	}
}

func (f *fakeMessages) Deleted(ctx context.Context, userID, mailboxID int64) ([]uint32, error) {
	return f.UIDs(ctx, userID, mailboxID)
}

// Expunge always fails, like ChangeFlags.
func (*fakeMessages) Expunge(context.Context, int64, int64, []uint32) ([]uint32, error) {
	return nil, errors.New("database is read-only")
}

// ChangeFlags always fails, as with a database that can only be read.
func (*fakeMessages) ChangeFlags(context.Context, int64, int64, []uint32, messages.FlagChange) (messages.FlagResult, error) {
	return messages.FlagResult{}, errors.New("database is read-only")
}

func (f *fakeMessages) Watch(int64) (changed <-chan struct{}, stop func()) {
	signal := make(chan struct{}, 1)
	f.set(func(f *fakeMessages) { f.signals = append(f.signals, signal) })
	return signal, func() {
		f.set(func(f *fakeMessages) {
			f.signals = slices.DeleteFunc(f.signals, func(other chan struct{}) bool { return other == signal })
		})
	}
}

// signal tells every watcher that something changed.
func (f *fakeMessages) signal() {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for _, signal := range f.signals {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
}

// Save reads the message in pieces, or fails like a full disk.
func (f *fakeMessages) Save(_ context.Context, raw io.Reader) (messages.Blob, error) {
	f.mutex.Lock()
	full := f.diskFull
	f.mutex.Unlock()
	if full {
		return messages.Blob{}, errors.New("no space left on device")
	}
	size, err := io.Copy(io.Discard, raw)
	return messages.Blob{Size: size}, err
}

func (f *fakeMessages) Append(_ context.Context, _, _ int64, upload *messages.Upload) (uint32, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if f.down != nil {
		return 0, f.down
	}
	f.appended = append(f.appended, upload.Blob.Size)
	return 2, nil
}

// Copy and Move always fail, like ChangeFlags.
func (*fakeMessages) Copy(context.Context, int64, int64, int64, []uint32) (messages.Copied, error) {
	return messages.Copied{}, errors.New("database is read-only")
}

func (f *fakeMessages) Move(ctx context.Context, userID, source, target int64, uids []uint32) (messages.Copied, error) {
	return f.Copy(ctx, userID, source, target, uids)
}

func (f *fakeMessages) Get(context.Context, int64, int64, []uint32) ([]messages.Message, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return []messages.Message{f.message}, f.down
}

func (f *fakeMessages) Open(context.Context, *messages.Message) (messages.Raw, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if f.raw == nil {
		return nil, errors.New("disk is down")
	}
	return f.raw, nil
}

// syncBuffer is a log the test reads while the server writes it.
type syncBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.String()
}

func newTestLogger(logs *syncBuffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// writeCertificate stores a new certificate with this serial number.
func writeCertificate(t *testing.T, certFile, keyFile string, serial int64) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		// Wide enough for the clock of synctest, which starts in 2000.
		NotBefore:   time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:    time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}
	for file, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: cert},
		keyFile:  {Type: "PRIVATE KEY", Bytes: private},
	} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}
}

// testServer is a running Server.
type testServer struct {
	accounts *fakeAccounts
	logs     *syncBuffer
	stop     context.CancelFunc
	// served receives what Serve returned.
	served chan error
}

// start serves one fake user on listener, with room for a number of
// connections.
func start(t *testing.T, listener net.Listener, connections int) *testServer {
	t.Helper()
	accounts := &fakeAccounts{}
	running := startWith(t, Services{Accounts: accounts, Folders: &fakeFolders{}, Messages: &fakeMessages{}}, listener, connections)
	running.accounts = accounts
	return running
}

// startWith serves on listener with the given services.
func startWith(t *testing.T, services Services, listener net.Listener, connections int) *testServer {
	t.Helper()
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeCertificate(t, certFile, keyFile, 1)
	running := &testServer{logs: &syncBuffer{}, served: make(chan error, 1)}
	logger := newTestLogger(running.logs)
	server, err := NewServer(Options{TLSCertFile: certFile, TLSKeyFile: keyFile}, services, logger)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	server.connections = newConnections(connections, connectionsPerClient)
	ctx, stop := context.WithCancel(t.Context())
	running.stop = stop
	t.Cleanup(stop)
	go func() { running.served <- server.Serve(ctx, listener) }()
	return running
}

// startTCP serves on localhost and returns the address.
func startTCP(t *testing.T, connections int) (running *testServer, address string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return start(t, listener, connections), listener.Addr().String()
}

// stopped waits for Serve to return and fails when it was no clean stop.
func (s *testServer) stopped(t *testing.T) {
	t.Helper()
	s.stop()
	select {
	case err := <-s.served:
		if err != nil {
			t.Errorf("Serve() error = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Serve() did not return")
	}
}

// noProblems fails when something was logged as a warning or an error.
func (s *testServer) noProblems(t *testing.T) {
	t.Helper()
	for line := range strings.Lines(s.logs.String()) {
		if strings.Contains(line, `"level":"WARN"`) || strings.Contains(line, `"level":"ERROR"`) {
			t.Errorf("unexpected log line: %s", line)
		}
	}
}

// The certificates of the tests are not signed by anybody.
var testTLS = &tls.Config{InsecureSkipVerify: true}

// dial connects a client.
func dial(t *testing.T, address string) *imapclient.Client {
	t.Helper()
	client, err := imapclient.DialTLS(address, &imapclient.Options{TLSConfig: testTLS})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

// login connects a client and logs it in.
func login(t *testing.T, address string) *imapclient.Client {
	t.Helper()
	client := dial(t, address)
	if err := client.Login(testAddress, testPassword).Wait(); err != nil {
		t.Fatalf("log in: %v", err)
	}
	return client
}

// eventually waits for condition, for at most ten seconds.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for range 1000 {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
