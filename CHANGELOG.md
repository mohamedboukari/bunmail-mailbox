# Changelog

All notable changes to this project are documented here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]

Changes waiting for the next release are kept as fragments in [`.changes/unreleased/`](.changes/unreleased/) and collected here by [changie](https://changie.dev) when a version is cut.

## [0.2.0] - 2026-12-30

The spam check, and limits on what one connection can use. **Updating is recommended for every server.**

**To update from 0.1.0:**

1. Make a [backup](https://github.com/mohamedboukari/bunmail-mailbox/blob/v0.2.0/docs/self-hosting.md#backup).
2. Update BunMail to 0.16.0 for the full spam check. With 0.15.0 only the content of a message is checked.
3. Download `docker-compose.yml` again, because it now starts rspamd. Changes of your own belong in `docker-compose.override.yml`.

   ```bash
   cd /opt/bunmail-mailbox
   curl -fsSLO "https://raw.githubusercontent.com/mohamedboukari/bunmail-mailbox/v0.2.0/docker-compose.yml"
   ```

4. Set `MAILBOX_VERSION=0.2.0` in `.env`, and run `docker compose pull && docker compose up -d`. The database is updated at the start.

The spam check needs up to 320 MB more memory and 350 MB of disk. On a small server you can [turn it off](https://github.com/mohamedboukari/bunmail-mailbox/blob/v0.2.0/docs/self-hosting.md#spam-check).

**This is still an early version. Know these limits before you use it:**

- There are no storage limits per user ([#18](https://github.com/mohamedboukari/bunmail-mailbox/issues/18)).
- Mail apps cannot create their own folders, and the server cannot search in the text of messages ([#17](https://github.com/mohamedboukari/bunmail-mailbox/issues/17)).
- The spam check does not learn yet from mail that people move to Junk or out of it ([#64](https://github.com/mohamedboukari/bunmail-mailbox/issues/64)).
- It works with Apple Mail and the Gmail app on Android. Other apps are not on a tested list yet ([#16](https://github.com/mohamedboukari/bunmail-mailbox/issues/16)).

### Added

- Spam check with [rspamd](https://rspamd.com): set `RSPAMD_URL` and every new message is scored, with likely spam in Junk. The log has the score and the names of the rules. If rspamd does not answer, mail goes to the inbox and a warning is logged. The full check needs BunMail 0.16.0 or later, which says which server sent a message; with 0.15.0 only the content is checked. ([#21](https://github.com/mohamedboukari/bunmail-mailbox/issues/21))
- The Compose file starts rspamd, so the spam check is on by default. It needs up to 320 MB more memory. **To update, download `docker-compose.yml` again.** The [guide](https://github.com/mohamedboukari/bunmail-mailbox/blob/v0.2.0/docs/self-hosting.md#spam-check) shows how to change the limit for Junk, what leaves the server, and how to turn it off. ([#21](https://github.com/mohamedboukari/bunmail-mailbox/issues/21))

### Security

- Limits on IMAP commands. Before the login, only the commands for the login are read. A command has at most 50 KiB with everything in it (the message of an upload has its own limit), a search at most 100 `NOT`, `OR` and brackets, and one download at most 1 MiB of chosen header fields for each message. At most 2 passwords are checked at once, before it was 4. Mail apps stay far below these limits. ([#67](https://github.com/mohamedboukari/bunmail-mailbox/issues/67))

## [0.1.0] - 2026-12-30

The first version. bunmail-mailbox gives every person on your domain a private mailbox that they read in their usual mail app, next to [BunMail](https://github.com/mohamedboukari/bunmail), which receives and sends the mail.

**Install it** with the [self-hosting guide](https://github.com/mohamedboukari/bunmail-mailbox/blob/v0.1.0/docs/self-hosting.md). You need BunMail 0.15.0 or later, Docker, and a TLS certificate for the mail host.

**This is an early version. Know these limits before you use it:**

- There is no spam check yet ([#21](https://github.com/mohamedboukari/bunmail-mailbox/issues/21)). Everything BunMail accepts lands in the inbox.
- There are no storage limits per user ([#18](https://github.com/mohamedboukari/bunmail-mailbox/issues/18)).
- Mail apps cannot create their own folders, and the server cannot search in the text of messages ([#17](https://github.com/mohamedboukari/bunmail-mailbox/issues/17)).
- It works with Apple Mail and the Gmail app on Android. Other apps are not on a tested list yet ([#16](https://github.com/mohamedboukari/bunmail-mailbox/issues/16)).
- Mail from before the installation is not imported.

### Added

**Reading mail**

- IMAP over TLS on port 993, with a password for each device ([#8](https://github.com/mohamedboukari/bunmail-mailbox/issues/8)).
- The folders Inbox, Sent, Drafts, Trash, Junk and Archive, with their roles, so mail apps use the right ones ([#8](https://github.com/mohamedboukari/bunmail-mailbox/issues/8)).
- Reading whole messages or parts of them, exactly as they were received, and searching by number, flag, date and size ([#9](https://github.com/mohamedboukari/bunmail-mailbox/issues/9)).
- Marking messages as read, answered or flagged, and deleting them ([#10](https://github.com/mohamedboukari/bunmail-mailbox/issues/10)). Copying and moving them between folders, which is how apps archive ([#23](https://github.com/mohamedboukari/bunmail-mailbox/issues/23)).
- Storing sent mail and drafts of up to 36 MiB ([#11](https://github.com/mohamedboukari/bunmail-mailbox/issues/11)).
- Push with `IDLE`: a waiting mail app hears at once about new mail and about changes made on another device ([#12](https://github.com/mohamedboukari/bunmail-mailbox/issues/12)).

**Receiving mail**

- Each message that BunMail receives is stored for its real recipients, byte for byte and once ([#4](https://github.com/mohamedboukari/bunmail-mailbox/issues/4), [#5](https://github.com/mohamedboukari/bunmail-mailbox/issues/5), [#6](https://github.com/mohamedboukari/bunmail-mailbox/issues/6)). A message that somebody deleted does not come back ([#34](https://github.com/mohamedboukari/bunmail-mailbox/issues/34)).
- Mail that arrived while the service was down is collected at the start and every 5 minutes ([#24](https://github.com/mohamedboukari/bunmail-mailbox/issues/24)).
- Optional: one user gets the mail for addresses that have no mailbox ([#6](https://github.com/mohamedboukari/bunmail-mailbox/issues/6)).

**Sending mail**

- Each device also gets its own password for sending through BunMail. It can only send as its user, and stops working when the device is revoked ([#14](https://github.com/mohamedboukari/bunmail-mailbox/issues/14)).

**Running it**

- Commands to manage users and devices ([#7](https://github.com/mohamedboukari/bunmail-mailbox/issues/7)), and a [management API](https://github.com/mohamedboukari/bunmail-mailbox/blob/v0.1.0/docs/api.md) for other programs, off by default ([#53](https://github.com/mohamedboukari/bunmail-mailbox/issues/53)).
- A Docker Compose file with its own PostgreSQL, and a guide with backups, restore and updates ([#15](https://github.com/mohamedboukari/bunmail-mailbox/issues/15)).
- The database is created and updated at the start ([#2](https://github.com/mohamedboukari/bunmail-mailbox/issues/2), [#3](https://github.com/mohamedboukari/bunmail-mailbox/issues/3)). A renewed certificate is used without a restart ([#8](https://github.com/mohamedboukari/bunmail-mailbox/issues/8)).

### Security

- 10 different wrong logins within 15 minutes lock the network they come from for 15 minutes, and one client may have 50 connections open ([#13](https://github.com/mohamedboukari/bunmail-mailbox/issues/13)).
- Passwords of devices are stored as argon2id hashes and shown once ([#7](https://github.com/mohamedboukari/bunmail-mailbox/issues/7)). Revoking a device ends its open sessions within a minute ([#8](https://github.com/mohamedboukari/bunmail-mailbox/issues/8)).
- The webhook of BunMail is checked by signature, time and size before anything else ([#4](https://github.com/mohamedboukari/bunmail-mailbox/issues/4)).
- The image runs without root and has no shell. The image and the archives carry a signed build provenance, which `gh attestation verify` checks.
