# bunmail-mailbox

Personal, self-hosted mailboxes for every address on your domain, readable in any mail app (Apple Mail, Outlook, Thunderbird, the Gmail and Outlook phone apps), built on top of [BunMail](https://github.com/mohamedboukari/bunmail).

> **Status: planning.** Nothing is runnable yet. The design is in [docs/plan.md](docs/plan.md) and the work is tracked in the [issues](https://github.com/mohamedboukari/bunmail-mailbox/issues).

## How it fits with BunMail

```
mail apps ── IMAP (993) ──► bunmail-mailbox ◄── new mail (webhook + raw message) ── BunMail ◄── internet
mail apps ── SMTP (465) ─────────────────────────────────────────────────────────► BunMail ──► internet
```

- **BunMail** stays the only mail server facing the internet: it receives (port 25), authenticates and sends.
- **bunmail-mailbox** keeps a private mailbox per person and serves it over IMAP, so any mail app can read, organise and sync it.

## Planned features

- A private mailbox per address, with Inbox, Sent, Drafts, Trash, Junk and custom folders
- IMAP over TLS with push (IDLE), working in Apple Mail, Outlook, Thunderbird and phone apps
- App passwords per device, revocable
- Sending through BunMail's SMTP submission, with per-user credentials
- Self-hosted next to BunMail with Docker, no per-seat cost

## Requirements (once built)

- [BunMail](https://github.com/mohamedboukari/bunmail) 0.14.0 or later (exact raw message storage), and the release that exposes envelope recipients ([BunMail #506](https://github.com/mohamedboukari/bunmail/issues/506))
- PostgreSQL, and a disk volume for message files
- rspamd (spam check, runs as a container next to the service)
- A TLS certificate for the mail host

## Contributing

Issues and pull requests are welcome. Start with [docs/plan.md](docs/plan.md), [ARCHITECTURE.md](ARCHITECTURE.md) and the open issues; every change starts from an issue.

```bash
make tools    # pinned golangci-lint; the other dev tools are pinned in tools.mod
make hooks    # git hooks (format, lint, tests, commit message, vulnerability scan)
make check    # every CI gate, run before pushing
```

Each pull request adds a changelog fragment with `make changelog-new` ([changie](https://changie.dev)) instead of editing `CHANGELOG.md`.

## Security

Please report vulnerabilities privately, as described in [SECURITY.md](SECURITY.md). The threats we design against are in [THREAT_MODEL.md](THREAT_MODEL.md).

## License

[MIT](LICENSE)
