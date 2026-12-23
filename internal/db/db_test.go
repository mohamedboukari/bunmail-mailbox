package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

// postgresImage is the PostgreSQL the integration tests run against.
const postgresImage = "postgres:16-alpine"

// The integration tests share one PostgreSQL container, started by the first
// test that needs it. Each test then works in its own database, so they can
// run in parallel without seeing each other. testcontainers removes the
// container when the test process exits.
var (
	containerOnce sync.Once
	containerURL  string
	errContainer  error
	databaseCount atomic.Int64
)

// newTestDatabase returns the URL of a fresh, empty database. The test is
// skipped when Docker is not available; in CI that cannot hide a failure,
// because the coverage gate fails for this package without these tests.
func newTestDatabase(t *testing.T) string {
	t.Helper()
	testcontainers.SkipIfProviderIsNotHealthy(t)

	containerOnce.Do(func() {
		ctx := context.Background()
		container, err := postgres.Run(ctx, postgresImage,
			postgres.WithDatabase("postgres"),
			postgres.WithUsername("mailbox"),
			postgres.WithPassword("mailbox"),
			postgres.BasicWaitStrategies(),
		)
		if err != nil {
			errContainer = fmt.Errorf("start postgres: %w", err)
			return
		}
		containerURL, errContainer = container.ConnectionString(ctx, "sslmode=disable")
	})
	if errContainer != nil {
		t.Fatalf("postgres container: %v", errContainer)
	}

	admin, err := Open(t.Context(), containerURL)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer admin.Close()

	name := fmt.Sprintf("test_%d", databaseCount.Add(1))
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}

	parsed, err := url.Parse(containerURL)
	if err != nil {
		t.Fatalf("parse container url: %v", err)
	}
	parsed.Path = "/" + name
	return parsed.String()
}

// newTestPool returns a pool on a fresh database, closed when the test ends.
func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return openTestPool(t, newTestDatabase(t))
}

// openTestPool opens one more pool on an existing test database.
func openTestPool(t *testing.T, databaseURL string) *pgxpool.Pool {
	t.Helper()
	pool, err := Open(t.Context(), databaseURL)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// discardLogger keeps the test output clean.
func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// sqlFiles builds an in-memory migrations directory from name to SQL.
func sqlFiles(files map[string]string) fstest.MapFS {
	out := make(fstest.MapFS, len(files))
	for name, statements := range files {
		out[name] = &fstest.MapFile{Data: []byte(statements)}
	}
	return out
}

// queryInt runs a query that returns one integer.
func queryInt(t *testing.T, pool *pgxpool.Pool, query string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), query).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func TestOpenRejectsBadURL(t *testing.T) {
	t.Parallel()

	const secret = "s3cret-password"
	_, err := Open(t.Context(), "postgres://mailbox:"+secret+"@localhost:5432/mailbox?sslmode=nope")
	if !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("Open() error = %v, want ErrInvalidURL", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "localhost") {
		t.Errorf("Open() error = %q leaks part of the URL", err)
	}
}

func TestOpenFailsWhenUnreachable(t *testing.T) {
	t.Parallel()

	// Nothing listens on port 1, so the ping is refused without leaving
	// localhost.
	const secret = "s3cret-password"
	pool, err := Open(t.Context(), "postgres://mailbox:"+secret+"@127.0.0.1:1/mailbox?sslmode=disable")
	if err == nil {
		pool.Close()
		t.Fatal("Open() error = nil, want a ping error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("Open() error = %q leaks the password", err)
	}
}

func TestOpenConnects(t *testing.T) {
	t.Parallel()

	pool := newTestPool(t)
	if got := queryInt(t, pool, "SELECT 1"); got != 1 {
		t.Errorf("SELECT 1 = %d, want 1", got)
	}
}

func TestMigrateAppliesInOrderAndOnce(t *testing.T) {
	t.Parallel()

	pool := newTestPool(t)
	// 0002 only works after 0001, and 0001 holds two statements.
	files := sqlFiles(map[string]string{
		"0002_add_note.sql": "ALTER TABLE things ADD COLUMN note text;",
		"0001_things.sql":   "CREATE TABLE things (id int PRIMARY KEY); INSERT INTO things (id) VALUES (1);",
		"README.md":         "not a migration",
	})

	if err := Migrate(t.Context(), pool, files, discardLogger()); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM schema_migrations"); got != 2 {
		t.Errorf("schema_migrations rows = %d, want 2", got)
	}
	if got := queryInt(t, pool, "SELECT count(note) FROM things"); got != 0 {
		t.Errorf("count(note) = %d, want 0", got)
	}

	// A second run finds nothing to do: the INSERT would fail on the primary
	// key if 0001 ran again.
	if err := Migrate(t.Context(), pool, files, discardLogger()); err != nil {
		t.Fatalf("second Migrate() error = %v", err)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM things"); got != 1 {
		t.Errorf("things rows = %d, want 1", got)
	}

	// A later release adds a file; only that one runs.
	files["0003_more.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO things (id) VALUES (2);")}
	if err := Migrate(t.Context(), pool, files, discardLogger()); err != nil {
		t.Fatalf("third Migrate() error = %v", err)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM things"); got != 2 {
		t.Errorf("things rows = %d, want 2", got)
	}
}

func TestMigrateWithNoFiles(t *testing.T) {
	t.Parallel()

	pool := newTestPool(t)
	if err := Migrate(t.Context(), pool, fstest.MapFS{}, discardLogger()); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM schema_migrations"); got != 0 {
		t.Errorf("schema_migrations rows = %d, want 0", got)
	}
}

func TestMigrateConcurrentInstancesMigrateOnce(t *testing.T) {
	t.Parallel()

	databaseURL := newTestDatabase(t)
	// Without the lock, two instances would both try to create the table and
	// insert the row, and one would fail.
	files := sqlFiles(map[string]string{
		"0001_things.sql": "CREATE TABLE things (id int PRIMARY KEY); INSERT INTO things (id) VALUES (1);",
	})

	const instances = 4
	// One pool per instance, as separate processes would have. All of them are
	// connected before the first one migrates: otherwise an early instance can
	// finish before the next one starts, and the test passes without the lock.
	pools := make([]*pgxpool.Pool, instances)
	for i := range pools {
		pools[i] = openTestPool(t, databaseURL)
	}

	errs := make([]error, instances)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, pool := range pools {
		wg.Go(func() {
			<-start
			errs[i] = Migrate(t.Context(), pool, files, discardLogger())
		})
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("instance %d: Migrate() error = %v", i, err)
		}
	}
	pool := openTestPool(t, databaseURL)
	if got := queryInt(t, pool, "SELECT count(*) FROM schema_migrations"); got != 1 {
		t.Errorf("schema_migrations rows = %d, want 1", got)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM things"); got != 1 {
		t.Errorf("things rows = %d, want 1", got)
	}
}

func TestMigrateFailedFileLeavesNoTrace(t *testing.T) {
	t.Parallel()

	pool := newTestPool(t)
	files := sqlFiles(map[string]string{
		"0001_things.sql": "CREATE TABLE things (id int PRIMARY KEY);",
		// The first statement works, the second does not: both must roll back.
		"0002_broken.sql": "CREATE TABLE half_done (id int); SELECT no_such_function();",
	})

	err := Migrate(t.Context(), pool, files, discardLogger())
	if err == nil {
		t.Fatal("Migrate() error = nil, want the broken file to fail")
	}
	if !strings.Contains(err.Error(), "0002_broken.sql") {
		t.Errorf("Migrate() error = %q, want it to name the file", err)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM schema_migrations"); got != 1 {
		t.Errorf("schema_migrations rows = %d, want only 0001", got)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM pg_tables WHERE tablename = 'half_done'"); got != 0 {
		t.Errorf("half_done exists, want the failed file rolled back")
	}

	// The lock was released and the fixed file applies on the next start.
	files["0002_broken.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE half_done (id int);")}
	if err := Migrate(t.Context(), pool, files, discardLogger()); err != nil {
		t.Fatalf("Migrate() after the fix error = %v", err)
	}
	if got := queryInt(t, pool, "SELECT count(*) FROM schema_migrations"); got != 2 {
		t.Errorf("schema_migrations rows = %d, want 2", got)
	}
}

func TestMigrateRefusesUnsafeDatabases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		first   map[string]string
		second  map[string]string
		wantErr error
	}{
		{
			name:    "database is ahead of the binary",
			first:   map[string]string{"0001_a.sql": "SELECT 1;", "0002_b.sql": "SELECT 1;"},
			second:  map[string]string{"0001_a.sql": "SELECT 1;"},
			wantErr: ErrUnknownMigration,
		},
		{
			name:    "a file appears below an applied version",
			first:   map[string]string{"0002_b.sql": "SELECT 1;"},
			second:  map[string]string{"0001_a.sql": "SELECT 1;", "0002_b.sql": "SELECT 1;"},
			wantErr: ErrOutOfOrder,
		},
		{
			name:    "bad file name",
			first:   map[string]string{"0001_a.sql": "SELECT 1;"},
			second:  map[string]string{"0001_a.sql": "SELECT 1;", "two.sql": "SELECT 1;"},
			wantErr: ErrMigrationName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pool := newTestPool(t)
			if err := Migrate(t.Context(), pool, sqlFiles(tt.first), discardLogger()); err != nil {
				t.Fatalf("first Migrate() error = %v", err)
			}
			before := queryInt(t, pool, "SELECT count(*) FROM schema_migrations")

			err := Migrate(t.Context(), pool, sqlFiles(tt.second), discardLogger())
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("second Migrate() error = %v, want %v", err, tt.wantErr)
			}
			if got := queryInt(t, pool, "SELECT count(*) FROM schema_migrations"); got != before {
				t.Errorf("schema_migrations rows = %d, want %d (nothing applied)", got, before)
			}
		})
	}
}

func TestMigrateStopsWhenCancelled(t *testing.T) {
	t.Parallel()

	pool := newTestPool(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := Migrate(ctx, pool, sqlFiles(map[string]string{"0001_a.sql": "SELECT 1;"}), discardLogger())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Migrate() error = %v, want context.Canceled", err)
	}
}
