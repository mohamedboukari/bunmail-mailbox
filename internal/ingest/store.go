package ingest

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is the only place with SQL for ingest: how far the catch-up has read
// BunMail's list.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store on pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// CatchUpPosition returns when this service was installed, and the received
// time of the newest message a catch-up has dealt with. They are the same
// until the first one.
func (s *Store) CatchUpPosition(ctx context.Context) (installed, reached time.Time, err error) {
	const query = "SELECT started_at, coalesce(last_received_at, started_at) FROM ingest_state"
	if err := s.pool.QueryRow(ctx, query).Scan(&installed, &reached); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("read catch-up position: %w", err)
	}
	return installed, reached, nil
}

// SaveCatchUpPosition remembers how far the catch-up has read. The position
// never moves back.
func (s *Store) SaveCatchUpPosition(ctx context.Context, reached time.Time) error {
	const update = "UPDATE ingest_state SET last_received_at = greatest(last_received_at, $1), updated_at = now()"
	if _, err := s.pool.Exec(ctx, update, reached); err != nil {
		return fmt.Errorf("save catch-up position: %w", err)
	}
	return nil
}
