# Threat model

What bunmail-mailbox protects, from whom, and how. Update this file in the same PR as any change to authentication, ingest, storage or the network surface. Report vulnerabilities as described in [SECURITY.md](SECURITY.md).

> **Status:** written ahead of the code. "Planned" mitigations are design requirements for the milestones in [docs/plan.md](docs/plan.md); flip them to "in place" as they ship.

## Assets

| Asset | Why it matters |
| --- | --- |
| Stored mail (raw messages and metadata) | Private correspondence of every user; the main target |
| User passwords and app passwords | Give full read access to a mailbox and are often reused elsewhere |
| BunMail admin API key | Reads every inbound message in BunMail and creates sending keys: compromise reaches beyond this service |
| Per-user BunMail sending keys | Let a holder send mail as that user |
| Webhook signing secret | Lets a holder inject mail into any mailbox |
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
| T1 | **Credential stuffing / brute force** on IMAP LOGIN | argon2id hashes, constant-time compare, lockout per IP and per account, app passwords per device (revocable), uniform error for unknown user and bad password | Planned (M2) |
| T2 | **Plaintext credential capture** | IMAP on 993 with implicit TLS only; no port 143, no STARTTLS downgrade, no plaintext LOGIN. Config refuses to boot without a certificate and key | Config guard in place; listener planned (M2) |
| T3 | **Cross-user access** (a session reads, flags or appends to another user's mailbox) | Every store query filters on the authenticated user id; mailbox and message ids are never trusted from the client without that filter; tests try cross-user access and must fail | Planned (M1, M2) |
| T4 | **Webhook forgery or replay** (injecting mail into a mailbox) | Verify BunMail's HMAC signature and timestamp window first, before parsing or any I/O; webhook port never published; de-duplication on the BunMail inbound id | Planned (M1) |
| T5 | **Raw message tampering** (altered bytes break DKIM, S/MIME, PGP or hide content) | Raw bytes fetched from BunMail's `/raw` and stored byte for byte, never decoded or normalised; sha256 kept with each blob; requires BunMail 0.14.0+ for exact storage | Planned (M1) |
| T6 | **DoS through huge messages** | Size cap on the raw fetch and on APPEND literals, streaming reads with a hard limit, per-user quota (phase 2) | Planned (M1, M2) |
| T7 | **DoS through IMAP commands** (many connections, huge literals, slow clients, expensive SEARCH) | Connection limits per IP, read and idle timeouts (IDLE re-armed under 30 min), literal size limits, bounded result sets | Planned (M2) |
| T8 | **Log leaks** (passwords, keys, subjects, bodies or full addresses in logs) | `log/slog` JSON only; never log secrets or content; addresses through `logx.RedactEmail`; config errors name the variable, never the value | Redaction and config rule in place |
| T9 | **Secret exposure from code or images** | Secrets only from the environment; `.env` and keys gitignored; gitleaks in pre-commit and CI; distroless non-root image with no shell | In place |
| T10 | **Supply chain** (malicious dependency, action or base image) | No new dependency without approval; govulncheck in CI and pre-push; actions pinned by SHA; Dependabot with a 7 day cooldown; zizmor and CodeQL in CI; base image pinned by digest; signed build provenance on every release | In place |
| T11 | **Abuse of the BunMail admin key** if the service is compromised | Key held only in the environment, never logged; per-user sending keys restricted to one address; the service never listens on port 25 | Partly planned |

## Residual risks

- **No content spam filtering.** BunMail does not filter inbound content today; mail is only as filtered as its DNSBL and rate limits make it. A spam check (for example rspamd) is planned for phase 3.
- **Mail is stored unencrypted at rest** in PostgreSQL. Disk or database backup theft exposes it; operators should encrypt volumes and backups.
- **Two credentials per user in the MVP** (app password for IMAP, BunMail key for SMTP). A leaked sending key is limited to the user's own address but must be revoked in BunMail separately.
- **The operator is trusted.** Anyone with host or database access reads all mail; there is no end-to-end encryption.
- **Lockout can be used to annoy a known user** (account lockout as a denial of service). Lockout is time-bound and app passwords are per device to limit the impact.
