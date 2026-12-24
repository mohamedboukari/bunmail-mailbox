package ingest

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// The tests below run the whole ingest path: the real client against a small
// BunMail, a real PostgreSQL and a blob store on disk.

// inboundEmail is one message the test BunMail holds.
type inboundEmail struct {
	recipients []string
	raw        []byte
}

// system is everything one test needs.
type system struct {
	service *Service
	pool    *pgxpool.Pool
	blobDir string
	logs    *bytes.Buffer

	mutex sync.Mutex
	inbox map[string]inboundEmail
	// rawFetches counts the downloads of a message.
	rawFetches int
}

func newSystem(t *testing.T, catchAll string) *system {
	t.Helper()
	s := &system{blobDir: t.TempDir(), logs: &bytes.Buffer{}, inbox: map[string]inboundEmail{}}

	pool, err := db.Open(t.Context(), dbtest.NewDatabase(t))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	s.pool = pool

	server := httptest.NewServer(http.HandlerFunc(s.serveBunMail))
	t.Cleanup(server.Close)
	client, err := bunmail.New(server.URL, "test-admin-key")
	if err != nil {
		t.Fatalf("bunmail.New() error = %v", err)
	}
	blobs, err := messages.NewDiskBlobs(s.blobDir)
	if err != nil {
		t.Fatalf("NewDiskBlobs() error = %v", err)
	}
	s.service = NewService(client, users.NewService(users.NewStore(pool)),
		messages.NewService(messages.NewStore(pool), blobs),
		Options{QueueSize: 10, CatchAll: catchAll}, slog.New(slog.NewJSONHandler(s.logs, nil)))
	return s
}

// serveBunMail answers like GET /api/v1/inbound/:id and /:id/raw.
func (s *system) serveBunMail(w http.ResponseWriter, r *http.Request) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	id, isRaw := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/inbound/"), "/raw")
	email, ok := s.inbox[id]
	switch {
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	case isRaw:
		s.rawFetches++
		w.Header().Set("Content-Type", "message/rfc822")
		w.Write(email.raw)
	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
			"id": id, "envelopeRecipients": email.recipients, "receivedAt": "2026-12-24T13:37:00.000Z",
			// What the sender wrote. It must not matter.
			"to": "bob@example.com", "from": "sender-marker@example.net", "subject": "subject-marker",
		}})
	}
}

// receive puts a message into BunMail and ingests it.
func (s *system) receive(t *testing.T, id string, raw []byte, recipients ...string) {
	t.Helper()
	s.mutex.Lock()
	s.inbox[id] = inboundEmail{recipients: recipients, raw: raw}
	s.mutex.Unlock()
	if err := s.service.Ingest(t.Context(), id); err != nil {
		t.Fatalf("Ingest(%s) error = %v", id, err)
	}
}

// addUser creates a user with an INBOX.
func (s *system) addUser(t *testing.T, address, status string) {
	t.Helper()
	const insert = `
		WITH u AS (INSERT INTO users (address, password_hash, status) VALUES ($1, 'hash', $2) RETURNING id)
		INSERT INTO mailboxes (user_id, name, uid_validity) SELECT id, 'INBOX', 1 FROM u`
	if _, err := s.pool.Exec(t.Context(), insert, address, status); err != nil {
		t.Fatalf("add user %s: %v", address, err)
	}
}

// mail returns the BunMail ids in the user's INBOX, in UID order.
func (s *system) mail(t *testing.T, address string) []string {
	t.Helper()
	const query = `
		SELECT m.bunmail_inbound_id
		FROM messages m JOIN mailboxes b ON b.id = m.mailbox_id JOIN users u ON u.id = m.user_id
		WHERE u.address = $1 AND b.name = 'INBOX' ORDER BY m.uid`
	rows, err := s.pool.Query(t.Context(), query, address)
	if err != nil {
		t.Fatalf("query mail: %v", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read mail: %v", err)
	}
	return ids
}

func (s *system) wantMail(t *testing.T, address string, want ...string) {
	t.Helper()
	if got := s.mail(t, address); !slices.Equal(got, want) {
		t.Errorf("INBOX of %s = %v, want %v", address, got, want)
	}
}

// blobFiles returns the paths of the stored blobs.
func (s *system) blobFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(s.blobDir, "??", "*"))
	if err != nil {
		t.Fatalf("list blobs: %v", err)
	}
	return files
}

const (
	alice = "alice@example.com"
	bob   = "bob@example.com"
)

func TestIngestStoresOneBlobForSeveralRecipients(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	s.addUser(t, alice, "active")
	s.addUser(t, bob, "active")
	s.addUser(t, "carol@example.com", "active")

	// An 8-bit attachment: every byte value, line breaks of every kind.
	raw := []byte("To: someone@example.org\r\nContent-Transfer-Encoding: binary\r\n\r\n")
	for b := range 256 {
		raw = append(raw, byte(b))
	}
	s.receive(t, "inb_1", raw, alice, bob)

	s.wantMail(t, alice, "inb_1")
	s.wantMail(t, bob, "inb_1")
	s.wantMail(t, "carol@example.com")

	files := s.blobFiles(t)
	if len(files) != 1 {
		t.Fatalf("blob files = %v, want one", files)
	}
	stored, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("read blob: %v", err)
	}
	if !bytes.Equal(stored, raw) {
		t.Errorf("stored %q, want %q", stored, raw)
	}

	// The row points at that file and has the time BunMail received it.
	var key string
	var size int
	var internalDate time.Time
	const query = "SELECT b.storage_key, m.size, m.internal_date FROM messages m JOIN message_blobs b ON b.sha256 = m.blob_id LIMIT 1"
	if err := s.pool.QueryRow(t.Context(), query).Scan(&key, &size, &internalDate); err != nil {
		t.Fatalf("read message: %v", err)
	}
	if filepath.Join(s.blobDir, key) != files[0] || size != len(raw) || !internalDate.Equal(time.Date(2026, 12, 24, 13, 37, 0, 0, time.UTC)) {
		t.Errorf("row = %s, %d bytes, %v", key, size, internalDate)
	}
}

func TestIngestRoutesByEnvelopeOnly(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	s.addUser(t, alice, "active")
	s.addUser(t, bob, "active")

	// The To header names bob, here and in what the API says. Alice is a BCC
	// recipient: she is only in the envelope.
	s.receive(t, "inb_1", []byte("To: bob@example.com\r\nCc: bob@example.com\r\n\r\nhi"), alice)
	s.wantMail(t, alice, "inb_1")
	s.wantMail(t, bob)
}

func TestIngestTwiceStoresOnce(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	s.addUser(t, alice, "active")
	raw := []byte("Subject: hi\r\n\r\n")
	// The same address twice is one copy too.
	s.receive(t, "inb_1", raw, alice, alice)
	if !strings.Contains(s.logs.String(), `"stored":1,"already_stored":0`) {
		t.Errorf("log = %s, want one stored copy", s.logs)
	}
	s.receive(t, "inb_1", raw, alice)
	s.wantMail(t, alice, "inb_1")

	if _, err := s.pool.Exec(t.Context(), "DELETE FROM messages"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	s.receive(t, "inb_1", raw, alice)
	s.wantMail(t, alice)
	if s.rawFetches != 1 {
		t.Errorf("the message was downloaded %d times, want once", s.rawFetches)
	}

	// A recipient who has no copy yet still gets one.
	s.addUser(t, bob, "active")
	s.receive(t, "inb_1", raw, alice, bob)
	s.wantMail(t, alice)
	s.wantMail(t, bob, "inb_1")
	if files := s.blobFiles(t); len(files) != 1 {
		t.Errorf("blob files = %v, want one", files)
	}
}

func TestIngestUnknownRecipients(t *testing.T) {
	t.Parallel()

	raw := []byte("Subject: hi\r\n\r\n")

	t.Run("ignored without a catch-all", func(t *testing.T) {
		t.Parallel()
		s := newSystem(t, "")
		s.addUser(t, alice, "active")
		s.receive(t, "inb_1", raw, "nobody@example.com")
		s.receive(t, "inb_2", raw, "nobody@example.com", alice)
		s.receive(t, "inb_3", raw)
		s.wantMail(t, alice, "inb_2")
		if s.rawFetches != 1 {
			t.Errorf("downloads = %d, want only the message alice gets", s.rawFetches)
		}

		logs := s.logs.String()
		if !strings.Contains(logs, "n***@example.com") {
			t.Errorf("log = %s, want the redacted address", logs)
		}
		for _, private := range []string{"nobody", "alice", "marker", "test-admin-key"} {
			if strings.Contains(logs, private) {
				t.Errorf("log = %s, holds %q", logs, private)
			}
		}
	})
	t.Run("go to the catch-all user", func(t *testing.T) {
		t.Parallel()
		s := newSystem(t, bob)
		s.addUser(t, alice, "active")
		s.addUser(t, bob, "active")
		s.receive(t, "inb_1", raw, "nobody@example.com", "noone@example.com")
		s.receive(t, "inb_2", raw, alice)
		s.receive(t, "inb_3", raw, alice, "nobody@example.com")
		s.receive(t, "inb_4", raw, bob, "nobody@example.com")
		s.receive(t, "inb_5", raw)
		s.wantMail(t, alice, "inb_2", "inb_3")
		s.wantMail(t, bob, "inb_1", "inb_3", "inb_4", "inb_5")
	})
	t.Run("catch-all without a mailbox", func(t *testing.T) {
		t.Parallel()
		s := newSystem(t, bob)
		s.addUser(t, alice, "active")
		s.receive(t, "inb_1", raw, alice, "nobody@example.com")
		s.wantMail(t, alice, "inb_1")
		if !strings.Contains(s.logs.String(), `"msg":"the catch-all address has no mailbox"`) {
			t.Errorf("log = %s, want a warning", s.logs)
		}
	})
}

func TestIngestForADisabledUser(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	s.addUser(t, alice, "disabled")
	s.receive(t, "inb_1", []byte("Subject: hi\r\n\r\n"), alice)
	s.wantMail(t, alice, "inb_1")
}
