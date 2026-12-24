package users

import (
	"log/slog"
	"maps"
	"testing"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

func TestIDsByAddress(t *testing.T) {
	t.Parallel()

	pool, err := db.Open(t.Context(), dbtest.NewDatabase(t))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	const insert = `INSERT INTO users (id, address, password_hash, status) OVERRIDING SYSTEM VALUE
		VALUES (1, 'alice@example.com', 'hash', 'active'), (2, 'bob@example.com', 'hash', 'disabled')`
	if _, err := pool.Exec(t.Context(), insert); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	service := NewService(NewStore(pool))

	tests := []struct {
		name      string
		addresses []string
		want      map[string]int64
	}{
		{"known, disabled and unknown", []string{"alice@example.com", "bob@example.com", "carol@example.com"}, map[string]int64{"alice@example.com": 1, "bob@example.com": 2}},
		{"another case keeps its key", []string{"Alice@Example.COM"}, map[string]int64{"Alice@Example.COM": 1}},
		{"no pattern matching", []string{"%", "alice%", "", "alice@example.com "}, map[string]int64{}},
		{"none", nil, map[string]int64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := service.IDsByAddress(t.Context(), tt.addresses)
			if err != nil {
				t.Fatalf("IDsByAddress() error = %v", err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("IDsByAddress() = %v, want %v", got, tt.want)
			}
		})
	}
}
