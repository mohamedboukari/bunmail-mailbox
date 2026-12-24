package mailboxes

import (
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// newTestPool returns a fresh database with the schema.
func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := db.Open(t.Context(), dbtest.NewDatabase(t))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return pool
}

func addUser(t *testing.T, pool *pgxpool.Pool, address string) (id int64) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), "INSERT INTO users (address) VALUES ($1) RETURNING id", address).Scan(&id); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	return id
}

func TestCreateStandard(t *testing.T) {
	t.Parallel()

	pool := newTestPool(t)
	userID := addUser(t, pool, "alice@example.com")
	folders := func(where string) (n int) {
		if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM mailboxes WHERE "+where).Scan(&n); err != nil {
			t.Fatalf("count folders: %v", err)
		}
		return n
	}
	service := NewService(NewStore(pool))

	// The folders belong to the caller's transaction, and go with it.
	undo := errors.New("undo")
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := service.CreateStandard(t.Context(), tx, userID); err != nil {
			t.Errorf("CreateStandard() error = %v", err)
		}
		return undo
	})
	if !errors.Is(err, undo) || folders("true") != 0 {
		t.Errorf("after a rollback: %v, %d folders, want none", err, folders("true"))
	}

	create := func(tx pgx.Tx) error { return service.CreateStandard(t.Context(), tx, userID) }
	if err := pgx.BeginFunc(t.Context(), pool, create); err != nil {
		t.Fatalf("CreateStandard() error = %v", err)
	}
	if all, special := folders("next_uid = 1"), folders("special_use = '\\' || name"); all != 6 || special != 5 {
		t.Errorf("%d folders, %d with a special use, want 6 and 5", all, special)
	}
	if err := pgx.BeginFunc(t.Context(), pool, create); err == nil {
		t.Error("CreateStandard() twice error = nil, want one")
	}
}

func TestListAndStatus(t *testing.T) {
	t.Parallel()

	pool := newTestPool(t)
	service := NewService(NewStore(pool))
	alice, bob := addUser(t, pool, "alice@example.com"), addUser(t, pool, "bob@example.com")
	const insert = `
		WITH b AS (
			INSERT INTO mailboxes (user_id, name, special_use, uid_validity, next_uid, highest_modseq) VALUES
				($1, 'b', NULL, 5, 1, 1), ($1, 'A', NULL, 5, 1, 1), ($1, 'Sent', '\Sent', 5, 1, 1), ($1, 'INBOX', NULL, 4294967295, 4294967295, 42),
				($2, 'INBOX', NULL, 6, 2, 1), ($2, 'Secret', NULL, 6, 1, 1)
			RETURNING id, user_id, name
		), blob AS (
			INSERT INTO message_blobs (sha256, size, storage_key) VALUES (sha256('x'), 1, 'x') RETURNING sha256
		)
		INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq, flags)
		SELECT b.user_id, b.id, m.uid, blob.sha256, m.size, now(), 1, m.flags
		FROM b, blob, (VALUES
			(1, 3000000000, '{"\\Flagged"}'::text[]), (2, 20, '{}'), (3, 300, '{"\\Deleted","\\Seen","$Forwarded"}'), (4, 4000, '{"\\Flagged"}')
		) AS m (uid, size, flags)
		WHERE b.name = 'INBOX' AND (b.user_id = $1 OR m.uid = 1)`
	if _, err := pool.Exec(t.Context(), insert, alice, bob); err != nil {
		t.Fatalf("insert mail: %v", err)
	}

	names := func(userID int64) (names []string) {
		folders, err := service.List(t.Context(), userID)
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		for _, folder := range folders {
			names = append(names, folder.Name+folder.SpecialUse)
		}
		return names
	}
	if got, want := names(alice), []string{"INBOX", "A", `Sent\Sent`, "b"}; !slices.Equal(got, want) {
		t.Errorf("List(alice) = %q, want %q", got, want)
	}
	if got, want := names(bob), []string{"INBOX", "Secret"}; !slices.Equal(got, want) {
		t.Errorf("List(bob) = %q, want %q", got, want)
	}

	got, err := service.Status(t.Context(), alice, "INBOX")
	want := Status{
		ID: got.ID, Name: "INBOX", UIDValidity: 4294967295, UIDNext: 4294967295, ModSeq: 42,
		Messages: 4, Unseen: 3, Deleted: 1, Size: 3000004320, DeletedSize: 300,
	}
	if err != nil || got != want {
		t.Errorf("Status(INBOX) = %+v, %v, want %+v", got, err, want)
	}
	if got, err := service.Status(t.Context(), alice, "Sent"); err != nil || got.SpecialUse != `\Sent` || got.Messages != 0 || got.Size != 0 {
		t.Errorf("Status(Sent) = %+v, %v, want an empty folder", got, err)
	}
	// The folder of another user, other capitals, and what is no text.
	for _, name := range []string{"Secret", "Inbox", "", "a\x00b", "\xff"} {
		if _, err := service.Status(t.Context(), alice, name); !errors.Is(err, ErrNoMailbox) {
			t.Errorf("Status(%q) error = %v, want %v", name, err, ErrNoMailbox)
		}
	}

	pool.Close()
	if _, err := service.List(t.Context(), alice); err == nil {
		t.Error("List() without a database: no error")
	}
	if _, err := service.Status(t.Context(), alice, "INBOX"); err == nil || errors.Is(err, ErrNoMailbox) {
		t.Errorf("Status() without a database: error = %v", err)
	}
}
