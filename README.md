# bunmail-mailbox

Personal, self-hosted mailboxes for every address on your domain, readable in any mail app (Apple Mail, Outlook, Thunderbird, the Gmail and Outlook phone apps), built on top of [BunMail](https://github.com/mohamedboukari/bunmail).

> **Status: early version.** It works from end to end: people receive, read, organise and send mail in their own mail app, with a password per device. Apple Mail and the Gmail app on Android work with it; a list of tested apps is still to come. The design is in [docs/plan.md](docs/plan.md) and the work is tracked in the [issues](https://github.com/mohamedboukari/bunmail-mailbox/issues).

## How it fits with BunMail

```
mail apps ── IMAP (993) ──► bunmail-mailbox ◄── new mail (webhook + raw message) ── BunMail ◄── internet
mail apps ── SMTP (465) ─────────────────────────────────────────────────────────► BunMail ──► internet
```

- **BunMail** stays the only mail server facing the internet: it receives (port 25), authenticates and sends.
- **bunmail-mailbox** keeps a private mailbox per person and serves it over IMAP, so any mail app can read, organise and sync it.

## Install

[docs/self-hosting.md](docs/self-hosting.md) installs it next to BunMail with Docker Compose, step by step: the certificate, the connection to BunMail, the first person, backups and updates.

You need:

- [BunMail](https://github.com/mohamedboukari/bunmail) 0.16.0 or later, that already receives and sends mail for your domain
- Docker, and about 500 MB of free memory, or 200 MB without the spam check. PostgreSQL is part of the Compose file
- A TLS certificate for the mail host, for example the one BunMail's proxy already has

## Managing accounts

There is no signup: whoever runs the service creates the accounts. The commands need the settings of the service (`DATABASE_URL`, and `BUNMAIL_URL` and `BUNMAIL_API_KEY` for those that change what a device may send) and a service that has started once, so the easiest place to run them is its container:

```bash
docker compose exec mailbox mailboxd user add alice@example.com
docker compose exec mailbox mailboxd app-password add alice@example.com phone
```

The second command prints two passwords for that device, once: one to receive and one to send. Run it for each device, so a lost phone can be cut off without touching the others:

```bash
docker compose exec mailbox mailboxd app-password revoke alice@example.com phone
```

`mailboxd sending-key renew <address> <device>` gives a device a new password for sending. A device needs that after its user was disabled and enabled again. `mailboxd -h` lists every command.

Another program can do the same over HTTP: the [management API](docs/api.md) is off until you set `MANAGEMENT_API_SECRET`.

### Settings for the mail app

| | Server | Port | Security | User name | Password |
| --- | --- | --- | --- | --- | --- |
| Incoming (IMAP) | your mail host | 993 | SSL/TLS | the email address | the one for receiving |
| Outgoing (SMTP) | your BunMail mail host | 465 | SSL/TLS | `apikey` | the one for sending (`bm_live_...`) |

The two passwords are different. Many mail apps fill in the first one for both, so enter the second one yourself.

## Features

- A private mailbox per address, with Inbox, Sent, Drafts, Trash, Junk and Archive
- IMAP over TLS with push (IDLE)
- App passwords per device, revocable
- Spam check with [rspamd](https://rspamd.com): likely spam goes to Junk
- Sending through BunMail's SMTP submission, with credentials per device
- Self-hosted next to BunMail with Docker, no per-seat cost

Planned next: storage limits per user, own folders, and search in the text of messages. See the [issues](https://github.com/mohamedboukari/bunmail-mailbox/issues).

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
