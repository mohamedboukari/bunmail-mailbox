# bunmail-mailbox

Personal, self-hosted mailboxes for every address on your domain, readable in any mail app (Apple Mail, Outlook, Thunderbird, the Gmail and Outlook phone apps), built on top of [BunMail](https://github.com/mohamedboukari/bunmail).

> **Status: in development, not usable yet.** The service receives and stores mail, and a mail app can log in, see its folders, read, mark, move and delete messages, and keep sent mail and drafts. It is not tested with real mail apps yet. Keep port 993 closed to the internet until the lockout after failed logins ([#13](https://github.com/mohamedboukari/bunmail-mailbox/issues/13)) is there. The design is in [docs/plan.md](docs/plan.md) and the work is tracked in the [issues](https://github.com/mohamedboukari/bunmail-mailbox/issues).

## How it fits with BunMail

```
mail apps ── IMAP (993) ──► bunmail-mailbox ◄── new mail (webhook + raw message) ── BunMail ◄── internet
mail apps ── SMTP (465) ─────────────────────────────────────────────────────────► BunMail ──► internet
```

- **BunMail** stays the only mail server facing the internet: it receives (port 25), authenticates and sends.
- **bunmail-mailbox** keeps a private mailbox per person and serves it over IMAP, so any mail app can read, organise and sync it.

## Managing accounts

There is no signup: whoever runs the service creates the accounts. The commands need `DATABASE_URL` and a service that has started once, so the easiest place to run them is its container:

```bash
docker exec <container> mailboxd user add alice@example.com
docker exec <container> mailboxd app-password add alice@example.com phone
```

The second command prints a password for that device, once. Create one per device, so a lost phone can be cut off without touching the others. `mailboxd -h` lists every command.

## Planned features

- A private mailbox per address, with Inbox, Sent, Drafts, Trash, Junk and custom folders
- IMAP over TLS with push (IDLE), working in Apple Mail, Outlook, Thunderbird and phone apps
- App passwords per device, revocable
- Sending through BunMail's SMTP submission, with per-user credentials
- Self-hosted next to BunMail with Docker, no per-seat cost

## Requirements (once built)

- [BunMail](https://github.com/mohamedboukari/bunmail) 0.15.0 or later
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
