package dbtest

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestNewDatabaseIsEmptyAndSeparate(t *testing.T) {
	t.Parallel()

	first, second := NewDatabase(t), NewDatabase(t)
	if first == second {
		t.Fatalf("NewDatabase() returned %q twice", first)
	}

	for _, databaseURL := range []string{first, second} {
		conn, err := pgx.Connect(t.Context(), databaseURL)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		// The same table in both: it would already exist if they were one.
		if _, err := conn.Exec(t.Context(), "CREATE TABLE things (id int)"); err != nil {
			t.Errorf("create table: %v", err)
		}
		if err := conn.Close(t.Context()); err != nil {
			t.Errorf("close: %v", err)
		}
	}
}
