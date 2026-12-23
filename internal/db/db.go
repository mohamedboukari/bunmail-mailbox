// Package db opens the PostgreSQL connection pool and runs the SQL migrations.
// Feature packages receive the pool and keep their own SQL in store.go; the
// only SQL here is the migration bookkeeping. The choice of pgx and of a small
// embedded migration runner is recorded in
// docs/decisions/0001-postgres-driver-and-migrations.md.
package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrInvalidURL reports a connection URL that pgx cannot parse.
var ErrInvalidURL = errors.New("invalid database url")

// Open creates a connection pool for url and checks with a ping that the
// database answers, so a wrong host or password fails at boot and not on the
// first query. The caller closes the pool.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		// pgx repeats the connection string in its parse error. It masks the
		// password, but the URL as a whole is a secret here, so the cause is
		// dropped on purpose.
		return nil, fmt.Errorf("open database: %w", ErrInvalidURL)
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}
