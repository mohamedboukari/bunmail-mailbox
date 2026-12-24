package users

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is the only place with SQL for users.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store on pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// idsByAddress returns the id of each address that belongs to a user. The
// addresses must be lowercase, as they are stored.
func (s *Store) idsByAddress(ctx context.Context, addresses []string) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, "SELECT address, id FROM users WHERE address = ANY ($1)", addresses)
	if err != nil {
		return nil, fmt.Errorf("query users: %w", err)
	}
	var (
		address string
		id      int64
		ids     = make(map[string]int64, len(addresses))
	)
	if _, err := pgx.ForEachRow(rows, []any{&address, &id}, func() error {
		ids[address] = id
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read users: %w", err)
	}
	return ids, nil
}
