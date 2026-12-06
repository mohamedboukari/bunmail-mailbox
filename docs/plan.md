# Mailbox (IMAP) plan

Personal mailboxes for every address on a domain, readable in any mail app (Apple Mail, Outlook, Thunderbird, the Gmail and Outlook phone apps), built as a **separate open-source project** that uses [BunMail](https://github.com/mohamedboukari/bunmail) to receive and send mail.

Status: planning. This repository is `bunmail-mailbox`; the milestones below are tracked as GitHub issues.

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

- **Receiving:** BunMail stays the only mail server facing the internet. For each received email, BunMail fires `email.received`; the mailbox app verifies the signature, fetches the raw message (`/raw`), finds the owner by recipient address, and stores it in that person's `INBOX`.
- **Sending:** mail apps send through BunMail's SMTP submission. The mailbox app creates one BunMail API key per user (restricted to their address), so each person has their own sending credentials (see section 6).
- **Reading:** mail apps talk IMAP to the mailbox app on port 993.

Why not let the mailbox app receive mail directly from the internet? It would need its own spam defences, TLS on port 25 and DNS checks. BunMail already does all of that.

Domains that keep another provider for some addresses (split delivery) also work: the provider forwards unknown recipients to BunMail, and the mailbox app picks them up the same way.

## 4. Technology choice

| Option                                                                                     | Pros                                                                                                                         | Cons                                                                                                                          |
| ------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| **Go + [`emersion/go-imap`](https://github.com/emersion/go-imap) v2 (recommended)** | Maintained IMAP server library, same author as go-smtp and widely used; one binary in Docker; we write only storage and auth | A second language next to BunMail's Bun/TypeScript                                                                            |
| TypeScript / Bun                                                                           | Same stack as BunMail                                                                                                        | No maintained IMAP server library: we would write the protocol ourselves (IMAP4rev2 plus about 20 extensions). Months of work |

Recommendation: **Go + go-imap v2.**

## 5. Data model (Postgres)

| Table             | Holds                                                                                                                                                            |
| ----------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `users`         | email address, password hash (argon2id), status, created_at                                                                                                      |
| `app_passwords` | per-device passwords (hashed), name, last used (mail apps cannot do 2FA)                                                                                         |
| `mailboxes`     | per user: name (`INBOX`, `Sent`, `Drafts`, `Trash`, `Junk`, `Archive`, custom), SPECIAL-USE flag, UIDVALIDITY, next UID                              |
| `messages`      | per mailbox: UID, BunMail inbound id (for de-duplication), size, internal date, flags (`\Seen`, `\Answered`, `\Flagged`, `\Deleted`, `\Draft`), MODSEQ |
| `message_blobs` | the raw RFC 822 bytes (or a path in object storage), stored once                                                                                                 |

Notes:

- **Raw bytes must be stored exactly.** BunMail stores inbound mail as the exact bytes received since v0.14.0 ([BunMail #493](https://github.com/mohamedboukari/bunmail/issues/493)), so `/raw` returns the original message. Requires BunMail 0.14.0 or later.
- De-duplicate on the BunMail inbound id so a retried webhook never creates two copies.

## 6. Accounts, logins and sending credentials

- An admin creates users (an admin page or a CLI); no open signup.
- Each user logs in to IMAP with their address and an **app password** (generated per device, revocable).
- Sending, two options:
  1. **Simple (MVP):** at user creation, the mailbox app calls BunMail's API to create a key restricted to the user's address, and shows it once as the SMTP password. Two credentials per person (IMAP password, SMTP key).
  2. **Better (phase 2):** the mailbox app runs its own SMTP submission port, checks the user's password, and relays to BunMail with a service key. One password for everything, and the app can store a copy in `Sent` itself.

## 7. IMAP features, by phase

| Phase | Features                                                                                                                                        | Why                                                                       |
| ----- | ----------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------- |
| MVP   | LOGIN over TLS (993), LIST, SELECT/EXAMINE, FETCH, UID commands, STORE flags, EXPUNGE, APPEND (Sent copies), **IDLE** (push), SPECIAL-USE | Enough for Apple Mail, Outlook and phone apps to read, send and keep Sent |
| 2     | MOVE, UIDPLUS, SEARCH, CREATE/RENAME/DELETE folders, QUOTA                                                                                      | Folders, moving mail, finding mail                                        |
| 3     | CONDSTORE/QRESYNC (fast sync), COMPRESS, NAMESPACE, ID                                                                                          | Faster sync on phones, fewer client quirks                                |

Every phase is tested against Apple Mail (macOS, iOS), Outlook (Windows, macOS, mobile), Thunderbird and the Gmail phone app.

## 8. Security

- TLS only: IMAP on **993** (implicit TLS), with the same certificate as the mail host (for example Let's Encrypt through the reverse proxy in front of BunMail).
- Passwords hashed with argon2id; app passwords per device; lockout after repeated failed logins per IP and per account.
- The webhook endpoint verifies BunMail's HMAC signature and timestamp, and only accepts calls from BunMail.
- The BunMail admin key used by the mailbox app is stored as a secret, never in code or logs.
- No logging of message content, subjects or passwords; addresses redacted.
- Backups: encrypted daily database and blob backups.
- Spam: BunMail does not filter inbound content today. A spam check (for example rspamd) is planned for phase 3; until then, inbound mail is only as filtered as BunMail's DNSBL and rate limits make it.

## 9. Deployment

- Runs as a Docker container next to BunMail, with its own Postgres database (or a separate schema).
- Publish and open port **993**.
- In BunMail: create an admin key for the mailbox app, and a webhook on `email.received` pointing to the mailbox app's internal URL.
- Users add the account in their mail app:

| Setting         | Value                                                                                            |
| --------------- | ------------------------------------------------------------------------------------------------ |
| Incoming (IMAP) | `mail.example.com`, port 993, SSL/TLS, email address + app password                            |
| Outgoing (SMTP) | `mail.example.com`, port 465, SSL/TLS, username `apikey`, password = their sending key (MVP) |

## 10. Milestones

| # | Milestone         | Content                                                                                                   | Estimate     |
| - | ----------------- | --------------------------------------------------------------------------------------------------------- | ------------ |
| 0 | Decisions + spike | Confirm Go + go-imap v2 and the data model; a spike that serves one mailbox to Apple Mail | 1 week       |
| 1 | Ingest            | Webhook receiver, raw fetch, store per user, de-duplication                                               | 1 week       |
| 2 | IMAP MVP          | Section 7 MVP list, users and app passwords, per-user sending keys                                        | 2 weeks      |
| 3 | Pilot             | A few real users on real mail apps; fix client quirks                                                     | 1 to 2 weeks |
| 4 | Hardening         | Folders, search, quotas, backups, monitoring, phase 2 SMTP relay, spam check                              | 2+ weeks     |

Rough total to a usable pilot: **4 to 6 weeks** with one person part time; less with two.
