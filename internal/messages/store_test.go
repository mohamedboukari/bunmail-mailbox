package messages

import (
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// receivedAt is the received time of every test delivery. PostgreSQL keeps
// microseconds, so it has no smaller part.
var receivedAt = time.Date(2026, 12, 24, 13, 37, 0, 123456000, time.UTC)

// testBlob is the digest of the one blob the tests store messages for, and
// testBlobSize its size.
var testBlob = [32]byte{0xab}

const testBlobSize = 1234

// newTestStore returns a Store on a fresh, migrated database that knows
// testBlob.
func newTestStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool, err := db.Open(t.Context(), dbtest.NewDatabase(t))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	mustExec(t, pool, "INSERT INTO message_blobs (sha256, size, storage_key) VALUES ($1, $2, 'ab/abcd')", testBlob[:], testBlobSize)
	return NewStore(pool), pool
}

func mustExec(t *testing.T, pool *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), statement, args...); err != nil {
		t.Fatalf("exec %q: %v", statement, err)
	}
}

// addUser creates a user without any mailbox.
func addUser(t *testing.T, pool *pgxpool.Pool, address string) int64 {
	t.Helper()
	var id int64
	const insert = "INSERT INTO users (address) VALUES ($1) RETURNING id"
	if err := pool.QueryRow(t.Context(), insert, address).Scan(&id); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	return id
}

// addInbox gives the user an INBOX.
func addInbox(t *testing.T, pool *pgxpool.Pool, userID int64) {
	t.Helper()
	mustExec(t, pool, "INSERT INTO mailboxes (user_id, name, uid_validity) VALUES ($1, 'INBOX', 1)", userID)
}

// addUserWithInbox creates a user who can receive mail.
func addUserWithInbox(t *testing.T, pool *pgxpool.Pool, address string) int64 {
	t.Helper()
	id := addUser(t, pool, address)
	addInbox(t, pool, id)
	return id
}

func delivery(userID int64, inboundID string) *Delivery {
	return &Delivery{UserID: userID, InboundID: inboundID, Blob: testBlob, ReceivedAt: receivedAt}
}

// mustAdd runs Deliver and checks whether it stored the message.
func mustAdd(t *testing.T, store *Store, d *Delivery, wantStored bool) {
	t.Helper()
	stored, err := store.Deliver(t.Context(), d)
	if err != nil {
		t.Fatalf("Deliver(%s) error = %v", d.InboundID, err)
	}
	if stored != wantStored {
		t.Fatalf("Deliver(%s) stored = %t, want %t", d.InboundID, stored, wantStored)
	}
}

// count returns the user's rows in table, which is a constant of the test.
func count(t *testing.T, pool *pgxpool.Pool, table string, userID int64) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+table+" WHERE user_id = $1", userID).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// uids returns the user's message UIDs in the order the messages were stored.
func uids(t *testing.T, pool *pgxpool.Pool, userID int64) []int64 {
	t.Helper()
	var list []int64
	const query = "SELECT coalesce(array_agg(uid ORDER BY id), '{}') FROM messages WHERE user_id = $1"
	if err := pool.QueryRow(t.Context(), query, userID).Scan(&list); err != nil {
		t.Fatalf("read uids: %v", err)
	}
	return list
}

func TestDeliverStoresTheMessage(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	alice := addUserWithInbox(t, pool, "alice@example.com")
	// Another folder of the same user must not receive it.
	mustExec(t, pool, `INSERT INTO mailboxes (user_id, name, special_use, uid_validity) VALUES ($1, 'Archive', '\Archive', 1)`, alice)

	mustAdd(t, store, delivery(alice, "inb_1"), true)
	mustAdd(t, store, delivery(alice, "inb_2"), true)

	const query = `
		SELECT b.name, m.uid, m.modseq, m.size, m.internal_date, m.flags, m.blob_id, b.next_uid, b.highest_modseq
		FROM messages m JOIN mailboxes b ON b.id = m.mailbox_id
		WHERE m.user_id = $1 AND m.bunmail_inbound_id = 'inb_2'`
	var (
		mailbox                                   string
		uid, modseq, size, nextUID, highestModseq int64
		internalDate                              time.Time
		flags                                     []string
		blob                                      []byte
	)
	if err := pool.QueryRow(t.Context(), query, alice).
		Scan(&mailbox, &uid, &modseq, &size, &internalDate, &flags, &blob, &nextUID, &highestModseq); err != nil {
		t.Fatalf("read the message: %v", err)
	}
	if mailbox != "INBOX" {
		t.Errorf("mailbox = %q, want INBOX", mailbox)
	}
	if uid != 2 || nextUID != 3 {
		t.Errorf("uid = %d and next_uid = %d, want 2 and 3", uid, nextUID)
	}
	if modseq != 3 || highestModseq != modseq {
		t.Errorf("modseq = %d and highest_modseq = %d, want both 3", modseq, highestModseq)
	}
	if size != testBlobSize {
		t.Errorf("size = %d, want the blob's %d", size, testBlobSize)
	}
	if !internalDate.Equal(receivedAt) {
		t.Errorf("internal_date = %v, want %v", internalDate, receivedAt)
	}
	if len(flags) != 0 {
		t.Errorf("flags = %v, want none", flags)
	}
	if [32]byte(blob) != testBlob {
		t.Errorf("blob = %x, want %x", blob, testBlob)
	}

	// The other folder is untouched: it handed out no UID.
	var archiveNextUID int64
	const archive = "SELECT next_uid FROM mailboxes WHERE user_id = $1 AND name = 'Archive'"
	if err := pool.QueryRow(t.Context(), archive, alice).Scan(&archiveNextUID); err != nil {
		t.Fatalf("read the Archive folder: %v", err)
	}
	if archiveNextUID != 1 {
		t.Errorf("next_uid of Archive = %d, want 1", archiveNextUID)
	}
}

func TestDeliverJunk(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	alice := addUserWithInbox(t, pool, "alice@example.com")
	// The name says nothing: a folder is Junk by its special use.
	mustExec(t, pool, `INSERT INTO mailboxes (user_id, name, special_use, uid_validity, next_uid) VALUES ($1, 'Unwanted', '\Junk', 1, 40), ($1, 'Junk', NULL, 1, 50)`, alice)
	bob := addUserWithInbox(t, pool, "bob@example.com")
	score := 7.25

	spam, checked, unchecked := delivery(alice, "inb_spam"), delivery(alice, "inb_ham"), delivery(alice, "inb_old")
	spam.Junk, spam.SpamScore, checked.SpamScore = true, &score, new(float64)
	noFolder := delivery(bob, "inb_spam")
	noFolder.Junk, noFolder.SpamScore = true, &score
	for _, d := range []*Delivery{spam, checked, unchecked, noFolder} {
		mustAdd(t, store, d, true)
	}
	// Once is once, whatever the check says the second time.
	spam.Junk = false
	mustAdd(t, store, spam, false)

	const query = `
		SELECT string_agg(format('%s in %s uid %s score %s', m.bunmail_inbound_id, b.name, m.uid, coalesce(m.spam_score::text, 'none')), '; ' ORDER BY m.id)
		FROM messages m JOIN mailboxes b ON b.id = m.mailbox_id`
	var got string
	if err := pool.QueryRow(t.Context(), query).Scan(&got); err != nil {
		t.Fatalf("read the messages: %v", err)
	}
	const want = "inb_spam in Unwanted uid 40 score 7.25; inb_ham in INBOX uid 1 score 0; inb_old in INBOX uid 2 score none; inb_spam in INBOX uid 1 score 7.25"
	if got != want {
		t.Errorf("messages\n got %s\nwant %s", got, want)
	}
}

// The acceptance criteria of #34.
func TestDeliverNeverBringsBackADeletedMessage(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	alice := addUserWithInbox(t, pool, "alice@example.com")
	bob := addUserWithInbox(t, pool, "bob@example.com")

	mustAdd(t, store, delivery(alice, "inb_1"), true)
	// A retried webhook while the message is still there.
	mustAdd(t, store, delivery(alice, "inb_1"), false)

	mustExec(t, pool, "DELETE FROM messages WHERE user_id = $1", alice)
	mustAdd(t, store, delivery(alice, "inb_1"), false)
	if got := count(t, pool, "messages", alice); got != 0 {
		t.Errorf("alice has %d messages after deleting and ingesting again, want 0", got)
	}

	// The same message for its other recipient, and a new one for alice.
	mustAdd(t, store, delivery(bob, "inb_1"), true)
	mustAdd(t, store, delivery(alice, "inb_2"), true)
	// The refused attempts used no UID.
	if got := uids(t, pool, alice); len(got) != 1 || got[0] != 2 {
		t.Errorf("alice's uids = %v, want [2]", got)
	}
}

func TestDeliverFailureRemembersNothing(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	alice := addUserWithInbox(t, pool, "alice@example.com")
	noInbox := addUser(t, pool, "carol@example.com")

	unknownBlob := delivery(alice, "inb_1")
	unknownBlob.Blob = [32]byte{0xff}
	noID := delivery(alice, "")
	noDate := delivery(alice, "inb_1")
	noDate.ReceivedAt = time.Time{}

	tests := []struct {
		name     string
		delivery *Delivery
		wantErr  error
	}{
		{"user without an INBOX", delivery(noInbox, "inb_1"), ErrNoInbox},
		{"unknown user", delivery(999999, "inb_1"), ErrNoInbox},
		{"unknown blob", unknownBlob, ErrNoBlob},
		{"no inbound id", noID, ErrBadDelivery},
		{"no received time", noDate, ErrBadDelivery},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored, err := store.Deliver(t.Context(), tt.delivery)
			if !errors.Is(err, tt.wantErr) || stored {
				t.Fatalf("Deliver() = %t, %v, want false, %v", stored, err, tt.wantErr)
			}
			if got := count(t, pool, "ingested_messages", tt.delivery.UserID); got != 0 {
				t.Errorf("ingested_messages rows = %d, want 0", got)
			}
		})
	}

	// Once the cause is fixed, the same message is stored, with the first UID.
	addInbox(t, pool, noInbox)
	mustAdd(t, store, delivery(noInbox, "inb_1"), true)
	mustAdd(t, store, delivery(alice, "inb_1"), true)
	if got := uids(t, pool, alice); len(got) != 1 || got[0] != 1 {
		t.Errorf("alice's uids = %v, want [1]", got)
	}
}

func TestDeliverConcurrently(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	alice := addUserWithInbox(t, pool, "alice@example.com")

	// Each message arrives twice at the same moment, as from the webhook and
	// the catch-up poll.
	inboundIDs := []string{"inb_1", "inb_2", "inb_3", "inb_4", "inb_5"}
	const attempts = 2

	var (
		wg     sync.WaitGroup
		mutex  sync.Mutex
		stored = make(map[string]int)
	)
	start := make(chan struct{})
	for _, id := range inboundIDs {
		for range attempts {
			wg.Go(func() {
				<-start
				ok, err := store.Deliver(t.Context(), delivery(alice, id))
				if err != nil {
					t.Errorf("Deliver(%s) error = %v", id, err)
				}
				if ok {
					mutex.Lock()
					defer mutex.Unlock()
					stored[id]++
				}
			})
		}
	}
	close(start)
	wg.Wait()

	for _, id := range inboundIDs {
		if stored[id] != 1 {
			t.Errorf("%s was stored %d times, want once", id, stored[id])
		}
	}
	// Every UID from 1 is used once, in the order the rows were stored.
	got := uids(t, pool, alice)
	if len(got) != len(inboundIDs) {
		t.Fatalf("uids = %v, want %d of them", got, len(inboundIDs))
	}
	for i, uid := range got {
		if uid != int64(i+1) {
			t.Errorf("uids = %v, want 1 to %d in order", got, len(inboundIDs))
			break
		}
	}
}
