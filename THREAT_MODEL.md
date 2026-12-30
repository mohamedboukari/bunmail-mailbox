# Threat model

What bunmail-mailbox protects, from whom, and how. Update this file in the same PR as any change to authentication, ingest, storage or the network surface. Report vulnerabilities as described in [SECURITY.md](SECURITY.md).

> **Status:** written ahead of the code. "Planned" mitigations are design requirements for the milestones in [docs/plan.md](docs/plan.md); flip them to "in place" as they ship.

## Assets

| Asset | Why it matters |
| --- | --- |
| Stored mail (raw messages and metadata) | Private correspondence of every user; the main target |
| User passwords and app passwords | Give full read access to a mailbox and are often reused elsewhere |
| BunMail admin API key | Reads every inbound message in BunMail and creates sending keys: compromise reaches beyond this service |
| BunMail sending keys, one per device | Let a holder send mail as that user |
| Webhook signing secret | Lets a holder inject mail into any mailbox |
| Management API secret | Lets a holder create a device for any user, and so read all mail, or delete users |
| TLS private key | Lets a holder impersonate the IMAP server |
| Database credentials | Direct access to every asset above |

## Actors

| Actor | Access |
| --- | --- |
| Internet attacker | Can reach port 993; can send mail to the domain through BunMail |
| Authenticated user | Valid credentials for their own mailbox only |
| Network neighbour | Shares the Docker network or host network with the service |
| Compromised or malicious mail app | Holds an app password, may misbehave at the protocol level |
| Operator | Controls the host, environment and database (trusted) |

## Threats and mitigations

| # | Threat | Mitigation | State |
| --- | --- | --- | --- |
| T1 | **Credential stuffing / brute force** on IMAP LOGIN | argon2id hashes, constant-time compare, app passwords per device (80 random bits, revocable), uniform error and equal work for unknown user and bad password, at most 4 hashes at once. 10 different wrong logins in 15 minutes lock an IPv4 address or an IPv6 /64 network for 15 minutes, before any query or hash; a connection ends after 3 wrong logins | In place |
| T2 | **Plaintext credential capture** | IMAP on 993 with implicit TLS only; no port 143, no STARTTLS downgrade, no plaintext LOGIN. The service refuses to start without a usable certificate; TLS 1.2 or later | In place |
| T3 | **Cross-user access** (a session reads, flags or appends to another user's mailbox) | Every store query filters on the authenticated user id; mailbox and message ids are never trusted from the client without that filter; tests try cross-user access and must fail | In place |
| T4 | **Webhook forgery or replay** (injecting mail into a mailbox) | Verify BunMail's HMAC signature (constant-time) and timestamp window first, before parsing; body capped at 64 KiB; an accepted signature is refused a second time within the window; the response never says why a request was refused; webhook port never published; de-duplication on the BunMail inbound id | In place |
| T5 | **Raw message tampering** (altered bytes break DKIM, S/MIME, PGP or hide content) | Raw bytes fetched from BunMail's `/raw` and stored byte for byte, never decoded or normalised; sha256 kept with each blob; an answer of another type, over the limit or cut short is refused; requires BunMail 0.15.0+ | In place |
| T6 | **DoS through huge messages** | Size cap on the raw fetch and on APPEND literals, streaming reads with a hard limit, per-user quota (phase 2) | Raw fetch cap in place, at most two messages in memory (webhook and catch-up); parsed bodies in BunMail's answers are dropped as they arrive; messages are sent from disk in small pieces; the parser reads a message once in pieces of 64 KiB, with limits on levels, parts and headers, and is fuzzed; `APPEND` takes at most 36 MiB and writes it to disk as it arrives. There is no quota yet (#18), so a user can fill the disk with uploads, or the database with copies |
| T7 | **DoS through IMAP commands** (many connections, huge literals, slow clients, expensive SEARCH) | Connection limits in total and per IP, time limits for the encryption, the login and each command, read and idle timeouts (IDLE re-armed under 30 min), literal size limits, bounded patterns in LIST, bounded result sets | Limits in total (1,000) and per IPv4 address or IPv6 /64 network (50), time limits, bounded patterns, commands of at most 50 KiB with their literals, only login commands before the login, at most 100 inner conditions in a search, at most 1 MiB of header fields for a message, `IDLE` for at most 30 minutes with one look for changes a second, 1 minute for each piece of a download or an upload, lookups and changes of 1,000 messages at a time, and limits on keywords in place; the rest planned (M2) |
| T8 | **Log leaks** (passwords, keys, subjects, bodies or full addresses in logs) | `log/slog` JSON only; never log secrets or content; addresses through `logx.RedactEmail`; config errors name the variable, never the value | Redaction and config rule in place |
| T9 | **Secret exposure from code or images** | Secrets only from the environment; `.env` and keys gitignored; gitleaks in pre-commit and CI; distroless non-root image with no shell | In place |
| T10 | **Supply chain** (malicious dependency, action or base image) | No new dependency without approval; govulncheck in CI and pre-push; actions pinned by SHA; Dependabot with a 7 day cooldown; zizmor and CodeQL in CI; base image pinned by digest; signed build provenance on every release | In place |
| T11 | **Abuse of the BunMail admin key** if the service is compromised | Key held only in the environment, never logged, never sent after a redirect; sending keys restricted to one address, checked on the key BunMail returns; the service never listens on port 25. The key's breadth itself is a residual risk (below) | In place |
| T12 | **Misrouting through forged headers** (a sender writes another user's address in `To:` or `Cc:` to land in their mailbox, or a BCC recipient never gets the mail) | Route only by the envelope recipients BunMail accepted (RCPT TO), never by headers; tests with a forged `To:` and a BCC recipient | In place |
| T13 | **Lost mail when the webhook is missed** (service down longer than BunMail's retries) | Periodic catch-up against BunMail's inbound list through the same de-duplicated ingest path; it never moves past a message that could still be stored; BunMail keeps inbound mail until deleted | In place |
| T14 | **Spam and phishing reaching pilot users** | rspamd scores every new message and likely spam goes to `Junk`; a failed check delivers to `INBOX` and logs a warning. The sending server comes from BunMail's connection and never from the headers; values of the sender that cannot be sent to rspamd are left out, so they cannot make the check fail | In place, on by default in the compose file |
| T15 | **A lost device or a removed user keeps sending** as the domain | One sending key per device, shown once and stored nowhere; revoking the device, or disabling or deleting its user, revokes the key in BunMail. While BunMail cannot be reached the command reports it and the service tries again every minute until BunMail confirms | In place |
| T16 | **Abuse of the management API** (guessing or stealing its secret, or reaching it from elsewhere) | Off by default; own secret of at least 32 characters that must differ from the others, compared in constant time before the body or the path is looked at; 10 wrong ones in a minute refuse that address for a minute; same unpublished port as the webhook; deleting a user needs their address repeated; passwords only in the answer that creates them, never cached or logged; every change is logged | In place |

## Residual risks

- **A withdrawn login works for up to a minute more** in a session that is already open: revoking an app password or disabling a user is noticed by a check once a minute, and only while the database answers.
- **The BunMail admin key is broader than the service needs.** It can read every inbound message in BunMail and create keys, while the service only needs to read mail for its own users and create restricted sending keys. Accepted for now; a narrower key type would have to come from BunMail.
- **Spam filtering is only as good as rspamd's default rules** until learning from users' `Junk` moves is added, and there is none without `RSPAMD_URL`. Whoever can keep rspamd from answering gets spam into the inbox, with a warning in the log for each message.
- **Mail is stored unencrypted at rest** in PostgreSQL and the blob directory. Disk or backup theft exposes it; operators should encrypt volumes and backups.
- **Two credentials per device in the MVP** (app password for IMAP, BunMail key for SMTP). A leaked sending key is limited to the user's own address, and is revoked together with the app password.
- **A revoked device can send for as long as BunMail cannot be reached** by this service, if the device itself still reaches it. An operator who cannot wait revokes the key `Mailbox: <device>` in BunMail's dashboard.
- **The operator is trusted.** Anyone with host or database access reads all mail; there is no end-to-end encryption.
- **The management API secret opens every mailbox.** Whoever has it can create a device for any user and read their mail. The port has no encryption, so on a network that others share they could read the secret and new passwords on the way. Keep the API off when nothing uses it, and only share its network with programs you trust. Every device it creates is in the list of the user and in the log.
- **Webhook replay memory is per process.** Accepted signatures are remembered in memory, so a captured delivery could be replayed once after a restart or against a second instance, within the tolerance window (5 minutes by default). The effect is limited to fetching a message BunMail really holds a second time, and the de-duplication on the inbound id then stores nothing new.
- **The spam check tells outsiders something about the mail.** rspamd asks public lists about the sending server, the domains of links and hashes of addresses, and sends a fingerprint of the text to rspamd.com, never the text. The guide says so and shows how to turn it off.
- **rspamd reads hostile input.** It runs without privileges, with a memory limit and away from the databases, and its image is pinned by digest. It has access to the internet, so a taken-over rspamd could leak new messages.
- **The webhook check depends on the clock.** A host whose clock is off by more than the tolerance refuses every delivery; mail is then picked up by the catch-up poll, later than usual.
- **An attack from thousands of addresses can still slow down logins.** The lockout counts for each address, and accounts are never locked, because anybody could then lock out a known user. Each new address may cause 10 checks, and 4 run at once, so enough addresses keep them busy and right logins wait or are told to try again later. Sessions that are open go on. Guessing itself is hopeless: an app password has 80 random bits.
- **People behind one address share its lockout.** Somebody in the same office or on the same mobile network can lock the others out of new logins for 15 minutes. The same goes for a proxy that hides the addresses of the clients, see ARCHITECTURE.md.
- **The lockout is per process.** A restart clears it, and a second instance would count on its own.
