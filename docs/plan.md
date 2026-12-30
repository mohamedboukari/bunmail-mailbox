# Mailbox (IMAP) plan

Personal mailboxes for every address on a domain, readable in any mail app (Apple Mail, Outlook, Thunderbird, the Gmail and Outlook phone apps), built as a **separate open-source project** that uses [BunMail](https://github.com/mohamedboukari/bunmail) to receive and send mail.

Status: the MVP works from end to end and can be [installed](self-hosting.md); the spam check, storage limits and client setup are next. This repository is `bunmail-mailbox`; the milestones below are tracked as GitHub issues.

## 1. Goal

- Each person on a domain gets their own private mailbox (`alice@example.com`, `support@example.com`, ...).
- They add it once in any mail app with standard settings, and read, send and organise mail as with any provider.
- Self-hosted alongside BunMail, with no per-seat cost.

### Not in scope (for now)

- Calendar and contacts (CalDAV, CardDAV).
- A webmail in the browser (BunMail's dashboard already covers shared inboxes; maybe later).
- Gmail **web** as a client: Gmail on the web can no longer add an outside account (its POP fetch was removed). The **Gmail phone app** can add an IMAP account.

## 2. What BunMail already provides

| Piece                                  | BunMail feature                                                                                                                |
| -------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------ |
| Receiving mail from the internet       | Inbound SMTP on port 25 (MX), with STARTTLS, DNSBL checks and per-IP rate limits                                               |
| Sending from a mail app                | SMTP submission on port 465 (implicit TLS) or 587 (STARTTLS), authenticated with an API key restricted to the sender's address |
| Reading received mail programmatically | `GET /api/v1/inbound`, `/:id`, `/:id/raw` (the original RFC 822 message), `/:id/attachments` (admin keys)              |
| Being told about new mail              | The `email.received` webhook, HMAC-signed with timestamp-bound replay protection (admin keys)                                |
| Domain authentication                  | DKIM signing per domain, SPF and DMARC checks                                                                                  |

## 3. Architecture

```
                         ┌──────────── reading (IMAP, port 993, TLS) ────────────┐
Apple Mail / Outlook /   │                                                       ▼
Thunderbird / phone  ────┤                                     ┌──────────────────────────────┐
mail apps                │                                     │  mailbox app (this project)  │
                         │                                     │  - users and passwords       │
                         │                                     │  - mailboxes and folders     │
                         │                                     │  - IMAP server               │
                         │                                     │  - message store             │
                         │                                     └──────────────┬───────────────┘
                         │                                        ▲           │ creates a per-user
                         │                 email.received webhook │           │ sending key (BunMail API)
                         │                 + GET /inbound/:id/raw │           ▼
                         │                                     ┌──────────────────────────────┐
internet ── MX (port 25) ─────────────────────────────────────►│  BunMail                     │
                                                               │  inbound + SMTP submission   │
                         └──── sending (SMTP, port 465, TLS) ─►│  (sends to the internet)     │
                                                               └──────────────────────────────┘
```

- **Receiving:** BunMail stays the only mail server facing the internet. For each received email, BunMail fires `email.received`; the mailbox app verifies the signature, fetches the raw message (`/raw`), and stores it in the `INBOX` of each **envelope recipient** (RCPT TO) that has a mailbox. Routing never uses the `To:` or `Cc:` headers: the sender writes them, and BCC, aliases and mailing lists only show up in the envelope.
- **Catch-up:** a webhook can be missed (BunMail retries it 5 times over about 81 minutes, then gives up). A periodic job lists BunMail's inbound mail and ingests anything not stored yet, through the same de-duplicated path. BunMail keeps inbound mail until someone deletes it, so a missed webhook never loses mail (its inbound list has a `since` filter and a cursor for this). It runs at startup and every 5 minutes, and begins with the mail that arrives after the installation: older mail in BunMail is not imported.
- **Unknown recipients:** BunMail accepts any address on a known domain, so when the mailbox app sees a message it can no longer reject it (a bounce at that point would be backscatter). Mail for an address without a mailbox is ignored and logged; BunMail still keeps it. An optional catch-all user can receive it instead (off by default). A disabled user is not unknown: their mail is stored, so nothing is missing when they are enabled again.
- **Sending:** mail apps send through BunMail's SMTP submission. The mailbox app creates one BunMail API key per device (restricted to the address of its user), so each device has its own sending credentials (see section 6).
- **Reading:** mail apps talk IMAP to the mailbox app on port 993.

Why not let the mailbox app receive mail directly from the internet? It would need its own spam defences, TLS on port 25 and DNS checks. BunMail already does all of that.

Domains that keep another provider for some addresses (split delivery) also work: the provider forwards unknown recipients to BunMail, and the mailbox app picks them up the same way.

## 4. Technology choice

| Option                                                                                     | Pros                                                                                                                         | Cons                                                                                                                          |
| ------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| **Go + [`emersion/go-imap`](https://github.com/emersion/go-imap) v2 (recommended)** | Maintained IMAP server library, same author as go-smtp and widely used; one binary in Docker; we write only storage and auth | A second language next to BunMail's Bun/TypeScript                                                                            |
| TypeScript / Bun                                                                           | Same stack as BunMail                                                                                                        | No maintained IMAP server library: we would write the protocol ourselves (IMAP4rev2 plus about 20 extensions). Months of work |

Recommendation: **Go + go-imap v2.**

go-imap v2 is still in beta (`v2.0.0-beta.10`). We pin the exact version, review every bump by hand, and the spike judges its server side specifically before we build on it.

## 5. Data model (Postgres)

| Table             | Holds                                                                                                                                                            |
| ----------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `users`         | email address, status, created_at (no main password: mail apps only use app passwords, see section 6)                                                            |
| `app_passwords` | per-device passwords (hashed with argon2id), name, label (first group, not secret, finds the row), last used (mail apps cannot do 2FA)                           |
| `sending_keys`  | the id of the BunMail key each device sends with, kept until the key is revoked                                                                                  |
| `mailboxes`     | per user: name (`INBOX`, `Sent`, `Drafts`, `Trash`, `Junk`, `Archive`, custom), SPECIAL-USE flag, UIDVALIDITY, next UID                              |
| `messages`      | per mailbox: UID, blob id, BunMail inbound id (nullable: mail APPENDed to Sent or Drafts has none; unique per user when set), size, internal date, flags (`\Seen`, `\Answered`, `\Flagged`, `\Deleted`, `\Draft`), MODSEQ |
| `message_blobs` | sha256 (the key), size, storage key; the bytes themselves live in the blob store                                                                               |
| `ingested_messages` | which BunMail messages each user already received (user, inbound id), kept after the message is deleted                                                     |
| `ingest_state`  | the catch-up job's high-water mark (last BunMail `received_at` processed)                                                                                       |

Notes:

- **Raw bytes must be stored exactly.** BunMail stores inbound mail as the exact bytes received, and `/raw` returns the original message. Requires BunMail 0.15.0 or later, which also exposes the envelope recipients.
- **Blobs live outside Postgres:** files on disk named by their sha256, behind a small interface so S3 can be added later. Every copy of a message (COPY, MOVE, several recipients) points to the same blob, so bytes are never duplicated. The blob is written first (temp file, fsync, rename), then the row; a periodic sweep removes blobs no message points to. Backups cover the database and the blob directory.
- De-duplicate on (user, BunMail inbound id) so a retried webhook or the catch-up never creates two copies, and a message the user deleted never comes back. The record of what was ingested is its own table, kept until the user is deleted. To make that a database constraint, `messages` also carries the owning `user_id` (kept equal to the mailbox owner by a foreign key). The exact columns and constraints are in [ARCHITECTURE.md](../ARCHITECTURE.md), "Data model".
- **Driver and migrations:** `jackc/pgx` v5 with its own pool, and a small migration runner in the service itself (SQL files embedded in the binary, applied at startup behind an advisory lock, forward only). The reasons and the rejected options are in [decisions/0001-postgres-driver-and-migrations.md](decisions/0001-postgres-driver-and-migrations.md).

## 6. Accounts, logins and sending credentials

- An admin creates users with the `mailboxd user`, `mailboxd app-password` and `mailboxd sending-key` commands, or from another program through the management API ([docs/api.md](api.md)), which BunMail's dashboard is going to use; no open signup.
- Each user logs in to IMAP with their address and an **app password** (generated per device, revocable). There is no main account password until a web page needs one.
- Sending, two options:
  1. **Simple (MVP):** together with each app password, the mailbox app calls BunMail's API to create a key restricted to the user's address, and shows it once as the SMTP password. Two credentials per device (IMAP password, SMTP key). One key per device and not per user, because a key cannot be shown again for a second device.
  2. **Better (phase 2):** the mailbox app runs its own SMTP submission port, checks the user's password, and relays to BunMail with a service key. One password for everything, and the app can store a copy in `Sent` itself.

Two credentials per device and manual server settings are fine for a pilot, but too much for a wider rollout: option 2 and client autoconfig (section 9) land before the mailbox goes beyond the pilot users.

## 7. IMAP features, by phase

| Phase | Features                                                                                                                                        | Why                                                                       |
| ----- | ----------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------- |
| MVP   | LOGIN over TLS (993), LIST, SELECT/EXAMINE, FETCH, UID commands, STORE flags, EXPUNGE, APPEND (Sent copies), **COPY, MOVE, UIDPLUS**, **IDLE** (push), SPECIAL-USE | Enough for Apple Mail, Outlook and phone apps to read, send, keep Sent, archive and delete (clients archive and delete with COPY or MOVE) |
| 2     | SEARCH, CREATE/RENAME/DELETE folders, QUOTA                                                                                                     | Folders, finding mail                                                     |
| 3     | CONDSTORE/QRESYNC (fast sync), COMPRESS, NAMESPACE, ID                                                                                          | Faster sync on phones, fewer client quirks                                |

Every phase is tested against Apple Mail (macOS, iOS), Outlook (Windows, macOS, mobile), Thunderbird and the Gmail phone app.

## 8. Security

- TLS only: IMAP on **993** (implicit TLS), with the same certificate as the mail host. The reverse proxy in front of BunMail only does HTTP, so it cannot terminate IMAP: the mailbox app reads the certificate and key files itself and reloads them when they are renewed, without a restart.
- Passwords hashed with argon2id; app passwords per device; a client (IP address) is locked for 15 minutes after 10 different wrong logins. Accounts are never locked, because anybody could then lock their owner out.
- The webhook endpoint verifies BunMail's HMAC signature and timestamp, and only accepts calls from BunMail.
- The BunMail admin key used by the mailbox app is stored as a secret, never in code or logs. It can read all inbound mail and create keys, which is more than the app needs; that is accepted for now and recorded as a residual risk in [THREAT_MODEL.md](../THREAT_MODEL.md). A narrower key type can come later in BunMail.
- No logging of message content, subjects or passwords; addresses redacted.
- Backups: encrypted daily database and blob backups.
- Spam: BunMail does not filter inbound content today, and pilot users are on real addresses, so the spam check comes **before the pilot**: the mailbox app sends each new message to an rspamd container and files likely spam into `Junk`. If rspamd is down, mail goes to `INBOX` and a warning is logged; the filter never loses mail.

## 9. Deployment

The steps are in [self-hosting.md](self-hosting.md). The decisions behind them:

- Runs as a Docker container next to BunMail, with its own Postgres database (or a separate schema), a volume for the blob store, and an rspamd container for the spam check.
- Publish and open port **993**, on IPv4 only unless the Docker network has IPv6: Docker otherwise hides the addresses of IPv6 clients, and the lockout needs them.
- In BunMail: create an admin key for the mailbox app, and a webhook on `email.received` pointing to the mailbox app's internal URL. BunMail refuses webhook URLs on private addresses by default, so the mailbox app's host has to be listed in its `WEBHOOK_TRUSTED_INTERNAL_HOSTS`; the port stays unpublished.
- Users add the account in their mail app:

| Setting         | Value                                                                                            |
| --------------- | ------------------------------------------------------------------------------------------------ |
| Incoming (IMAP) | `mail.example.com`, port 993, SSL/TLS, email address + app password                            |
| Outgoing (SMTP) | `mail.example.com`, port 465, SSL/TLS, username `apikey`, password = its sending key (MVP) |

Before a wider rollout, client autoconfig (Thunderbird autoconfig, an Apple configuration profile, SRV records, and whatever current Outlook still reads) replaces this table for most users.

## 10. Milestones

| # | Milestone         | Content                                                                                                   | Estimate     |
| - | ----------------- | --------------------------------------------------------------------------------------------------------- | ------------ |
| 0 | Decisions + spike | Confirm Go + go-imap v2 and the data model; a spike that serves one mailbox to Apple Mail | 1 week       |
| 1 | Ingest            | Webhook receiver, raw fetch, routing by envelope recipient, store per user, de-duplication, catch-up poll | 1 to 2 weeks |
| 2 | IMAP MVP          | Section 7 MVP list, users and app passwords, a sending key per device, spam check (rspamd)                | 3 weeks      |
| 3 | Pilot             | A few real users on real mail apps; fix client quirks (Outlook alone can take a week)                    | 2 weeks      |
| 4 | Hardening         | Own SMTP submission port and client autoconfig (before a wider rollout), folders, search, quotas, backups, monitoring | 2+ weeks     |

Rough total to a usable pilot: **6 to 8 weeks** with one person part time; less with two.
