# Architecture

How bunmail-mailbox is built and how it fits next to BunMail. The full design rationale, IMAP feature phases and milestones are in [docs/plan.md](docs/plan.md); this file describes the structure the code follows.

> **Status:** scaffolding. `cmd/mailboxd`, `internal/config`, `internal/db`, `internal/logx` and the (still empty) `migrations/` exist; every other package below is planned and lands with its milestone.

## Components

| Component | Package | Role |
| --- | --- | --- |
| Entry point | `cmd/mailboxd` | Loads config, wires the packages, handles graceful shutdown |
| Config | `internal/config` | Reads and validates the environment; refuses to boot on a bad value |
| IMAP server | `internal/imapserver` | Thin adapter over `go-imap/v2`'s `imapserver`: protocol in, service calls out. No SQL, no business logic |
| Users | `internal/users` | Accounts, argon2id passwords, app passwords, per-user BunMail sending keys |
| Mailboxes | `internal/mailboxes` | Folders, SPECIAL-USE, UIDVALIDITY, UID allocation, flags |
| Messages | `internal/messages` | Metadata, de-duplication, and the blob store: raw RFC 822 bytes on disk named by sha256 (stored byte for byte, shared by every copy) |
| Ingest | `internal/ingest` | BunMail `email.received` webhook and catch-up poll: verify HMAC, fetch raw, spam check (rspamd), store per envelope recipient |
| Middleware | `internal/middleware` | Login throttling, request and session context |
| Database | `internal/db`, `migrations/` | PostgreSQL pool (`pgx` v5), migration runner, SQL migrations embedded in the binary |
| Helpers | `internal/logx` | Address redaction, log context |

Rules that keep the layers honest (see CLAUDE.md): only `store.go` files run SQL; a feature reaches another feature only through its service; the IMAP adapter and HTTP handlers stay thin.

```
IMAP sessions (internal/imapserver)
        |
        v
Services (internal/<feature>/service.go) --> PostgreSQL (store.go, internal/db)
        ^
        |
Ingest (internal/ingest: webhook -> raw fetch -> store per user)
```

## Data flow

### Receiving

1. A message reaches BunMail on port 25 (MX). BunMail applies its STARTTLS, DNSBL and rate limit checks and stores the exact bytes (BunMail 0.14.0 or later).
2. BunMail POSTs the HMAC-signed `email.received` webhook to bunmail-mailbox's internal URL.
3. `ingest` verifies the signature and timestamp **before anything else**, then fetches `GET /api/v1/inbound/:id/raw` with the BunMail admin key.
4. rspamd scores the message; likely spam goes to `Junk` instead of `INBOX` (if rspamd is down, `INBOX` and a warning).
5. For each **envelope recipient** (RCPT TO, never the `To:` or `Cc:` headers) that belongs to a user, it writes the blob once (named by sha256) and adds a `messages` row to that user's mailbox, keyed on (user, BunMail inbound id) so a retried webhook never creates a second copy. Envelope recipients need [BunMail #506](https://github.com/mohamedboukari/bunmail/issues/506). Recipients without a mailbox are ignored and logged, or go to the optional catch-all user.
6. Sessions selecting that mailbox are notified (IDLE).

A periodic catch-up job lists BunMail's inbound mail and runs steps 3 to 6 for anything not stored yet, so mail sent while bunmail-mailbox was down longer than BunMail's webhook retries (about 81 minutes) still arrives.

### Reading

Mail apps connect to port 993 (implicit TLS), log in with the address and an app password, and use IMAP commands that `imapserver` maps to service calls. Every query is scoped to the authenticated user.

### Sending

Mail apps send through BunMail's SMTP submission (465 or 587), authenticated with a per-user BunMail API key restricted to the user's own address. bunmail-mailbox creates that key at user creation through BunMail's API. Phase 2 may add its own submission port that relays to BunMail (see docs/plan.md, section 6).

## Layout

```
cmd/mailboxd/main.go            wiring, graceful shutdown
internal/
  config/      config.go, env.go, imap.go, bunmail.go, database.go
  db/          db.go (pool), migrate.go
  users/       service.go, store.go, password.go (argon2id), types.go
  mailboxes/   service.go, store.go, types.go
  messages/    service.go, store.go, types.go
  ingest/      handler.go, service.go, bunmail_client.go
  imapserver/  server.go, session.go, ...
  middleware/  throttle.go, context.go
  logx/        redact.go, context.go
migrations/                     SQL migrations (NNNN_name.sql) and migrations.go, which embeds them
docs/                           plan, decisions (docs/decisions/) and module docs
```

Repository tooling: `Makefile` (all gates, `make check`), `tools.mod` (pinned dev tools run with `go tool -modfile=tools.mod`), `lefthook.yml` (git hooks), `.golangci.yml`, `.yamlfmt.yaml`, `.commitlint.yaml`, `.changie.yaml` and `.changes/` (changelog fragments), `.testcoverage.yml`, `.goreleaser.yaml` and `Dockerfile` (release), `.github/workflows/` (CI, security, CodeQL, release).

## Database and migrations

The decisions and the rejected options are in [docs/decisions/0001-postgres-driver-and-migrations.md](docs/decisions/0001-postgres-driver-and-migrations.md).

- **Driver:** `jackc/pgx` v5 through its own pool (`pgxpool`), opened from `DATABASE_URL` and pinged at startup.
- **Migrations:** SQL files named `NNNN_name.sql` in `migrations/`, embedded in the binary and applied at startup by `internal/db`, before anything listens. Forward only, in number order, each file in one transaction with its row in `schema_migrations` (version, name, applied_at).
- **Lock:** the run holds a PostgreSQL session advisory lock, so instances that start together never migrate twice: one migrates, the others wait and find nothing to do.
- **Refusing to boot:** a failed file, a database that has a migration the binary does not know (an older binary on a newer schema), or a pending file numbered below an applied one all stop the start.

## Data model (PostgreSQL, planned)

| Table | Holds |
| --- | --- |
| `users` | email address (unique), password hash (argon2id), status, created_at |
| `app_passwords` | user_id, name, hash (argon2id), created_at, last_used_at, revoked_at |
| `mailboxes` | user_id, name, SPECIAL-USE flag, UIDVALIDITY, next UID, highest MODSEQ |
| `messages` | mailbox_id, UID, blob_id, BunMail inbound id (nullable for APPENDed mail; unique per user when set), size, internal date, flags, MODSEQ |
| `message_blobs` | sha256 (key), size, storage key. The bytes live in the blob store on disk, never decoded or normalised |
| `ingest_state` | catch-up high-water mark (last BunMail `received_at` processed) |

Every row a session can reach hangs off `users.id`, and every store query filters on it.

The blob store is a directory on a volume (S3 can be added behind the same interface). A blob is written first (temp file, fsync, rename), then its row; a periodic sweep removes blobs no message points to. Backups cover the database and the blob directory.

## Ports

| Port | Who listens | Purpose |
| --- | --- | --- |
| 993 | bunmail-mailbox | IMAP over implicit TLS, the only port it publishes |
| internal HTTP (planned) | bunmail-mailbox | `email.received` webhook, reachable from BunMail only, never published |
| 11333 (internal) | rspamd | spam check called by `ingest`, never published |
| 25 | BunMail | inbound mail from the internet; bunmail-mailbox never listens on 25 |
| 465 / 587 | BunMail | SMTP submission from mail apps |

## Deployment

- One static binary (`CGO_ENABLED=0`, `-trimpath`) in a distroless `static` image running as non-root (UID 65532), published to `ghcr.io/mohamedboukari/bunmail-mailbox` for linux/amd64 and linux/arm64 with build provenance attestations.
- Runs next to BunMail with its own PostgreSQL database (or schema), a volume for the blob store and an rspamd container. Configuration comes from the environment only; see [.env.example](.env.example).
- TLS: bunmail-mailbox reads the certificate and key files itself (the reverse proxy only does HTTP) and reloads them on renewal.
- In BunMail: create an admin key for bunmail-mailbox and an `email.received` webhook pointing at its internal URL.
- Releases are cut by tagging `vX.Y.Z` after the changie release PR; GoReleaser builds the archives and images (see `.claude/skills/release/SKILL.md`).
