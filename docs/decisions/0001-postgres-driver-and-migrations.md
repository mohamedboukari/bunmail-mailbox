# 0001: PostgreSQL driver, migrations and blob storage

- **Status:** accepted
- **Issue:** [#2](https://github.com/mohamedboukari/bunmail-mailbox/issues/2)
- **Applies to:** `internal/db`, `migrations/`, `internal/messages` (blob store, built with the ingest milestone)

## Context

The service keeps users, mailboxes and message metadata in PostgreSQL (see [plan.md](../plan.md), section 5). Before the first table exists we have to fix three things: how the Go code talks to PostgreSQL, how the schema is created and changed, and where the message bytes live.

What weighs on the choice:

- The project keeps its dependency list short and reviews each addition (`CLAUDE.md`, Boundaries; threat T10 in `THREAT_MODEL.md`).
- It ships as one static binary in a distroless image, so nothing can depend on files or tools next to the binary.
- Several instances may start at the same time, and BunMail already takes a migration lock for that reason.
- IDLE (#12) needs a way to tell open sessions that mail arrived, also when ingest ran in another instance.

## Decision 1: driver

**`github.com/jackc/pgx/v5`, used through its own interface and pool (`pgxpool`), not through `database/sql`.**

Why:

- It is the maintained PostgreSQL driver for Go; `lib/pq` is in maintenance mode and points to pgx.
- Its own interface gives us what `database/sql` hides: `LISTEN` / `NOTIFY` on a dedicated connection (a candidate for the IDLE fan-out in #12), batches and `COPY` for bulk flag updates and large folders, and PostgreSQL types (`timestamptz`, arrays, `bytea`) without wrappers.
- The pool is built for it and is safe for concurrent sessions, which is the shape of an IMAP server: many long-lived sessions, short queries.
- Without arguments it sends a query over the simple protocol, so one migration file can hold several statements.

Rejected:

| Option | Why not |
| --- | --- |
| `database/sql` with `pgx/v5/stdlib` | Same dependency, fewer features: no `LISTEN`, no batches, no `COPY`, generic type handling. We do not plan to support another database, so the portable interface buys nothing |
| `database/sql` with `lib/pq` | Maintenance mode; its own README recommends pgx |
| An ORM or query builder (GORM, ent, bun) | Hides the SQL that `store.go` is meant to show, and adds a large dependency. Plain SQL in one file per feature is the rule here |

The version is pinned in `go.mod` like every dependency, and Dependabot bumps are reviewed by hand.

## Decision 2: migrations

**A small runner in `internal/db/migrate.go`, with the SQL files embedded in the binary (`migrations/`, `embed.FS`).**

How it works:

- Files are named `NNNN_name.sql` and applied in number order. A `.sql` file with another name is an error, so a typo cannot skip a migration.
- **Forward only.** There are no down migrations: a mistake is fixed by a new file. Down files are rarely tested and never safe for data, and a mail store is restored from a backup, not rolled back.
- The run holds a PostgreSQL **session advisory lock** (`pg_advisory_lock`) on one connection. Instances that start together queue on it: the first migrates, the others then find nothing to do. If an instance dies, PostgreSQL drops the lock with its session, so there is no stale lock to clear by hand.
- Each file runs in **one transaction together with its row** in `schema_migrations (version, name, applied_at)`. A failing file leaves no trace and is retried at the next start.
- It runs at startup, before anything listens. The service **refuses to boot** when a file fails, when the database has a version the binary does not contain (an older binary started on a newer schema), or when a pending file is numbered below an applied one (it would run against a schema it was not written for).

Known limits, accepted:

- A statement that cannot run in a transaction (`CREATE INDEX CONCURRENTLY`) is not supported. When a table grows large enough to need one, we add a per-file opt-out in the runner.
- A shipped migration must never be edited. The runner does not checksum files, so review has to hold that line.
- The database user needs the right to create tables in its schema. A setup that separates a migration user from the runtime user is not supported yet.

Rejected:

| Option | Why not |
| --- | --- |
| `pressly/goose` | Good tool, but a dependency (and its tree) for about 150 lines we can read and test here. Its lock support and Go migrations are more than we need |
| `golang-migrate/migrate` | Same, plus a "dirty" state that needs manual repair after a failed file, and separate up and down files we would not use |
| `jackc/tern` | Smallest of the three and pgx based, but mainly a CLI; embedding it brings its template engine along |
| A separate migration step outside the binary (CLI or init container) | One more thing to deploy and to forget. The binary that needs the schema should bring it |

If the runner ever needs checksums, out-of-order repair or non-transactional files in earnest, switching to goose is cheap: the files are plain SQL and `schema_migrations` maps to its version table.

## Decision 3: message bytes live outside PostgreSQL

Decided in the plan review (#22), recorded here because it shapes the schema in #3.

- **PostgreSQL holds metadata only.** The raw message is a file in a blob store, named by its **sha256**. Same hash, same file: every copy of a message (several recipients, COPY, MOVE) points at one blob, so copies cost nothing.
- The bytes are stored **exactly as received**, never decoded or normalised (`CLAUDE.md`, Security rules).
- The store sits behind a small `BlobStore` interface. The first implementation is a directory on a volume; S3 can be added behind the same interface without touching the callers.
- **Write order:** the blob first (temp file, fsync, rename into place), then the row. A crash in between leaves an unreferenced file, never a row without bytes.
- A **periodic sweep** removes blobs that no `messages` row points to. A blob is never deleted while a message references it (foreign key in #3).
- **Backups cover two places:** the database and the blob directory. A database backup alone restores mailboxes full of messages with no content. Take the database backup first and the blob directory second, so every row in the backup has its file; the extra files are what the sweep cleans up. The deployment docs (#15) and backups (#19) must say this.

Why not `bytea` or large objects in PostgreSQL: mail is large and written once. In the database it bloats every dump, the WAL and replication, and makes backups slow, while it gains nothing from transactions beyond what the write order above already gives.

## Consequences

- `DATABASE_URL` is required: the service does not start without a reachable PostgreSQL.
- New runtime dependency: `github.com/jackc/pgx/v5`. New test-only dependency: `github.com/testcontainers/testcontainers-go` with its `postgres` module, so integration tests start a real PostgreSQL in Docker (named in #3). Docker is therefore needed to run the full test suite; without it those tests are skipped locally and the coverage gate fails, so CI cannot pass by skipping them.
- Schema changes are a new SQL file in `migrations/` plus the code that uses it, in one PR.
