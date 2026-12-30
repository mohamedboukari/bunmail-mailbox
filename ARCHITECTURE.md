# Architecture

How bunmail-mailbox is built and how it fits next to BunMail. The full design rationale, IMAP feature phases and milestones are in [docs/plan.md](docs/plan.md); this file describes the structure the code follows.

> **Status:** `cmd/mailboxd` receives mail: it takes BunMail's webhook, looks for mail the webhook missed, and stores each message for its recipients. Accounts and app passwords are managed with the `mailboxd user`, `mailboxd app-password` and `mailboxd sending-key` commands, or by another program through the management API. Mail apps can log in over IMAP, see their folders, read messages and change their flags; deleting them follows. `internal/middleware` is planned and lands with its milestone.

## Components

| Component | Package | Role |
| --- | --- | --- |
| Entry point | `cmd/mailboxd` | Loads config, wires the packages, handles graceful shutdown |
| Config | `internal/config` | Reads and validates the environment; refuses to boot on a bad value |
| IMAP server | `internal/imapserver` | Thin adapter over `go-imap/v2`'s `imapserver`: protocol in, service calls out. No SQL, no business logic |
| Users | `internal/users` | Accounts, app passwords (argon2id), login check and lockout, the BunMail sending key of each device |
| Management API | `internal/management` | HTTP API to manage users and devices, off by default. Checks the secret, calls the users service, shapes the answers |
| Mailboxes | `internal/mailboxes` | Folders, SPECIAL-USE, UIDVALIDITY, UID allocation, flags |
| Messages | `internal/messages` | Metadata, de-duplication, and the blob store: raw RFC 822 bytes on disk named by sha256 (stored byte for byte, shared by every copy) |
| Message parser | `internal/rfc822` | Finds the header, the parts and the envelope of a raw message. Knows nothing about IMAP or storage |
| Ingest | `internal/ingest` | BunMail `email.received` webhook and catch-up poll: verify HMAC, fetch raw, spam check (rspamd), store per envelope recipient |
| BunMail client | `internal/bunmail` | The only code that calls BunMail's API: reads a received message, creates, lists and revokes the sending keys of the devices. Used by `ingest` and `users` |
| Middleware | `internal/middleware` | Request and session context |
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

1. A message reaches BunMail on port 25 (MX). BunMail applies its STARTTLS, DNSBL and rate limit checks and stores the exact bytes and the envelope recipients (BunMail 0.15.0 or later).
2. BunMail POSTs the HMAC-signed `email.received` webhook to bunmail-mailbox's internal URL.
3. `ingest` verifies the signature and timestamp **before anything else** (see "Webhook receiver" below), answers BunMail at once and queues the inbound email id; a worker then fetches the envelope recipients (`GET /api/v1/inbound/:id`) and the message itself (`/:id/raw`) with the BunMail admin key (see "BunMail client" below).
4. With `RSPAMD_URL` set, rspamd scores the message and likely spam goes to `Junk` instead of `INBOX` (see "Spam check" below).
5. For each **envelope recipient** (RCPT TO, never the `To:` or `Cc:` headers) that belongs to a user, it writes the blob once (named by sha256) and adds a `messages` row to that user's mailbox, keyed on (user, BunMail inbound id) so a retried webhook never creates a second copy, and never brings back a message the user deleted. Recipients without a mailbox are ignored and logged, or go to the optional catch-all user (`INGEST_CATCHALL_ADDRESS`). A disabled user still receives mail: disabling stops the login, and nothing is missing when they are enabled again.
6. Sessions of that user that wait with `IDLE` get a signal and look for changes.

A periodic catch-up job lists BunMail's inbound mail and runs steps 3 to 6 for anything not stored yet, so mail sent while bunmail-mailbox was down longer than BunMail's webhook retries (about 81 minutes) still arrives.

### Spam check

`internal/spam` sends each new message once, whoever its recipients are, to `POST /checkv2` of an rspamd scan worker. rspamd decides with its own limits, and the actions `add header`, `rewrite subject`, `reject`, `quarantine` and `discard` mean `Junk`. Nothing is refused or deleted: BunMail has accepted the message already. The score is kept in `messages.spam_score`, and the log has it with the names of the rules, never their details, because those quote the message.

- **No answer means `INBOX`** and a warning: rspamd is down, slower than 10 seconds or answers something else. The first failed check is tried once more after 10 seconds, so a restart of rspamd lets no spam through; while it stays down, the next messages do not wait. Only a stop of the service during the check leaves the message for the next start.
- **The sender comes from BunMail**, which returns the address, the HELO name and MAIL FROM of the connection. rspamd would otherwise take an address from the `Received` headers, and the sender writes those. When BunMail has none, rspamd is told `127.0.0.1`: it then skips the checks of the sender and only looks at the content.
- **Mail apps are not checked:** what they store with `APPEND` is the user's own.

### Webhook receiver

`internal/ingest/handler.go` is the only HTTP endpoint, `POST /webhooks/bunmail` on `WEBHOOK_LISTEN_ADDR`. It checks a request in order of cost and trust, and stops at the first failure:

1. `POST` only (`405` otherwise).
2. `X-BunMail-Signature` and `X-BunMail-Timestamp` present, and the timestamp within `WEBHOOK_TOLERANCE_SECONDS` of the local clock in either direction (`401`). No body byte is read before this.
3. Body read with a 64 KiB cap (`413`).
4. Signature: hex HMAC-SHA256 over `<timestamp>.<raw body>` with `BUNMAIL_WEBHOOK_SECRET`, compared in constant time (`401`).
5. Replay: a signature that was already accepted is refused (`401`). Accepted signatures are remembered in memory until their timestamp leaves the window. BunMail signs every retry again with a fresh timestamp, so a real retry is a new request and passes; storing the same message twice is prevented by the database (see "Data model").
6. Only now the JSON is parsed. Events other than `email.received` get `204` and are ignored; a missing or malformed `inboundEmailId` gets `400`.
7. The id goes to the ingest queue and the answer is `202`. A full queue answers `503`, and BunMail retries.

A refused request gets a bare status code. The reason is logged at `warn` with the remote address, and never the secret, the signature, a header value or anything from the body.

### Ingest worker

`internal/ingest/service.go` works off the queue one message at a time, so the UIDs of a mailbox follow the order of the events.

- It asks BunMail for the envelope recipients, finds their users, and drops those who already received the message. The message itself is only downloaded when someone still needs it.
- The raw bytes are on disk, flushed, before any row points at them. Each user's copy is one transaction, and a failure for one user does not keep the others from their mail.
- A temporary failure is tried again after 1, 5 and 30 seconds, or later when BunMail asks for it (at most a minute). A message BunMail no longer has, one that is too large, a refused key and a user without an `INBOX` are not tried again.
- The queue is in memory (1000 events). Whatever is still in it at a stop, or failed every attempt, is still in BunMail, where the catch-up finds it.
- A failure that hits several users is only final when it is for each of them, so one user without an `INBOX` never costs another their next attempt.

### Catch-up

`internal/ingest/catchup.go` runs at startup and then every 5 minutes (`INGEST_CATCHUP_INTERVAL_SECONDS`), next to the worker and through the same code.

- It reads `GET /api/v1/inbound` oldest first, 10 messages at a time: `since` for the first page, then the `nextAfter` cursor. The list already names the envelope recipients, so a message that is stored costs no further request.
- `ingest_state` keeps the received time of the last message it dealt with, saved after each page. Every run starts one hour before it, because a message with an earlier time can become visible after one with a later time. It never goes back past the installation: older mail in BunMail is not imported.
- A temporary failure is tried again like in the worker. If it lasts, the run stops there and the next one continues from the same place, so no message is passed over. A message that can never be stored (gone from BunMail, too large) is logged once and passed.
- When a page fails, it asks for one message at a time, in case BunMail cannot put the whole page together.
- Each run logs one line: seen, ingested, skipped, failed and the duration.

### BunMail client

`internal/bunmail` makes every call to BunMail, with one admin key. An admin key sees one BunMail workspace, so one bunmail-mailbox serves one workspace.

- **Limits:** 60 seconds for a whole call, 32 MiB for a raw message (BunMail accepts 10 MiB), 8 MiB for a JSON answer. An answer over the limit or cut short is an error, never a shorter message.
- **Message bodies are dropped while they arrive.** BunMail puts the parsed body next to the recipients, and one hostile 10 MiB message can make that more than 100 MiB of JSON. Every JSON string is cut at 4096 characters on the way in, so the size of a body never decides whether its recipients can be read.
- **Only BunMail's answers count:** the content type must match, so a proxy's error page is never stored as mail. Redirects are not followed, so the key never goes to another address.
- **Errors** hold the status, BunMail's error code and how long it asks to wait (100 requests per minute and key by default), and never the key or the body.
- **Sending keys** are always limited to one address. BunMail reads an empty list of senders as "any address", so an unusable address is refused before the call, and a key that comes back with more rights than asked for is revoked.

### Reading

Mail apps connect to port 993 (implicit TLS), log in with the address and an app password, and use IMAP commands that `imapserver` maps to service calls. Every query is scoped to the authenticated user.

- **Encrypted from the first byte.** There is no unencrypted port and no STARTTLS, and TLS is 1.2 or later. The service refuses to start without a usable certificate. A new connection looks at the certificate files, at most once a minute, and loads them when they changed; a pair that cannot be used is logged as an error and the previous one stays.
- **Limits:** 1,000 connections at once, 10 seconds to start encryption, 1 minute to log in, 30 seconds of work for one command, and the library's own limit on silence. A command has at most 50 KiB with everything in it, except the message of an `APPEND`, and a search at most 100 `NOT`, `OR` and brackets. Before the login, only the commands for the login are read. One client may have 50 connections open (`IMAP_MAX_CONNECTIONS_PER_IP`), and a connection ends after 3 wrong logins. A client is an IPv4 address or an IPv6 /64 network.
- **A session ends with its login.** Once a minute an open session checks that its user is active and its app password is not revoked. When the database cannot be asked, the session goes on.
- **Warnings that anybody on the internet can cause** (refused connections, failed encryption, logins from a locked client) are logged once a minute for each kind, with how many were left out.
- **A login that could not be checked** is answered with `UNAVAILABLE`, not with "wrong password", so a mail app does not ask for a new one.
- **Folders:** `LIST`, `LSUB`, `STATUS`, `SELECT` and `EXAMINE`, with `/` between levels. The role of a folder (`\Sent`, `\Trash`, ...) is always listed, because many mail apps never ask for it. Every folder counts as subscribed, and hiding one is refused. `EXAMINE` opens a folder read-only; the library does not enforce that, so the session remembers it and each command that writes has to check it.
- **A folder of another user does not exist:** the lookup takes the user of the login, and the answer is the same as for a name nobody has.
- **Message numbers stay as they are.** A session keeps the UIDs of its open folder, and the place in that list is the message number. New mail is added at the end and reported after the next command, or at once to a client that waits with `IDLE`.
- **Messages are sent from disk** exactly as they were received, in small pieces and never as a whole in memory. Only chosen header fields are collected first, at most 1 MiB for each message of a command. A client may download only a range of one. It has 1 minute for each piece instead of a limit for the whole message, so a large attachment also arrives over a slow line.
- **A message whose file is missing or has the wrong length** is logged and left out, and the command ends with `CORRUPTION`. If the file ends while it is being sent, the connection is closed: the client would take anything else for the rest of the message.
- **The parts of a message** are found by our own parser, `internal/rfc822`, each time they are asked for; nothing about them is stored. It only says where a part begins and ends, so what is sent are the bytes that were received. A list of messages reads only the header of each. The parser of the library is not used: it fails on broken mail and needs far too much memory for some messages.
- **No message is an error.** Broken mail is common and has to be readable. A line in the header that is no field is skipped, and a part that cannot be taken apart is shown as plain text.
- **Limits of the parser:** 50 levels, 1,000 parts, and 256 KiB of one header (1 MiB of all in a message). What lies behind them is still in the message, only not described.
- **Flags:** a mail app can change the five system flags and set keywords of its own (labels), at most 32 per message with 64 characters each. Downloading a message marks it as read, unless the client asks with `PEEK` or opened the folder read-only. When marking fails, the message is delivered all the same.
- **Every change gets the next MODSEQ of its folder,** under the row lock of the mailbox that new mail takes too, so changes become visible in order. A session remembers the MODSEQ it has seen, and after each command asks for what came later: new mail, flags changed by another device, and removed messages. It does not repeat its own changes, unless another one came in between.
- **Large changes go in steps** of 1,000 messages, so new mail does not wait for all of them. When one step fails, the ones before it stay.
- **Removing messages is final.** `EXPUNGE`, `UID EXPUNGE` and `CLOSE` remove what a client marked with `\Deleted`. The flag is checked again under the row lock, so a message that another device has just unmarked stays. The file stays until the sweep (#40), because other users can have the same message. Each step that removes something is logged with the user, the folder and how many.
- **How a session learns that a message is gone:** nothing keeps a record of removed messages. When the folder has fewer messages than the session knows, it reads the list of UIDs again and reports what is missing. It does so only after commands where IMAP allows it, so never after `FETCH`, `STORE` or `SEARCH`: a client may have sent its next command already, with the old numbers. Until then a removed message keeps its number and is left out of the answers.
- **Push:** with `IDLE` a client is told about new mail, changed flags and removed messages of its open folder as they happen. `internal/messages` gives a signal after each change, to every waiting session of that user (`watch.go`), and the session then looks for changes in the same way as after a command (`idle.go`). It looks at most once a second, so many changes arrive together, and once a minute without a signal, for example after the database was down. The signals stay inside the process, which is enough for one instance; more would need `LISTEN` / `NOTIFY` of PostgreSQL.
- **Waiting clients:** one `IDLE` lasts at most 30 minutes, which clients know (RFC 2177). A connection without traffic is checked every 2 minutes and dropped when nobody answers. More often would keep waking up phones.
- **Storing messages:** `APPEND` keeps a sent message or a draft exactly as the client sends it, with its date and flags, and returns its UID (`APPENDUID`). The limit is 36 MiB, which is more than BunMail sends at its highest setting. The bytes go to disk while they arrive, never as a whole in memory, and the client has 1 minute for each piece. When the connection ends in the middle, nothing is kept.
- **A label that cannot be stored does not cost the message:** with `APPEND`, unlike `STORE`, it is left out and the rest is kept. A folder that does not exist is refused with `TRYCREATE`, also by `COPY` and `MOVE`; creating folders is #17.
- **Copying and moving:** a copy is a new row that points to the same file, with the same flags and date. A move changes the folder and the UID of the row, so a message is never in both folders or in none, and one that BunMail delivers again does not come back. The answer has the new UIDs (`COPYUID`). Both are all or nothing, unlike flags and removing: IMAP demands it for `COPY`, and a folder that is half moved helps nobody. The rows of both folders are locked, always in the same order. A session with the source folder open learns that a message is gone as after `EXPUNGE`.
- **`SEARCH`** works by number, flag, arrival date and size. A search in the text or the headers is refused until #17.
- **On a stop** every client gets a `BYE` and has 3 seconds to take it.
- **`go-imap` is a beta**, pinned to an exact version, with a small patch of ours for the limits on commands ([internal/third_party](internal/third_party/README.md)). Only `internal/imapserver` uses it. What the library does not do is done there: the limits before the login, waiting for sessions at a stop, and a context for each command.

### Accounts and logins

`internal/users` creates accounts and checks logins. There is no open signup, and no main account password: mail apps only use app passwords, so nothing would check one before there is a web page.

- **The operator manages accounts** with commands of the same binary (`cmd/mailboxd/admin.go`): `mailboxd user add|list|disable|enable|delete`, `mailboxd app-password add|list|revoke` and `mailboxd sending-key renew`. They read `DATABASE_URL`, and the settings of BunMail when they create or revoke a sending key, and refuse to work on a database that does not have exactly their migrations: only the service migrates. Results go to the terminal, never to the log.
- **Another program can manage them too**, through the management API (see below). Both only call the users service, so they have the same rules.
- **Creating a user** also creates `INBOX`, `Sent`, `Drafts`, `Trash`, `Junk` and `Archive` (`internal/mailboxes`) in the same transaction, so a user without an `INBOX` never exists.
- **An app password** has 20 characters in groups of 4 and is made by the service, one per device. It is shown once. Capitals, missing dashes and the letters o, i and l for 0 and 1 are accepted when it is typed.
- **The first group is a label, not a secret.** It is stored as it is and finds the one row to check, so a login costs one hash however many devices a user has. The other 16 characters are 80 random bits, stored as an argon2id hash (19 MiB, 2 passes, 1 thread) that carries its own costs, so they can be raised later.
- **A refused login says nothing.** An unknown address, a wrong or revoked password and a disabled user get the same error after the same query and one hash. A database that is down is another error, so a mail app does not ask for a new password.
- **At most 2 hashes run at once** (38 MiB); other logins wait. Give the container at least 128 MB, and when it has a memory limit set `GOMEMLIMIT` to about 80% of it (`100MiB` for 128 MB). Go does not see the limit by itself, and many logins at once then use all of it.
- **Lockout:** 10 different wrong logins from one client within 15 minutes lock that client for 15 minutes (`internal/users/throttle.go`). Until then every login from it is refused before any work, a right one too, with `UNAVAILABLE` and not "wrong password". Results of checks that were still running are not told either. Sessions that are already open go on.
- **The client is locked, never the account.** Otherwise anybody who knows an address could lock its owner out.
- **The same wrong login counts once** and is refused without a new check for 5 minutes, so a phone that keeps trying a revoked password does not lock the laptop next to it. For the same reason a login that was refused may take up to 5 minutes to work after the user is enabled again.
- **The counts are in memory**, for at most 10,000 clients. A restart clears them, which is also how an operator unlocks a client early.
- **The service must see the address of the client.** Behind a TCP proxy all clients share one address, and one of them can lock out all. Docker keeps the address on a published IPv4 port, but IPv6 connections can go through its own proxy and then all look the same: publish the port on IPv4 only (`0.0.0.0:993:993`) and give the mail host no AAAA record, unless the Docker network has IPv6 too.
- **Disabling** a user stops logins and sending, and keeps their mail and app passwords. **Deleting** one removes both for good; the files of the messages stay in the blob store until the sweep (#40).

### Sending

Mail apps send through BunMail's SMTP submission (465 or 587), authenticated with a BunMail API key that is restricted to the user's own address. bunmail-mailbox creates and revokes these keys through BunMail's API (`internal/users/sending_keys.go`). Phase 2 may add its own submission port that relays to BunMail (see docs/plan.md, section 6).

- **One key per device,** made together with its app password and shown with it, once. A key cannot be shown again, so with one key per user every new device would need a new key on all the others. It also lets an operator cut off one lost phone.
- **Both passwords or none.** The key is made first. When the app password cannot be stored, or BunMail cannot be reached, nothing is left behind: a key that was already made is revoked. If that fails too, the process ends in between, or BunMail makes the key only after the service gave up waiting, a key stays in BunMail that nobody has ever seen.
- **Only the id of a key is stored** (`sending_keys`), never the key. In BunMail it is called `Mailbox: <device>`, without the address, because BunMail logs the names of keys.
- **What ends a device ends its key:** revoking the app password, renewing the key, and disabling or deleting the user. The change in the database comes first, so receiving stops in any case. Then the command revokes the key in BunMail.
- **A key that must stop is never forgotten.** When BunMail does not answer within 10 seconds, the command says that the key still works and ends with an error, and the service tries again every minute. Which keys have to go is not a list of its own: it is every key in `sending_keys` without a live app password of an active user. A row is removed only after BunMail has confirmed.
- **After a user is enabled again** their devices can receive at once, but BunMail cannot revive a revoked key: `mailboxd sending-key renew` gives a device a new one. `mailboxd app-password list` shows which devices can send.
- **Mail that BunMail has accepted but not yet delivered** when a key is revoked is not sent any more. That is BunMail's rule.

### Management API

`internal/management` lets another program, such as BunMail's dashboard, do what the commands do. The requests and answers are in [docs/api.md](docs/api.md).

- **Off by default.** Without `MANAGEMENT_API_SECRET` its paths do not exist. The secret must differ from the webhook secret and the BunMail API key, or the service does not start.
- **On the port of the webhook**, which is never published. A second port would be one more to keep closed. The time limit for an answer on that port is made for the webhook, so the API extends it after it has accepted the secret.
- **The secret comes first** (`guard.go`): it is compared in constant time before the body is read and before the path is looked at. 10 wrong ones within a minute refuse that IP address for a minute. Each IPv6 address counts for itself, because the containers of a private network share a /64.
- **Ids in the paths, never addresses**, so proxies and logs do not collect them. Deleting a user also needs their address in the body: a wrong id must not cost anyone their mail.
- **A change that is made is a success**, also when BunMail could not be reached to stop a sending key. The answer then says `sendingKeyPending`, and the service goes on trying.
- **A stop of the service cancels its requests**, because one may wait for BunMail for longer than a shutdown lasts.

## Layout

```
cmd/mailboxd/                   main.go (start, stop), serve.go (wiring), admin.go (account commands)
internal/
  config/      config.go, env.go, imap.go, bunmail.go, database.go, management.go
  db/          db.go (pool), migrate.go
  users/       service.go, store.go, password.go (argon2id), throttle.go (lockout), sending_keys.go, types.go
  management/  handler.go, guard.go (secret and limit), serialize.go   (HTTP API, only calls users)
  mailboxes/   service.go, store.go, types.go
  messages/    service.go, flags.go (rules for flags), expunge.go, copy.go, watch.go (signals), store.go, blobs.go (raw bytes on disk), types.go
  rfc822/      parse.go (parts), header.go, value.go, envelope.go (raw message -> where its parts are)
  ingest/      handler.go, service.go, catchup.go, store.go
  bunmail/     client.go, inbound.go, sending_keys.go, shorten.go, types.go
  imapserver/  server.go, listener.go (TLS), connections.go (limits), warner.go, certificate.go (reload), session.go, idle.go (push), folders.go, fetch.go, content.go (parts of a message), flags.go, expunge.go, append.go, copy.go, search.go, unavailable.go, logger.go
  middleware/  context.go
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

## Data model (PostgreSQL)

Created by the files in `migrations/`. Every id is a `bigint` identity column unless noted; every timestamp is `timestamptz`.

| Table | Columns | Constraints |
| --- | --- | --- |
| `users` | `id`, `address`, `status` (`active` or `disabled`), `created_at` | `address` unique and stored lowercase |
| `app_passwords` | `id`, `user_id`, `name`, `label`, `password_hash` (argon2id), `created_at`, `last_used_at`, `revoked_at` | `user_id` references `users`, on delete cascade. Unique (`user_id`, `label`), and (`user_id`, `name`) among the live ones. A revoked password keeps its row and gives its name free |
| `sending_keys` | `bunmail_key_id` (the primary key), `app_password_id`, `created_at` | `app_password_id` unique, references `app_passwords`, on delete **set null**: the row outlives the device until its key is revoked in BunMail |
| `mailboxes` | `id`, `user_id`, `name`, `special_use` (`\Sent`, `\Drafts`, `\Trash`, `\Junk`, `\Archive` or null), `uid_validity`, `next_uid`, `highest_modseq`, `created_at` | `user_id` references `users`, on delete cascade. Unique (`user_id`, `name`); INBOX is only stored in capitals, because IMAP treats it as case-insensitive; at most one mailbox per user and special use. `uid_validity` and `next_uid` between 1 and 4294967295 |
| `message_blobs` | `sha256` (`bytea`, 32 bytes, the primary key), `size`, `storage_key`, `created_at` | `storage_key` unique. The bytes live in the blob store on disk, never decoded or normalised |
| `messages` | `id`, `user_id`, `mailbox_id`, `uid`, `blob_id`, `bunmail_inbound_id` (null for APPENDed mail), `size`, `internal_date`, `flags` (`text[]`: system flags and keywords), `modseq`, `spam_score` (null when there was no spam check) | (`mailbox_id`, `user_id`) references `mailboxes`, on delete cascade. `blob_id` references `message_blobs`, on delete **restrict**. Unique (`mailbox_id`, `uid`). Unique (`user_id`, `bunmail_inbound_id`) where the id is not null |
| `ingested_messages` | `user_id`, `bunmail_inbound_id`, `ingested_at` | Primary key (`user_id`, `bunmail_inbound_id`). `user_id` references `users`, on delete cascade. No link to `messages`, on purpose |
| `ingest_state` | `id` (boolean, always true), `started_at`, `last_received_at`, `updated_at` | Exactly one row: when the service was installed, and the catch-up high-water mark (last BunMail `received_at` processed) |
| `schema_migrations` | `version`, `name`, `applied_at` | Written by the migration runner only |

How the constraints carry the rules:

- **Everything hangs off `users.id`**, and every store query filters on it. `messages.user_id` repeats the mailbox owner so that filter needs no join, and the composite foreign key to `mailboxes (id, user_id)` makes PostgreSQL refuse a message row that names one user while it sits in another user's mailbox.
- **Deleting a user** removes their app passwords, mailboxes, message rows and ingest records (cascade). It never removes a blob.
- **A blob is never deleted while a message points to it** (restrict). Removing unreferenced blobs is the periodic sweep's job.
- **De-duplication:** `ingested_messages` remembers every BunMail message a user received, written in the same transaction as the `messages` row, so a retried webhook or the catch-up poll cannot store a message twice. Deleting a message leaves its record, so a deleted message never comes back. Records are kept until the user is deleted: they are small, and removing them by age could forget a message the catch-up still sees. The unique index on `messages` is a second guard. Several recipients of one message each get a row, all pointing at the same blob. A copy made inside the mailbox (COPY) must leave `bunmail_inbound_id` null on the new row.

The blob store is a directory on a volume (`BLOB_DIR`; S3 can be added behind the same interface), one file per message at `<first 2 hex digits>/<other 62>`, readable by the service user only. A blob is written first (temp file, fsync, rename), then its row; a periodic sweep that removes blobs no message points to is planned. Backups cover the database and the blob directory.

## Ports

| Port | Who listens | Purpose |
| --- | --- | --- |
| 993 | bunmail-mailbox | IMAP over implicit TLS, the only port it publishes |
| 8080 (internal) | bunmail-mailbox | `email.received` webhook, and the management API when it is on. No encryption, reachable from BunMail only, never published |
| 11333 (internal) | rspamd | spam check called by `ingest`, never published |
| 25 | BunMail | inbound mail from the internet; bunmail-mailbox never listens on 25 |
| 465 / 587 | BunMail | SMTP submission from mail apps |

## Deployment

- One static binary (`CGO_ENABLED=0`, `-trimpath`) in a distroless `static` image running as non-root (UID 65532), published to `ghcr.io/mohamedboukari/bunmail-mailbox` for linux/amd64 and linux/arm64 with build provenance attestations.
- [docker-compose.yml](docker-compose.yml) runs it next to BunMail with its own PostgreSQL, a volume for the blob store and BunMail's network; the steps are in [docs/self-hosting.md](docs/self-hosting.md). The blob store has to be writable by UID 65532, or the service refuses to start: the image has the directory with that owner, and a new Docker volume takes it over. Configuration comes from the environment only; see [.env.example](.env.example).
- TLS: bunmail-mailbox reads the certificate and key files itself (the reverse proxy only does HTTP) and reloads them on renewal.
- In BunMail: create an admin key for bunmail-mailbox and an `email.received` webhook pointing at its internal URL. BunMail refuses webhook URLs on private addresses by default, so list the mailbox app's host in BunMail's `WEBHOOK_TRUSTED_INTERNAL_HOSTS`; the port stays unpublished.
- **rspamd** runs from the same file, on a network with the service only, so it cannot reach a database. Its settings are inline `configs` there: one scan worker, no web interface, no learning (that needs Redis), and no reading of files that a request names. `depends_on` waits for its start and not for its health, because mail must arrive without it.
- **Its database is called `mailbox-db`, not `db`.** The service is on three networks, and `db` is BunMail's PostgreSQL on the other one.
- **A restore changes `uid_validity`** of every folder, because UIDs given out after the backup are given out again. Mail that arrived after the backup returns with the catch-up, whose position is in the database.
- The management API is optional: set `MANAGEMENT_API_SECRET` here and give the same value to the program that calls it, over a private network only.
- Releases are cut by tagging `vX.Y.Z` after the changie release PR; GoReleaser builds the archives and images (see `.claude/skills/release/SKILL.md`).
