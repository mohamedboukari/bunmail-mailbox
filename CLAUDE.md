# CLAUDE.md

Guidance for AI coding assistants (Claude Code and others) working in this repository.

## Communication style

- **Plan before coding.** For any non-trivial task, present the plan (what changes and why, files, risks, how it will be verified) and wait for approval before editing.
- **Explain the "why" before each edit**: the problem it solves and why this approach. The maintainers are senior developers who want to co-decide.
- **Flag inconsistencies** with an issue, the plan or earlier decisions before acting on them.
- **No em dashes.** Never use `—` or `–` (em and en dash) in any output: prose, code comments, commit messages, PR descriptions, docs or chat. Rewrite with a comma, colon or full stop; do not swap in a hyphen. A Claude Code hook (`.claude/hooks/no-em-dash.ts`) enforces this.

## Project overview

`bunmail-mailbox` gives every address on a domain its own private mailbox, served over IMAP so any mail app can use it. It builds on [BunMail](https://github.com/mohamedboukari/bunmail), which stays the only mail server facing the internet.

- **Receiving:** BunMail fires the HMAC-signed `email.received` webhook; this service verifies it, fetches the original message with `GET /api/v1/inbound/:id/raw`, and stores it in the `INBOX` of each envelope recipient (RCPT TO) that has a mailbox. A periodic catch-up picks up anything a missed webhook left behind.
- **Reading:** mail apps connect over IMAP on port 993 (implicit TLS).
- **Sending:** mail apps send through BunMail's SMTP submission (port 465); this service creates one BunMail API key per device, restricted to the address of its user.

The full design, data model, IMAP feature phases and milestones are in `docs/plan.md`. Read it before starting any feature.

## Tech stack

- **Language:** Go (latest stable)
- **IMAP:** [`github.com/emersion/go-imap/v2`](https://github.com/emersion/go-imap) (`imapserver` package), a copy with our patch in `internal/third_party/`; we write the storage backend and auth
- **Database:** PostgreSQL through [`github.com/jackc/pgx/v5`](https://github.com/jackc/pgx) (`pgxpool`); migrations are SQL files in `migrations/`, embedded and applied at startup by `internal/db` (see `docs/decisions/0001-postgres-driver-and-migrations.md`)
- **Passwords:** app passwords only, argon2id (`golang.org/x/crypto/argon2`); no main account password until a web page needs one
- **Logging:** `log/slog`, JSON output
- **Deploy:** one static binary in a Docker image, next to BunMail
- **Requires:** BunMail 0.15.0 or later (exact raw messages and their envelope recipients, a catch-up cursor, trusted internal webhook hosts)

## Development commands

Go is pinned in `go.mod` (`go 1.27`, `toolchain go1.27.5`; `GOTOOLCHAIN=auto` downloads it). Dev tools are pinned in a separate `tools.mod` and run with `go tool -modfile=tools.mod <tool>`, so they never touch the server module; golangci-lint is a binary installed by `make tools`.

```bash
make tools                     # once: pinned golangci-lint binary + tools.mod downloads
make hooks                     # once: install the lefthook git hooks
make check                     # every CI gate in CI order (run before pushing)
make help                      # list all targets

go build ./...                 # build
make test                      # go test ./...
make test-race                 # go test -race -shuffle=on ./...
make cover-check               # race tests with coverage + thresholds (.testcoverage.yml)
make fmt / make fmt-check      # gofumpt + goimports through golangci-lint fmt
make lint                      # golangci-lint run (.golangci.yml)
make vet                       # go vet ./...
make tidy-check                # go mod tidy -diff for go.mod and tools.mod
make yaml-check                # yamlfmt -lint . (.yamlfmt.yaml)
make vuln                      # govulncheck ./...
make library-check             # our copy of go-imap is its release plus our patch
make deadcode                  # unreachable functions (advisory)
make changelog-new             # add a changie fragment (interactive)
```

Git hooks (`lefthook.yml`): pre-commit formats staged Go and YAML, lints new issues, checks `go mod tidy`, runs `go test -race ./...` and gitleaks when installed; commit-msg runs commitlint (`.commitlint.yaml`); pre-push runs govulncheck and the coverage gate.

## Architecture

```
IMAP sessions (internal/imapserver, thin protocol adapter over go-imap v2)
        ↓
Services (internal/<feature>/service.go) → PostgreSQL (internal/<feature>/store.go, internal/db)
        ↑
Ingest (internal/ingest: BunMail webhook → raw fetch → store per user)
```

- **Features** (`internal/<feature>/`): one package per feature (`users`, `mailboxes`, `messages`, `ingest`). Business logic sits in `service.go`; SQL sits in `store.go`. See Feature layout below.
- **IMAP** (`internal/imapserver/`): translates IMAP commands to service calls. No business logic and no SQL here.
- **BunMail client** (`internal/bunmail/`): the only code that calls BunMail's API. Its own package because both `ingest` and `users` need it, and `ingest` uses `users`.
- **Spam check** (`internal/spam/`): the only code that calls rspamd. It gives an opinion; what happens to the message is decided in `internal/ingest/`.
- **Management API** (`internal/management/`): HTTP API that manages the accounts, off by default. Thin: it checks the secret and calls the users service, so a rule for accounts belongs in `internal/users/`. Every request is documented in `docs/api.md`.
- **Installation** (`docker-compose.yml`, `docs/self-hosting.md`): operators follow the page word for word. When a setting, port, volume or log message on it changes, change the page in the same PR and run the commands of the changed step.
- **Middleware** (`internal/middleware/`): request or session context. The lockout after wrong logins is in `internal/users/`, so that every way to log in has it.
- **Database** (`internal/db/` and `migrations/`): connection pool, migration runner, SQL migrations.
- **Config** (`internal/config/`): env parsing and validation; the service refuses to boot on a bad value.
- **Helpers** (`internal/logx/`): shared helpers only (redaction, log context). See Boundaries.
- **Entry point** (`cmd/mailboxd/`): `main.go` loads config and handles start and stop, `serve.go` wires the packages, `admin.go` holds the commands that manage accounts.

### Layout

```
cmd/mailboxd/                   main.go (start, stop), serve.go (wiring), admin.go (account commands)
internal/
  config/      config.go, env.go, imap.go, bunmail.go, database.go, spam.go, management.go
  db/          db.go (pool), migrate.go
  users/       service.go, store.go, password.go (argon2id), throttle.go, sending_keys.go, types.go
  management/  handler.go, guard.go, serialize.go   (HTTP API to manage accounts)
  mailboxes/   service.go, store.go, types.go       (folders, UIDs, flags)
  messages/    service.go, flags.go, expunge.go, copy.go, watch.go, store.go, blobs.go, types.go   (raw bytes, blobs)
  rfc822/      parse.go, header.go, value.go, envelope.go   (finds the parts of a raw message)
  ingest/      handler.go (webhook, thin), service.go, catchup.go, store.go
  spam/        rspamd.go, types.go                  (asks rspamd about a message)
  bunmail/     client.go, inbound.go, sending_keys.go (BunMail API client)
  imapserver/  server.go, listener.go, connections.go, warner.go, certificate.go, session.go, idle.go, folders.go, fetch.go, content.go, flags.go, expunge.go, append.go, copy.go, search.go   (thin adapter over go-imap v2)
  middleware/  context.go
  logx/        redact.go, context.go
migrations/                     SQL migrations
docs/                           plan and module docs
```

### Feature layout

Each feature package follows this pattern. In Go a folder is a package, so the layers are files, not subfolders (subfolders would create import cycles and stuttering names).

```
internal/<feature>/
  ├── handler.go     ← thin HTTP or protocol entry (only where the feature has one)
  ├── service.go     ← business logic
  ├── store.go       ← the ONLY file with SQL for this feature
  ├── validate.go    ← input validation (request structs and checks)
  ├── serialize.go   ← response shaping (only where needed)
  └── types.go       ← types for this feature
```

## Code conventions

### General

- Use one package per feature under `internal/<feature>/` for domain logic.
- Keep handlers and the IMAP adapter thin; put business logic in `service.go`.
- Only `store.go` runs SQL. Services call their store; handlers never touch the database.
- A feature uses another feature only through that feature's service, never its store.
- Filenames are lowercase `snake_case.go`; exported names are `PascalCase`, unexported `camelCase`; no stutter (`users.Service`, not `users.UserService`).
- Prefer editing existing files over creating new ones. Follow existing patterns; keep changes minimal and focused; don't refactor unrelated code.
- Put a new configuration reader in its area file under `internal/config/` (shared parsers in `internal/config/env.go`), and a new section of the config in a `load<Section>()` builder there; `config.go` only assembles the `Config` struct.
- Split a source file by concern when it approaches about 600 lines, rather than growing it.

### Go specifics

- Follow Effective Go and the standard library's style; `gofumpt` is the formatter.
- **Errors:** wrap with context (`fmt.Errorf("store message: %w", err)`); never ignore an error; never `panic` outside `main` for expected failures. Define sentinel or typed errors in `types.go` and check them with `errors.Is` / `errors.As`.
- **Context:** every request, session and job takes a `context.Context` as its first parameter and honours cancellation.
- **No global mutable state.** Pass dependencies explicitly through constructors (`NewService(store, logger)`); define small interfaces at the consumer side, not next to the implementation.
- **Comments:** every exported identifier gets a doc comment, and every non-obvious decision a comment that explains why.

## Boundaries

- Never introduce new top-level folders except `cmd/`, `internal/`, `migrations/`, `docs/`, `.github/`, `.claude/`.
- Do not create shared helpers unless the same logic is needed in 3 or more packages and fits under `internal/logx/`.
- **No new dependency without explicit approval** from a maintainer.
- BunMail stays the only server facing the internet for SMTP: this service never listens on port 25.

## Security rules

This service stores private mail and passwords. Treat every change as security-sensitive.

- TLS only for IMAP (port 993). No plaintext login, ever.
- Passwords and app passwords hashed with argon2id; compare in constant time; lock out after repeated failures per IP and per account.
- The webhook endpoint verifies BunMail's HMAC signature and timestamp before doing anything else.
- **Store raw messages byte for byte.** Never decode, re-encode or normalise the stored message.
- **Route by envelope recipients only** (RCPT TO as BunMail accepted them), never by the `To:` or `Cc:` headers: the sender writes those.
- Every query is scoped to the authenticated user: a session can never reach another user's mailbox. Tests must try and fail.
- Secrets (the BunMail admin key, database URL) come from the environment, never from code, logs or errors.

## Logging

- Use `log/slog`, never `fmt.Println` or the `log` package.
- Log the outcome of each unit of work once (session closed, message ingested) with its IDs and a duration where it matters.
- Every failure path logs: `warn` for expected, handled failures, `error` for unexpected ones, with the IDs involved.
- **Never log** passwords, app passwords, API keys, message content, subjects or full addresses (redact addresses, for example `a***@example.com`).

## Tests

- Table-driven unit tests next to the code (`*_test.go`); prefer `t.Parallel()` and inject dependencies (for example `config.LookupFunc`) instead of touching global state such as the process environment.
- CI runs `go test -race -shuffle=on -covermode=atomic -coverprofile=cover.out ./...`, then the coverage gate (`.testcoverage.yml`: total 70%, per package 60%, `cmd/` excluded). Never lower a threshold to make a PR pass.
- Integration tests run against a real PostgreSQL (Docker; `internal/db/dbtest` gives each test its own empty database) and a real go-imap client; they must not touch the network beyond localhost.
- Every behaviour change gets a test. For a bug fix, show the test fails on the old code.
- IMAP behaviour is also checked by hand against real clients (Apple Mail, Thunderbird, Outlook) before a milestone is closed.

## Documentation

- Keep `docs/plan.md` true: when a decision changes, update it in the same PR. Keep `ARCHITECTURE.md` (structure, data model, ports) and `THREAT_MODEL.md` (mitigations, residual risks) true the same way.
- **Changelog through changie, never by hand.** Each PR adds a fragment with `make changelog-new` or `go tool -modfile=tools.mod changie new --interactive=false --kind <Kind> --body "<text>" --custom Issue=<N>` (kinds: Added, Changed, Deprecated, Removed, Fixed, Security). It lands in `.changes/unreleased/`; `CHANGELOG.md` is regenerated at release by `changie batch` + `changie merge` (see `.claude/skills/release/SKILL.md`). The CI `changelog` job fails a PR touching `cmd/`, `internal/`, `migrations/`, `go.mod` or `Dockerfile` without a fragment, unless it carries the `skip-changelog` label (internal-only changes).
- Document every environment variable (name, default, bounds) in `.env.example` and the docs.

## Workflow

- **Every change starts from an issue.** Branch `<type>/<issue>-<slug>`; types: `feat`, `fix`, `chore`, `ci`, `docs`, `test`, `refactor`, `perf`, `build`.
- Conventional commits with a "why" body and `Closes #<issue>`; the commit-msg hook and the CI PR-title check enforce `.commitlint.yaml` (header at most 100 characters).
- Never `--no-verify`, never amend a pushed commit, never force-push `main`.
- Run `make check` before pushing; it runs the same gates as CI.
- Every GitHub Action is pinned by full commit SHA with a `# vX.Y.Z` comment; keep `permissions` least-privilege and `persist-credentials: false`. Check workflow changes with `uvx zizmor .github/` and `actionlint`.
- Use the `/ship` skill (`.claude/skills/ship/SKILL.md`) to take an issue to a merged PR, and `/release` (`.claude/skills/release/SKILL.md`) to cut a version.
