package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Errors returned by Migrate and CheckSchema. All of them mean the program must
// not go on.
var (
	// ErrMigrationName reports a .sql file whose name is not NNNN_name.sql.
	ErrMigrationName = errors.New("migration file name must look like 0001_name.sql")
	// ErrDuplicateVersion reports two migration files with the same number.
	ErrDuplicateVersion = errors.New("duplicate migration version")
	// ErrUnknownMigration reports a database that has a migration this binary
	// does not contain: the binary is older than the schema.
	ErrUnknownMigration = errors.New("database has a migration this binary does not know")
	// ErrOutOfOrder reports a pending migration numbered below one that is
	// already applied. Applying it late could run it against a schema it was
	// not written for.
	ErrOutOfOrder = errors.New("pending migration is older than one already applied")
	// ErrSchemaBehind reports a database that still needs a migration.
	ErrSchemaBehind = errors.New("database is not up to date: start the service of this version first")
)

// migrationLockKey is the PostgreSQL advisory lock every instance takes before
// migrating, so replicas that start together never migrate twice. The value is
// the ASCII bytes of "bunmailm"; it only has to be the same in every instance
// and unlikely to collide with another application in the same database.
const migrationLockKey int64 = 0x62756e6d61696c6d

// unlockTimeout bounds the unlock that runs after the caller's context may
// already be cancelled.
const unlockTimeout = 5 * time.Second

// migrationFile matches NNNN_name.sql: a four digit version, then a lowercase
// name.
var migrationFile = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// migration is one SQL file to apply.
type migration struct {
	version int64
	name    string
	file    string
}

// Migrate applies every migration in files that the database does not have
// yet, in version order. It is forward only: there are no down migrations.
//
// The whole run holds a session advisory lock, so when several instances
// start together one migrates and the others wait, then find nothing to do.
// Each file runs in its own transaction together with its bookkeeping row: a
// failing file leaves no trace and the next start retries it. A statement that
// cannot run in a transaction (CREATE INDEX CONCURRENTLY) is therefore not
// supported.
func Migrate(ctx context.Context, pool *pgxpool.Pool, files fs.FS, logger *slog.Logger) error {
	start := time.Now()

	migrations, err := loadMigrations(files)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	// Advisory locks belong to a session, so the lock, the work and the
	// unlock must share one connection.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: acquire connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("migrate: take lock: %w", err)
	}
	defer unlock(ctx, conn, logger)

	applied, err := appliedVersions(ctx, conn)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	pending, err := pendingMigrations(migrations, applied)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	for _, m := range pending {
		if err := applyMigration(ctx, conn, files, m, logger); err != nil {
			return fmt.Errorf("migrate: %s: %w", m.file, err)
		}
	}

	logger.InfoContext(ctx, "migrations up to date",
		"applied", len(pending),
		"total", len(migrations),
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return nil
}

// CheckSchema reports whether the database has exactly the migrations in files,
// and changes nothing. It is for commands that run next to the service, which
// is what migrates.
func CheckSchema(ctx context.Context, pool *pgxpool.Pool, files fs.FS) error {
	migrations, err := loadMigrations(files)
	if err != nil {
		return fmt.Errorf("check schema: %w", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&exists); err != nil {
		return fmt.Errorf("check schema: %w", err)
	}
	if !exists {
		return fmt.Errorf("check schema: %w", ErrSchemaBehind)
	}
	applied, err := readVersions(ctx, pool)
	if err != nil {
		return fmt.Errorf("check schema: %w", err)
	}
	pending, err := pendingMigrations(migrations, applied)
	if err != nil {
		return fmt.Errorf("check schema: %w", err)
	}
	if len(pending) > 0 {
		return fmt.Errorf("check schema: %w", ErrSchemaBehind)
	}
	return nil
}

// loadMigrations lists the .sql files at the root of files, sorted by
// version. Other files are ignored; a .sql file with a bad name is an error,
// so a typo cannot silently skip a migration.
func loadMigrations(files fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}

	var migrations []migration
	seen := make(map[int64]string)
	for _, entry := range entries {
		if entry.IsDir() || path.Ext(entry.Name()) != ".sql" {
			continue
		}
		match := migrationFile.FindStringSubmatch(entry.Name())
		if match == nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), ErrMigrationName)
		}
		version, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil || version == 0 {
			return nil, fmt.Errorf("%s: %w", entry.Name(), ErrMigrationName)
		}
		if other, ok := seen[version]; ok {
			return nil, fmt.Errorf("%s and %s: %w", other, entry.Name(), ErrDuplicateVersion)
		}
		seen[version] = entry.Name()
		migrations = append(migrations, migration{version: version, name: match[2], file: entry.Name()})
	}

	slices.SortFunc(migrations, func(a, b migration) int {
		return int(a.version - b.version)
	})
	return migrations, nil
}

// appliedVersions creates the bookkeeping table when it is missing and
// returns the versions it holds.
func appliedVersions(ctx context.Context, conn *pgxpool.Conn) (map[int64]bool, error) {
	const createTable = `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    bigint      PRIMARY KEY,
			name       text        NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`
	if _, err := conn.Exec(ctx, createTable); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	return readVersions(ctx, conn)
}

// querier is a pool or one of its connections.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// readVersions returns the versions the bookkeeping table holds.
func readVersions(ctx context.Context, conn querier) (map[int64]bool, error) {
	rows, err := conn.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	versions, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}

	applied := make(map[int64]bool, len(versions))
	for _, version := range versions {
		applied[version] = true
	}
	return applied, nil
}

// pendingMigrations returns the migrations not applied yet, and refuses a
// database this binary cannot safely move forward (see ErrUnknownMigration
// and ErrOutOfOrder).
func pendingMigrations(migrations []migration, applied map[int64]bool) ([]migration, error) {
	known := make(map[int64]bool, len(migrations))
	for _, m := range migrations {
		known[m.version] = true
	}
	var newest int64
	for version := range applied {
		if !known[version] {
			return nil, fmt.Errorf("version %d: %w", version, ErrUnknownMigration)
		}
		newest = max(newest, version)
	}

	var pending []migration
	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if m.version < newest {
			return nil, fmt.Errorf("%s: %w", m.file, ErrOutOfOrder)
		}
		pending = append(pending, m)
	}
	return pending, nil
}

// applyMigration runs one file and records it, in a single transaction.
func applyMigration(ctx context.Context, conn *pgxpool.Conn, files fs.FS, m migration, logger *slog.Logger) error {
	start := time.Now()

	statements, err := fs.ReadFile(files, m.file)
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		// After a commit the rollback reports ErrTxClosed, which is the
		// normal path. The context may be cancelled, so roll back without it.
		err := tx.Rollback(context.WithoutCancel(ctx))
		if err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			logger.WarnContext(ctx, "migration rollback failed", "version", m.version, "error", err)
		}
	}()

	// Without arguments pgx uses the simple query protocol, which accepts a
	// file with several statements.
	if _, err := tx.Exec(ctx, string(statements)); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", m.version, m.name); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	logger.InfoContext(ctx, "migration applied",
		"version", m.version,
		"name", m.name,
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return nil
}

// unlock releases the advisory lock. It runs even when ctx is cancelled. If
// the unlock fails the connection is closed instead of going back to the
// pool, because closing the session is the other way PostgreSQL drops the
// lock; a pooled connection that still held it would block every later run.
func unlock(ctx context.Context, conn *pgxpool.Conn, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
	defer cancel()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", migrationLockKey); err != nil {
		logger.WarnContext(ctx, "migration unlock failed, closing the connection", "error", err)
		if err := conn.Conn().Close(ctx); err != nil {
			logger.WarnContext(ctx, "close connection after failed unlock", "error", err)
		}
	}
}
