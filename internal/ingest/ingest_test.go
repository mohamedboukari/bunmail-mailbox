package ingest

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	"github.com/mohamedboukari/bunmail-mailbox/internal/spam"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// The tests below run the whole ingest path: the real client against a small
// BunMail, a real PostgreSQL and a blob store on disk.

// inboundEmail is one message the test BunMail holds.
type inboundEmail struct {
	id         string
	recipients []string
	raw        []byte
	receivedAt time.Time
	// remoteIP is the address of the sending server, or empty for null.
	remoteIP string
}

// system is everything one test needs.
type system struct {
	service *Service
	catchUp *CatchUp
	pool    *pgxpool.Pool
	blobDir string
	logs    *bytes.Buffer

	mutex sync.Mutex
	inbox []inboundEmail
	// rawFetches counts the downloads of a message.
	rawFetches int
	// down makes BunMail answer 503 to the download of this message.
	down string
}

func newSystem(t *testing.T, catchAll string) *system {
	t.Helper()
	s := &system{blobDir: t.TempDir(), logs: &bytes.Buffer{}}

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
	s.service = NewService(client, users.NewService(users.NewStore(pool), nil, nil),
		messages.NewService(messages.NewStore(pool), blobs),
		Options{QueueSize: 10, CatchAll: catchAll}, slog.New(slog.NewJSONHandler(s.logs, nil)))
	s.catchUp = NewCatchUp(s.service, client, NewStore(pool), time.Minute)
	return s
}

// serveBunMail answers like GET /api/v1/inbound, /inbound/:id and /:id/raw.
func (s *system) serveBunMail(w http.ResponseWriter, r *http.Request) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if r.URL.Path == "/api/v1/inbound" {
		s.serveList(w, r)
		return
	}
	id, isRaw := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/inbound/"), "/raw")
	index := slices.IndexFunc(s.inbox, func(e inboundEmail) bool { return e.id == id })
	switch {
	case index < 0:
		w.WriteHeader(http.StatusNotFound)
	case isRaw && s.down == id:
		w.WriteHeader(http.StatusServiceUnavailable)
	case isRaw:
		s.rawFetches++
		w.Header().Set("Content-Type", "message/rfc822")
		w.Write(s.inbox[index].raw)
	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"success": true, "data": s.inbox[index].asJSON()})
	}
}

// serveList answers in the order the messages were added.
func (s *system) serveList(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	left := s.inbox
	if after := query.Get("after"); after != "" {
		left = left[slices.IndexFunc(left, func(e inboundEmail) bool { return e.id == after })+1:]
	} else if since, err := time.Parse(time.RFC3339, query.Get("since")); err == nil {
		for len(left) > 0 && !left[0].receivedAt.After(since) {
			left = left[1:]
		}
	}
	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	var next any
	if len(left) > limit {
		left = left[:limit]
		next = left[limit-1].id
	}
	data := []any{}
	for _, email := range left {
		data = append(data, email.asJSON())
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"success": true, "data": data, "pagination": map[string]any{"limit": limit, "nextAfter": next},
	})
}

func (e *inboundEmail) asJSON() map[string]any {
	var remoteIP, helo, from any
	if e.remoteIP != "" {
		remoteIP, helo, from = e.remoteIP, "mx.example.net", "bounces@example.net"
	}
	return map[string]any{
		"remoteIp": remoteIP, "helo": helo, "envelopeFrom": from,
		"id": e.id, "envelopeRecipients": e.recipients, "receivedAt": e.receivedAt,
		// What the sender wrote. It must not matter.
		"to": "bob@example.com", "from": "sender-marker@example.net", "subject": "subject-marker",
	}
}

// arrive puts a message into BunMail without telling the service.
func (s *system) arrive(id string, raw []byte, receivedAt time.Time, recipients ...string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.inbox = slices.DeleteFunc(s.inbox, func(e inboundEmail) bool { return e.id == id })
	s.inbox = append(s.inbox, inboundEmail{id: id, recipients: recipients, raw: raw, receivedAt: receivedAt})
}

// receive puts a message into BunMail and ingests it.
func (s *system) receive(t *testing.T, id string, raw []byte, recipients ...string) {
	t.Helper()
	s.arrive(id, raw, time.Date(2026, 12, 24, 13, 37, 0, 0, time.UTC), recipients...)
	if err := s.service.Ingest(t.Context(), id); err != nil {
		t.Fatalf("Ingest(%s) error = %v", id, err)
	}
}

// addUser creates a user with an INBOX.
func (s *system) addUser(t *testing.T, address, status string) {
	t.Helper()
	const insert = `
		WITH u AS (INSERT INTO users (address, status) VALUES ($1, $2) RETURNING id)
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

// installedAt makes the service look as if it was installed at the given time.
func (s *system) installedAt(t *testing.T, installed time.Time) {
	t.Helper()
	if _, err := s.pool.Exec(t.Context(), "UPDATE ingest_state SET started_at = $1", installed); err != nil {
		t.Fatalf("set installation time: %v", err)
	}
}

func (s *system) wantReached(t *testing.T, want time.Time) {
	t.Helper()
	_, got, err := s.catchUp.position.CatchUpPosition(t.Context())
	if err != nil || !got.Equal(want) {
		t.Errorf("CatchUpPosition() = %v, %v, want %v", got, err, want)
	}
}

func TestCatchUpFindsMissedMail(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	s.addUser(t, alice, "active")
	s.addUser(t, bob, "active")
	raw := []byte("Subject: hi\r\n\r\n")
	installed := time.Now().Add(-48 * time.Hour).Truncate(time.Millisecond)
	s.installedAt(t, installed)

	// One before the installation, one the webhook brought, more than two
	// pages that it did not, and one for nobody.
	s.arrive("inb_old", raw, installed.Add(-time.Minute), alice)
	s.arrive("inb_known", raw, installed.Add(time.Minute), alice)
	if err := s.service.Ingest(t.Context(), "inb_known"); err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	want := []string{"inb_known"}
	for i := range 2*catchUpPageSize + 3 {
		id := "inb_missed" + strconv.Itoa(i)
		s.arrive(id, raw, installed.Add(time.Hour), alice)
		want = append(want, id)
	}
	last := installed.Add(2 * time.Hour)
	s.arrive("inb_stranger", raw, last, "nobody@example.com")
	s.logs.Reset()

	s.catchUp.runOnce(t.Context())
	s.wantMail(t, alice, want...)
	s.wantMail(t, bob)
	s.wantReached(t, last)
	if !strings.Contains(s.logs.String(), `"msg":"catch-up finished","seen":25,"ingested":23,"skipped":2,"failed":0`) {
		t.Errorf("log = %s, want the counts of the run", s.logs)
	}

	// Again, as the same process and after a restart. The deleted message stays
	// deleted, and a message with an earlier time that shows up late is found.
	if _, err := s.pool.Exec(t.Context(), "DELETE FROM messages WHERE bunmail_inbound_id = 'inb_missed22'"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	want = want[:len(want)-1]
	downloads := s.rawFetches
	s.catchUp.runOnce(t.Context())
	s.catchUp = NewCatchUp(s.service, s.catchUp.received, s.catchUp.position, time.Minute)
	s.catchUp.runOnce(t.Context())
	s.wantMail(t, alice, want...)
	if s.rawFetches != downloads {
		t.Errorf("%d more downloads, want none", s.rawFetches-downloads)
	}

	s.mutex.Lock()
	s.inbox = slices.Insert(s.inbox, len(s.inbox)-1, inboundEmail{id: "inb_late", recipients: []string{alice}, raw: raw, receivedAt: last.Add(-30 * time.Minute)})
	s.mutex.Unlock()
	s.catchUp.runOnce(t.Context())
	s.wantMail(t, alice, append(want, "inb_late")...)
	s.wantReached(t, last)
}

func TestCatchUpContinuesAfterAFailure(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	s.addUser(t, alice, "active")
	raw := []byte("Subject: hi\r\n\r\n")
	installed := time.Now().Add(-48 * time.Hour).Truncate(time.Millisecond)
	s.installedAt(t, installed)
	var ids []string
	for i := range catchUpPageSize + 5 {
		ids = append(ids, "inb_"+strconv.Itoa(i))
		s.arrive(ids[i], raw, installed.Add(time.Duration(i+1)*2*time.Hour), alice)
	}

	s.down = ids[catchUpPageSize+2]
	s.catchUp.runOnce(t.Context())
	s.wantMail(t, alice, ids[:catchUpPageSize+2]...)
	s.wantReached(t, installed.Add(catchUpPageSize*2*time.Hour))
	if !strings.Contains(s.logs.String(), `"msg":"catch-up stopped early`) || !strings.Contains(s.logs.String(), s.down) {
		t.Errorf("log = %s, want the failure with the id", s.logs)
	}

	s.down = ""
	s.catchUp.runOnce(t.Context())
	s.wantMail(t, alice, ids...)
}

// The first pages of a run lie in the overlap, before the position.
func TestCatchUpPositionNeverMovesBack(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	reached := time.Now().Truncate(time.Millisecond)
	for _, at := range []time.Time{reached, reached.Add(-time.Minute)} {
		if err := s.catchUp.position.SaveCatchUpPosition(t.Context(), at); err != nil {
			t.Fatalf("SaveCatchUpPosition() error = %v", err)
		}
	}
	s.wantReached(t, reached)
}

// The whole way of a message through the spam check, with an rspamd that knows
// one word.
func TestIngestFilesSpamInJunk(t *testing.T) {
	t.Parallel()

	s := newSystem(t, "")
	s.addUser(t, alice, "active")
	s.addUser(t, bob, "active")
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO mailboxes (user_id, name, special_use, uid_validity) SELECT id, 'Junk', '\Junk', 1 FROM users`); err != nil {
		t.Fatalf("add Junk: %v", err)
	}
	var senders []string
	down := false
	rspamd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the message: %v", err)
		}
		senders = append(senders, strings.Join([]string{r.Header.Get("Ip"), r.Header.Get("Helo"), r.Header.Get("From"), strings.Join(r.Header["Rcpt"], "+")}, " "))
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(raw, []byte("casino")) {
			io.WriteString(w, `{"action":"add header","score":9.5,"symbols":{"CASINO":{"score":9.5,"options":["option-marker"]}}}`)
			return
		}
		io.WriteString(w, `{"action":"no action","score":0.5}`)
	}))
	t.Cleanup(rspamd.Close)
	filter, err := spam.NewRspamd(rspamd.URL)
	if err != nil {
		t.Fatalf("NewRspamd() error = %v", err)
	}
	s.service.options.SpamFilter = filter

	s.arrive("inb_1", []byte("Subject: casino\r\n\r\n"), time.Now(), alice, bob)
	s.inbox[0].remoteIP = "203.0.113.5"
	if err := s.service.Ingest(t.Context(), "inb_1"); err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	s.receive(t, "inb_2", []byte("Subject: lunch\r\n\r\n"), alice)
	// Found again by the catch-up, it is not checked again.
	s.receive(t, "inb_2", []byte("Subject: lunch\r\n\r\n"), alice)
	down = true
	s.receive(t, "inb_3", []byte("Subject: casino\r\n\r\n"), alice)

	s.wantMail(t, alice, "inb_2", "inb_3")
	s.wantMail(t, bob)
	const query = `
		SELECT string_agg(format('%s %s %s', b.name, m.bunmail_inbound_id, m.spam_score), ', ' ORDER BY b.name DESC, m.uid)
		FROM messages m JOIN mailboxes b ON b.id = m.mailbox_id JOIN users u ON u.id = m.user_id WHERE u.address = $1`
	for address, want := range map[string]string{alice: "Junk inb_1 9.5, INBOX inb_2 0.5, INBOX inb_3 ", bob: "Junk inb_1 9.5"} {
		var got string
		if err := s.pool.QueryRow(t.Context(), query, address).Scan(&got); err != nil || got != want {
			t.Errorf("mail of %s = %q, %v, want %q", address, got, err, want)
		}
	}
	// Bounces and mail from before BunMail kept the server come without one.
	if want := []string{"203.0.113.5 mx.example.net bounces@example.net " + alice + "+" + bob, "127.0.0.1   " + alice}; !slices.Equal(senders, want) {
		t.Errorf("rspamd was told %q, want %q", senders, want)
	}

	logs := s.logs.String()
	for _, want := range []string{`"junk":true,"spam_score":9.5,"spam_rules":["CASINO"]`, `"junk":false,"spam_score":0.5`, `"msg":"spam check failed, the message goes to the inbox"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("log = %s, want %s", logs, want)
		}
	}
	if got := strings.Count(logs, "update bunmail"); got != 1 {
		t.Errorf("the warning about bunmail appears %d times, want once", got)
	}
	if strings.Contains(logs, "marker") || strings.Contains(logs, "casino") || strings.Contains(logs, "bounces@") {
		t.Errorf("log = %s, it repeats the message", logs)
	}
}
