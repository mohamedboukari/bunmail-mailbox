package db

import (
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// PostgreSQL error codes the schema tests expect.
const (
	codeUniqueViolation     = "23505"
	codeForeignKeyViolation = "23503"
	codeCheckViolation      = "23514"
	codeRestrictViolation   = "23001"
)

// newMigratedPool returns a pool on a fresh database with the real, embedded
// migrations applied.
func newMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := newTestPool(t)
	if err := Migrate(t.Context(), pool, migrations.Files, discardLogger()); err != nil {
		t.Fatalf("Migrate() with the embedded migrations error = %v", err)
	}
	return pool
}

// mustExec runs a statement that has to succeed.
func mustExec(t *testing.T, pool *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), statement, args...); err != nil {
		t.Fatalf("exec %q: %v", statement, err)
	}
}

// wantSQLError runs a statement that has to fail with one of the given
// PostgreSQL error codes.
func wantSQLError(t *testing.T, pool *pgxpool.Pool, codes []string, statement string, args ...any) {
	t.Helper()
	_, err := pool.Exec(t.Context(), statement, args...)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("exec %q error = %v, want a PostgreSQL error with code %v", statement, err, codes)
	}
	if slices.Contains(codes, pgErr.Code) {
		return
	}
	t.Errorf("exec %q error code = %s (%s), want %v", statement, pgErr.Code, pgErr.Message, codes)
}

// seed is the smallest data set the constraint tests build on: two users,
// each with an INBOX, and one stored blob.
type seed struct {
	alice, bob           int64
	aliceInbox, bobInbox int64
	blob                 []byte
}

func seedSchema(t *testing.T, pool *pgxpool.Pool) seed {
	t.Helper()
	ctx := t.Context()
	s := seed{blob: make([]byte, 32)}
	s.blob[0] = 0xab

	const insertUser = "INSERT INTO users (address) VALUES ($1) RETURNING id"
	if err := pool.QueryRow(ctx, insertUser, "alice@example.com").Scan(&s.alice); err != nil {
		t.Fatalf("insert alice: %v", err)
	}
	if err := pool.QueryRow(ctx, insertUser, "bob@example.com").Scan(&s.bob); err != nil {
		t.Fatalf("insert bob: %v", err)
	}

	const insertMailbox = "INSERT INTO mailboxes (user_id, name, uid_validity) VALUES ($1, 'INBOX', 1) RETURNING id"
	if err := pool.QueryRow(ctx, insertMailbox, s.alice).Scan(&s.aliceInbox); err != nil {
		t.Fatalf("insert alice's INBOX: %v", err)
	}
	if err := pool.QueryRow(ctx, insertMailbox, s.bob).Scan(&s.bobInbox); err != nil {
		t.Fatalf("insert bob's INBOX: %v", err)
	}

	mustExec(t, pool, "INSERT INTO message_blobs (sha256, size, storage_key) VALUES ($1, 10, 'ab/abcd')", s.blob)
	return s
}

// insertMessage is the statement the message tests vary the arguments of:
// user, mailbox, UID, blob, BunMail inbound id.
const insertMessage = `
	INSERT INTO messages (user_id, mailbox_id, uid, blob_id, bunmail_inbound_id, size, internal_date, modseq)
	VALUES ($1, $2, $3, $4, $5, 10, now(), 1)`

// insertIngested records one BunMail message as ingested for one user.
const insertIngested = "INSERT INTO ingested_messages (user_id, bunmail_inbound_id) VALUES ($1, $2)"

func TestSchemaAppliesOnEmptyDatabase(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)

	tables := []string{"users", "app_passwords", "sending_keys", "mailboxes", "message_blobs", "messages", "ingest_state", "ingested_messages"}
	for _, table := range tables {
		var exists bool
		const query = "SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = 'public' AND tablename = $1)"
		if err := pool.QueryRow(t.Context(), query, table).Scan(&exists); err != nil {
			t.Fatalf("look up table %s: %v", table, err)
		}
		if !exists {
			t.Errorf("table %s does not exist after the migrations", table)
		}
	}

	if got := queryInt(t, pool, "SELECT count(*) FROM ingest_state WHERE last_received_at IS NULL"); got != 1 {
		t.Errorf("ingest_state rows = %d, want the single starting row", got)
	}
	// The catch-up begins with the mail that arrives after the installation.
	if got := queryInt(t, pool, "SELECT count(*) FROM ingest_state WHERE started_at BETWEEN now() - interval '1 minute' AND now()"); got != 1 {
		t.Error("ingest_state.started_at is not the time of the migration")
	}

	// A second start changes nothing.
	if err := Migrate(t.Context(), pool, migrations.Files, discardLogger()); err != nil {
		t.Fatalf("second Migrate() error = %v", err)
	}
}

func TestSchemaUsers(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	seedSchema(t, pool)

	const insert = "INSERT INTO users (address, status) VALUES ($1, $2)"
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, "alice@example.com", "active")
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, "Alice@Example.com", "active")
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, "", "active")
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, "carol@example.com", "deleted")
	mustExec(t, pool, insert, "carol@example.com", "disabled")
}

func TestSchemaMailboxes(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	s := seedSchema(t, pool)

	const insert = "INSERT INTO mailboxes (user_id, name, special_use, uid_validity) VALUES ($1, $2, $3, $4)"
	mustExec(t, pool, insert, s.alice, "Sent", `\Sent`, 4294967295)
	// The same names for another user are fine.
	mustExec(t, pool, insert, s.bob, "Sent", `\Sent`, 7)

	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, s.alice, "INBOX", nil, 2)
	// INBOX is case-insensitive in IMAP, so no other spelling is stored. A name
	// that only starts with it is an ordinary folder.
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, s.alice, "inbox", nil, 2)
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, s.alice, "Inbox", nil, 2)
	mustExec(t, pool, insert, s.alice, "Inbox/Bills", nil, 2)
	// A second Sent folder for the same user.
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, s.alice, "Sent 2", `\Sent`, 2)
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, s.alice, "Odd", `\Nope`, 2)
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, s.alice, "Zero", nil, 0)
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, s.alice, "Big", nil, 4294967296)
	wantSQLError(t, pool, []string{codeForeignKeyViolation}, insert, 999999, "Ghost", nil, 2)
}

func TestSchemaMessages(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	s := seedSchema(t, pool)

	mustExec(t, pool, insertMessage, s.alice, s.aliceInbox, 1, s.blob, "inbound-1")

	// The acceptance criteria of #3.
	t.Run("unique mailbox and uid", func(t *testing.T) {
		wantSQLError(t, pool, []string{codeUniqueViolation}, insertMessage, s.alice, s.aliceInbox, 1, s.blob, nil)
	})
	t.Run("one copy of a bunmail message per user", func(t *testing.T) {
		wantSQLError(t, pool, []string{codeUniqueViolation}, insertMessage, s.alice, s.aliceInbox, 2, s.blob, "inbound-1")
	})
	t.Run("another recipient holds the same bunmail message and blob", func(t *testing.T) {
		mustExec(t, pool, insertMessage, s.bob, s.bobInbox, 1, s.blob, "inbound-1")
	})
	t.Run("appended mail has no inbound id and is never compared", func(t *testing.T) {
		mustExec(t, pool, insertMessage, s.alice, s.aliceInbox, 3, s.blob, nil)
		mustExec(t, pool, insertMessage, s.alice, s.aliceInbox, 4, s.blob, nil)
	})

	// Cross-user protection in the schema itself: a row cannot claim one
	// user while it sits in another user's mailbox.
	t.Run("user must own the mailbox", func(t *testing.T) {
		wantSQLError(t, pool, []string{codeForeignKeyViolation}, insertMessage, s.alice, s.bobInbox, 9, s.blob, nil)
	})
	t.Run("blob must exist", func(t *testing.T) {
		wantSQLError(t, pool, []string{codeForeignKeyViolation}, insertMessage, s.alice, s.aliceInbox, 9, make([]byte, 32), nil)
	})
	t.Run("uid range", func(t *testing.T) {
		wantSQLError(t, pool, []string{codeCheckViolation}, insertMessage, s.alice, s.aliceInbox, 0, s.blob, nil)
		wantSQLError(t, pool, []string{codeCheckViolation}, insertMessage, s.alice, s.aliceInbox, 4294967296, s.blob, nil)
	})
	t.Run("flags default to none and hold keywords", func(t *testing.T) {
		if got := queryInt(t, pool, "SELECT count(*) FROM messages WHERE flags = '{}'"); got == 0 {
			t.Error("no message has the empty default flags")
		}
		mustExec(t, pool, `UPDATE messages SET flags = ARRAY['\Seen', '$Forwarded'] WHERE mailbox_id = $1 AND uid = 1`, s.aliceInbox)
		if got := queryInt(t, pool, `SELECT count(*) FROM messages WHERE '\Seen' = ANY (flags)`); got != 1 {
			t.Errorf(`messages with \Seen = %d, want 1`, got)
		}
	})
}

func TestSchemaBlobs(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	s := seedSchema(t, pool)

	const insert = "INSERT INTO message_blobs (sha256, size, storage_key) VALUES ($1, $2, $3)"
	other := make([]byte, 32)
	other[0] = 0xcd
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, s.blob, 10, "ab/other")
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, other, 10, "ab/abcd")
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, []byte("short"), 10, "sh/ort")
	wantSQLError(t, pool, []string{codeCheckViolation}, insert, other, -1, "cd/cdef")

	// A blob is never deleted while a message points to it. PostgreSQL
	// reports ON DELETE RESTRICT as 23001 or, before version 18, as 23503.
	mustExec(t, pool, insertMessage, s.alice, s.aliceInbox, 1, s.blob, nil)
	restrict := []string{codeRestrictViolation, codeForeignKeyViolation}
	wantSQLError(t, pool, restrict, "DELETE FROM message_blobs WHERE sha256 = $1", s.blob)

	// Once the last message is gone the sweep may remove it.
	mustExec(t, pool, "DELETE FROM messages WHERE blob_id = $1", s.blob)
	mustExec(t, pool, "DELETE FROM message_blobs WHERE sha256 = $1", s.blob)
}

func TestSchemaDeletingAUserRemovesTheirRowsOnly(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	s := seedSchema(t, pool)

	mustExec(t, pool, "INSERT INTO app_passwords (user_id, name, label, password_hash) VALUES ($1, 'phone', 'ab12', 'hash')", s.alice)
	mustExec(t, pool, "INSERT INTO app_passwords (user_id, name, label, password_hash) VALUES ($1, 'laptop', 'ab12', 'hash')", s.bob)
	mustExec(t, pool, insertMessage, s.alice, s.aliceInbox, 1, s.blob, "inbound-1")
	mustExec(t, pool, insertMessage, s.bob, s.bobInbox, 1, s.blob, "inbound-1")
	mustExec(t, pool, insertIngested, s.alice, "inbound-1")
	mustExec(t, pool, insertIngested, s.bob, "inbound-1")

	mustExec(t, pool, "DELETE FROM users WHERE id = $1", s.alice)

	counts := []struct {
		query string
		want  int
	}{
		{"SELECT count(*) FROM app_passwords", 1},
		{"SELECT count(*) FROM mailboxes", 1},
		{"SELECT count(*) FROM messages", 1},
		{"SELECT count(*) FROM ingested_messages", 1},
		// The blob stays: bob still uses it, and removing blobs is the
		// sweep's job, never a cascade.
		{"SELECT count(*) FROM message_blobs", 1},
	}
	for _, c := range counts {
		if got := queryInt(t, pool, c.query); got != c.want {
			t.Errorf("%s = %d, want %d", c.query, got, c.want)
		}
	}
	const bobsMessages = "SELECT count(*) FROM messages m JOIN users u ON u.id = m.user_id WHERE u.address = 'bob@example.com'"
	if got := queryInt(t, pool, bobsMessages); got != 1 {
		t.Errorf("bob's messages = %d, want 1", got)
	}
}

func TestSchemaAppPasswords(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	s := seedSchema(t, pool)

	const insert = "INSERT INTO app_passwords (user_id, name, label, password_hash) VALUES ($1, $2, $3, 'hash')"
	mustExec(t, pool, insert, s.alice, "phone", "ab12")
	mustExec(t, pool, insert, s.bob, "phone", "ab12")
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, s.alice, "phone", "cd34")
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, s.alice, "laptop", "ab12")
	for _, label := range []string{"", "abc", "abcde", "ABCD", "abcu", "ab-1"} {
		wantSQLError(t, pool, []string{codeCheckViolation}, insert, s.alice, "laptop", label)
	}

	// A revoked password gives its name free, never its label.
	mustExec(t, pool, "UPDATE app_passwords SET revoked_at = now() WHERE user_id = $1", s.alice)
	mustExec(t, pool, insert, s.alice, "phone", "cd34")
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, s.alice, "laptop", "ab12")
}

// A device has one key. The row outlives the device, because it is what says
// that the key still has to be revoked.
func TestSchemaSendingKeys(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	s := seedSchema(t, pool)

	mustExec(t, pool, "INSERT INTO app_passwords (user_id, name, label, password_hash) VALUES ($1, 'phone', 'ab12', 'hash'), ($2, 'phone', 'ab12', 'hash')", s.alice, s.bob)
	const insert = "INSERT INTO sending_keys (bunmail_key_id, app_password_id) SELECT $1, id FROM app_passwords WHERE user_id = $2"
	mustExec(t, pool, insert, "key_1", s.alice)
	mustExec(t, pool, insert, "key_2", s.bob)
	wantSQLError(t, pool, []string{codeUniqueViolation}, insert, "key_3", s.alice)
	wantSQLError(t, pool, []string{codeUniqueViolation}, "INSERT INTO sending_keys (bunmail_key_id) VALUES ('key_1')")
	wantSQLError(t, pool, []string{codeCheckViolation}, "INSERT INTO sending_keys (bunmail_key_id) VALUES ('')")
	wantSQLError(t, pool, []string{codeForeignKeyViolation}, "INSERT INTO sending_keys (bunmail_key_id, app_password_id) VALUES ('key_3', 999999)")

	mustExec(t, pool, "DELETE FROM users WHERE id = $1", s.alice)
	if got := queryInt(t, pool, "SELECT count(*) FROM sending_keys WHERE bunmail_key_id = 'key_1' AND app_password_id IS NULL"); got != 1 {
		t.Error("the key of a deleted user is forgotten")
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM sending_keys WHERE bunmail_key_id = 'key_2' AND app_password_id IS NOT NULL"); got != 1 {
		t.Error("the key of the other user has changed")
	}
}

func TestSchemaIngestedMessages(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)
	s := seedSchema(t, pool)

	mustExec(t, pool, insertMessage, s.alice, s.aliceInbox, 1, s.blob, "inbound-1")
	mustExec(t, pool, insertIngested, s.alice, "inbound-1")

	wantSQLError(t, pool, []string{codeUniqueViolation}, insertIngested, s.alice, "inbound-1")
	wantSQLError(t, pool, []string{codeCheckViolation}, insertIngested, s.alice, "")
	wantSQLError(t, pool, []string{codeForeignKeyViolation}, insertIngested, 999999, "inbound-1")
	// Another recipient of the same message.
	mustExec(t, pool, insertIngested, s.bob, "inbound-1")

	// Deleting the message does not make the user forget it: that is the
	// whole point of the table.
	mustExec(t, pool, "DELETE FROM messages WHERE user_id = $1", s.alice)
	if got := queryInt(t, pool, "SELECT count(*) FROM ingested_messages"); got != 2 {
		t.Errorf("ingested_messages rows after the delete = %d, want 2", got)
	}
}

func TestSchemaIngestStateIsOneRow(t *testing.T) {
	t.Parallel()

	pool := newMigratedPool(t)

	wantSQLError(t, pool, []string{codeUniqueViolation}, "INSERT INTO ingest_state (id) VALUES (true)")
	wantSQLError(t, pool, []string{codeCheckViolation}, "INSERT INTO ingest_state (id) VALUES (false)")
	mustExec(t, pool, "UPDATE ingest_state SET last_received_at = now(), updated_at = now()")
}
