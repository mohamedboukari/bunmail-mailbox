package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

const testPassword = "spike-test-password"

// startSpike serves the spike on a free localhost port and returns its
// address, the backend user (to deliver mail behind the client's back) and a
// TLS config that trusts the self-signed certificate.
func startSpike(t *testing.T) (string, *imapmemserver.User, *tls.Config) {
	t.Helper()

	cert, err := selfSignedCert("localhost")
	if err != nil {
		t.Fatalf("selfSignedCert() error = %v", err)
	}
	server, user, err := newSpikeServer(testPassword, &cert, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("newSpikeServer() error = %v", err)
	}

	listener, err := tls.Listen("tcp", "127.0.0.1:0", server.options.TLSConfig)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = server.imap.Serve(listener) }()
	t.Cleanup(func() { _ = server.imap.Close() })

	roots := x509.NewCertPool()
	roots.AddCert(cert.Leaf)
	return listener.Addr().String(), user, &tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12}
}

// dial connects and logs in.
func dial(t *testing.T, addr string, tlsConfig *tls.Config, handler *imapclient.UnilateralDataHandler) *imapclient.Client {
	t.Helper()
	client, err := imapclient.DialTLS(addr, &imapclient.Options{TLSConfig: tlsConfig, UnilateralDataHandler: handler})
	if err != nil {
		t.Fatalf("DialTLS() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Login(spikeUser, testPassword).Wait(); err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	return client
}

func TestLoginRejectsWrongPassword(t *testing.T) {
	t.Parallel()

	addr, _, tlsConfig := startSpike(t)
	client, err := imapclient.DialTLS(addr, &imapclient.Options{TLSConfig: tlsConfig})
	if err != nil {
		t.Fatalf("DialTLS() error = %v", err)
	}
	defer client.Close()

	if err := client.Login(spikeUser, "wrong").Wait(); err == nil {
		t.Fatal("Login() with a wrong password error = nil")
	}
}

func TestCapabilitiesAndFolders(t *testing.T) {
	t.Parallel()

	addr, _, tlsConfig := startSpike(t)
	client := dial(t, addr, tlsConfig, nil)

	caps, err := client.Capability().Wait()
	if err != nil {
		t.Fatalf("Capability() error = %v", err)
	}
	for _, want := range []imap.Cap{imap.CapIMAP4rev1, imap.CapIMAP4rev2, imap.CapIdle, imap.CapUIDPlus, imap.CapMove, imap.CapSpecialUse} {
		if !caps.Has(want) {
			t.Errorf("capability %s is not advertised", want)
		}
	}
	t.Logf("advertised after login: %v", slices.Sorted(func(yield func(string) bool) {
		for c := range caps {
			if !yield(string(c)) {
				return
			}
		}
	}))

	// A plain LIST, as Apple Mail and Outlook send it.
	folders, err := client.List("", "*", nil).Collect()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	special := map[string]imap.MailboxAttr{
		"Sent": imap.MailboxAttrSent, "Drafts": imap.MailboxAttrDrafts, "Trash": imap.MailboxAttrTrash,
		"Junk": imap.MailboxAttrJunk, "Archive": imap.MailboxAttrArchive,
	}
	seen := map[string]bool{}
	for _, folder := range folders {
		seen[folder.Mailbox] = true
		if want, ok := special[folder.Mailbox]; ok && !slices.Contains(folder.Attrs, want) {
			t.Errorf("folder %s attrs = %v, want %s", folder.Mailbox, folder.Attrs, want)
		}
	}
	for _, name := range []string{"INBOX", "Sent", "Drafts", "Trash", "Junk", "Archive"} {
		if !seen[name] {
			t.Errorf("folder %s is not listed", name)
		}
	}
}

func TestFetchReturnsTheExactBytes(t *testing.T) {
	t.Parallel()

	addr, user, tlsConfig := startSpike(t)

	// Bytes a careless server would "fix": bare LF, trailing spaces, 8 bit.
	raw := []byte("Subject: exact\r\nX-Odd: a  \r\n\r\nline one\nline two \r\n\xc3\xa9\x00end")
	appended, err := user.Append("INBOX", bytes.NewReader(raw), &imap.AppendOptions{})
	if err != nil {
		t.Fatalf("Append() error = %v", err)
	}

	client := dial(t, addr, tlsConfig, nil)
	selected, err := client.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	if selected.NumMessages != 4 || selected.UIDValidity == 0 || selected.UIDNext != appended.UID+1 {
		t.Errorf("Select() = %d messages, UIDVALIDITY %d, UIDNEXT %d; want 4, non-zero, %d",
			selected.NumMessages, selected.UIDValidity, selected.UIDNext, appended.UID+1)
	}

	section := &imap.FetchItemBodySection{Peek: true}
	messages, err := client.Fetch(imap.UIDSetNum(appended.UID), &imap.FetchOptions{
		UID: true, RFC822Size: true, Flags: true, BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		t.Fatalf("UID FETCH error = %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("UID FETCH returned %d messages, want 1", len(messages))
	}
	if got := messages[0].FindBodySection(section); !bytes.Equal(got, raw) {
		t.Errorf("BODY[] = %q, want the exact bytes %q", got, raw)
	}
	if messages[0].RFC822Size != int64(len(raw)) {
		t.Errorf("RFC822.SIZE = %d, want %d", messages[0].RFC822Size, len(raw))
	}
}

func TestStoreCopyMoveExpungeAndAppend(t *testing.T) {
	t.Parallel()

	addr, _, tlsConfig := startSpike(t)
	client := dial(t, addr, tlsConfig, nil)
	selected, err := client.Select("INBOX", nil).Wait()
	if err != nil {
		t.Fatalf("Select() error = %v", err)
	}

	// STORE.
	stored, err := client.Store(imap.UIDSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}, nil).Collect()
	if err != nil {
		t.Fatalf("UID STORE error = %v", err)
	}
	if len(stored) != 1 || !slices.Contains(stored[0].Flags, imap.FlagSeen) {
		t.Errorf("UID STORE response = %+v, want one message with \\Seen", stored)
	}

	// COPY, with the UIDPLUS COPYUID response code.
	copied, err := client.Copy(imap.UIDSetNum(1), "Archive").Wait()
	if err != nil {
		t.Fatalf("UID COPY error = %v", err)
	}
	if copied.UIDValidity == 0 || copied.SourceUIDs.String() != "1" || copied.DestUIDs.String() != "1" {
		t.Errorf("COPYUID = validity %d, %s -> %s; want non-zero, 1 -> 1", copied.UIDValidity, copied.SourceUIDs.String(), copied.DestUIDs.String())
	}

	// MOVE, also with COPYUID, and the message leaves the source.
	moved, err := client.Move(imap.UIDSetNum(2), "Trash").Wait()
	if err != nil {
		t.Fatalf("UID MOVE error = %v", err)
	}
	if moved.UIDValidity == 0 || moved.SourceUIDs.String() != "2" || moved.DestUIDs.String() != "1" {
		t.Errorf("MOVE COPYUID = validity %d, %s -> %s; want non-zero, 2 -> 1", moved.UIDValidity, moved.SourceUIDs.String(), moved.DestUIDs.String())
	}

	// UID EXPUNGE (UIDPLUS) only removes the named message.
	deleted := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := client.Store(imap.UIDSetNum(1, 3), deleted, nil).Close(); err != nil {
		t.Fatalf("UID STORE \\Deleted error = %v", err)
	}
	if _, err := client.UIDExpunge(imap.UIDSetNum(3)).Collect(); err != nil {
		t.Fatalf("UID EXPUNGE error = %v", err)
	}
	status, err := client.Status("INBOX", &imap.StatusOptions{NumMessages: true, UIDNext: true}).Wait()
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.NumMessages == nil || *status.NumMessages != 1 {
		t.Errorf("INBOX has %v messages, want 1 (UID 1 is still there)", status.NumMessages)
	}
	if status.UIDNext != selected.UIDNext {
		t.Errorf("UIDNEXT = %d, want it unchanged at %d", status.UIDNext, selected.UIDNext)
	}

	// APPEND to Sent, with the UIDPLUS APPENDUID response code.
	raw := testMessage("Sent copy")
	appendCmd := client.Append("Sent", int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	if _, err := appendCmd.Write(raw); err != nil {
		t.Fatalf("APPEND write error = %v", err)
	}
	if err := appendCmd.Close(); err != nil {
		t.Fatalf("APPEND close error = %v", err)
	}
	appended, err := appendCmd.Wait()
	if err != nil {
		t.Fatalf("APPEND error = %v", err)
	}
	if appended.UID != 1 || appended.UIDValidity == 0 {
		t.Errorf("APPENDUID = UID %d, validity %d; want 1, non-zero", appended.UID, appended.UIDValidity)
	}
}

func TestIdlePushesNewMail(t *testing.T) {
	t.Parallel()

	addr, user, tlsConfig := startSpike(t)

	exists := make(chan uint32, 4)
	client := dial(t, addr, tlsConfig, &imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data.NumMessages != nil {
				exists <- *data.NumMessages
			}
		},
	})
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("Select() error = %v", err)
	}

	idle, err := client.Idle()
	if err != nil {
		t.Fatalf("Idle() error = %v", err)
	}

	// Mail arrives from outside the session, as ingest will deliver it.
	if err := deliver(user, "Pushed"); err != nil {
		t.Fatalf("deliver() error = %v", err)
	}

	select {
	case n := <-exists:
		if n != 4 {
			t.Errorf("EXISTS = %d, want 4", n)
		}
	case <-time.After(5 * time.Second):
		t.Error("no EXISTS arrived during IDLE within 5 seconds")
	}

	if err := idle.Close(); err != nil {
		t.Fatalf("IDLE close error = %v", err)
	}
	if err := idle.Wait(); err != nil {
		t.Fatalf("IDLE error = %v", err)
	}
}
