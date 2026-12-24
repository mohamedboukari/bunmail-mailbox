package mailboxes

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

func TestCreateStandard(t *testing.T) {
	t.Parallel()

	pool, err := db.Open(t.Context(), dbtest.NewDatabase(t))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	var userID int64
	if err := pool.QueryRow(t.Context(), "INSERT INTO users (address) VALUES ('alice@example.com') RETURNING id").Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	folders := func(where string) (n int) {
		if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM mailboxes WHERE "+where).Scan(&n); err != nil {
			t.Fatalf("count folders: %v", err)
		}
		return n
	}
	service := NewService(NewStore())

	// The folders belong to the caller's transaction, and go with it.
	undo := errors.New("undo")
	err = pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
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
