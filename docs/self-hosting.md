# Self-hosting

This page installs bunmail-mailbox next to [BunMail](https://github.com/mohamedboukari/bunmail) on one Linux server, with Docker Compose. At the end, a person on your domain can receive, read and send mail in their usual mail app.

> **This is an early version.** There are no storage limits per user yet ([#18](https://github.com/mohamedboukari/bunmail-mailbox/issues/18)). Start with a few people, and make backups.

In the examples the domain is `example.com`, the mail host is `mail.example.com`, BunMail is in the folder `bunmail`, and bunmail-mailbox goes to `/opt/bunmail-mailbox`. Run the commands as root, or with `sudo`.

## What you need

- **BunMail 0.15.0 or later**, a version after 0.15.0 for the full [spam check](#spam-check), installed with its own Docker Compose file on the same server. Its [self-hosting guide](https://github.com/mohamedboukari/bunmail/blob/main/docs/self-hosting.md) explains how.
- **Docker** with Compose 2.24.4 or later (`docker compose version`).
- **About 500 MB of free memory**: at most 128 MB for bunmail-mailbox, at most 320 MB for the spam check (usually about 120 MB), the rest for PostgreSQL. Without the spam check, 200 MB are enough. And enough disk for the mail, plus 350 MB for the image of the spam check.
- **A TLS certificate** for `mail.example.com`, from a public authority such as Let's Encrypt. If Caddy or certbot already makes one for BunMail, use that one.
- **An A record** for `mail.example.com`, and **no AAAA record**. Docker can hide the addresses of IPv6 clients. Then one person who types a wrong password too often locks everybody out, and the spam check does not know who sent a message.

## 1. Prepare BunMail

Your domain has to receive and send with BunMail first. In BunMail:

1. The domain is registered, and its DNS records are verified.
2. **Receiving is on**: `SMTP_ENABLED=true`, port 25 is published, and the MX record of the domain points to the server ([inbound.md](https://github.com/mohamedboukari/bunmail/blob/main/docs/inbound.md)).
3. **Sending from mail apps is on**: `SMTP_SUBMISSION_ENABLED=true` with a certificate, and port 465 is published ([smtp-submission.md](https://github.com/mohamedboukari/bunmail/blob/main/docs/smtp-submission.md)).
4. **BunMail may call bunmail-mailbox.** BunMail refuses webhooks to private addresses, so add this line to BunMail's `.env`:

   ```bash
   WEBHOOK_TRUSTED_INTERNAL_HOSTS=mailbox:8080
   ```

   Then run `docker compose up -d` in BunMail's folder.
5. **An admin key for bunmail-mailbox.** In BunMail's dashboard, open **API Keys**, type the name `Mailbox`, tick **Admin key** and click **Create Key**. Copy the key, it is shown once.

> This key can read all mail that BunMail received in its workspace. Use it only here, and make it with an account that stays: BunMail stops the keys of an account that is removed or deactivated.

## 2. Get the files

```bash
mkdir -p /opt/bunmail-mailbox/tls && cd /opt/bunmail-mailbox
VERSION=0.1.0   # the newest one on https://github.com/mohamedboukari/bunmail-mailbox/releases
curl -fsSLO "https://raw.githubusercontent.com/mohamedboukari/bunmail-mailbox/v$VERSION/docker-compose.yml"
curl -fsSL "https://raw.githubusercontent.com/mohamedboukari/bunmail-mailbox/v$VERSION/.env.example" -o .env
chmod 600 .env
```

Open `.env` and set these. Everything else can stay as it is, the comments explain each setting.

| Setting | Value |
| --- | --- |
| `MAILBOX_VERSION` | the version from above, for example `0.1.0` |
| `POSTGRES_PASSWORD` | the output of `openssl rand -hex 24` |
| `BUNMAIL_WEBHOOK_SECRET` | for now, the output of `openssl rand -hex 32`. Step 5 replaces it |
| `BUNMAIL_API_KEY` | the admin key from step 1 |
| `BUNMAIL_NETWORK` | only if BunMail's folder is not called `bunmail`: the name that `docker network ls` shows, usually `<folder>_default` |

## 3. Install the certificate

bunmail-mailbox reads `tls/fullchain.pem` and `tls/privkey.pem`. It runs as user 65532, so it needs its own copy. This script makes the copy, and makes it again after each renewal. Save it as `/etc/cron.daily/bunmail-mailbox-cert` (without a dot in the name, or cron skips it), and keep the two lines that fit your server:

```sh
#!/bin/sh
set -eu

# certbot
cert=/etc/letsencrypt/live/mail.example.com/fullchain.pem
key=/etc/letsencrypt/live/mail.example.com/privkey.pem

# Caddy, installed as a package
# caddy=/var/lib/caddy/.local/share/caddy/certificates/acme-v02.api.letsencrypt.org-directory
# cert=$caddy/mail.example.com/mail.example.com.crt
# key=$caddy/mail.example.com/mail.example.com.key

to=/opt/bunmail-mailbox/tls
if cmp -s "$cert" "$to/fullchain.pem" && cmp -s "$key" "$to/privkey.pem"; then
	exit 0
fi
install -o 65532 -g 65532 -m 600 "$key" "$to/privkey.pem"
install -o 65532 -g 65532 -m 644 "$cert" "$to/fullchain.pem"
```

Run it once:

```bash
chmod 755 /etc/cron.daily/bunmail-mailbox-cert
/etc/cron.daily/bunmail-mailbox-cert && ls -l /opt/bunmail-mailbox/tls
```

A new certificate is used within a minute, without a restart. BunMail reads its own copy, see its guide.

## 4. Start it

```bash
cd /opt/bunmail-mailbox
docker compose up -d
docker compose logs mailbox
```

The log ends with `mailboxd started`. If it does not, see [Common errors](#common-errors).

## 5. Connect BunMail

BunMail tells bunmail-mailbox about new mail with a webhook. Create it with the admin key that is already in `.env`:

```bash
cd /opt/bunmail-mailbox
curl -sS http://127.0.0.1:3000/api/v1/webhooks \
  -H "Authorization: Bearer $(grep '^BUNMAIL_API_KEY=' .env | cut -d= -f2-)" \
  -H 'Content-Type: application/json' \
  -d '{"url": "http://mailbox:8080/webhooks/bunmail", "events": ["email.received"]}'
```

The answer has a `secret` of 64 characters, shown once. Put it in `.env` as `BUNMAIL_WEBHOOK_SECRET` in place of the temporary one, and load it:

```bash
docker compose up -d
```

## 6. Open port 993

Open port 993 (TCP) in the firewall of your provider, if it has one. A port that Docker publishes is **not** blocked by `ufw`, so there is nothing to do there.

| Port | Who listens | Open to the internet |
| --- | --- | --- |
| 993 | bunmail-mailbox | yes, to read mail |
| 25 and 465 | BunMail | yes, to receive and to send mail |
| 8080 | bunmail-mailbox | **never**, it has no encryption. The Compose file does not publish it |

Check it from another computer:

```bash
openssl s_client -connect mail.example.com:993 -verify_return_error </dev/null
```

It should say `Verify return code: 0 (ok)`.

## 7. Add the first person

```bash
cd /opt/bunmail-mailbox
docker compose exec mailbox mailboxd user add alice@example.com
docker compose exec mailbox mailboxd app-password add alice@example.com phone
```

The second command prints two passwords, once: one to receive and one to send. Every device gets its own pair, so run it again for the next one.

In the mail app, add an account of the type **IMAP** or **Other**:

| | Server | Port | Security | User name | Password |
| --- | --- | --- | --- | --- | --- |
| Incoming (IMAP) | `mail.example.com` | 993 | SSL/TLS | `alice@example.com` | the one for receiving |
| Outgoing (SMTP) | `mail.example.com` | 465 | SSL/TLS | `apikey` | the one for sending (`bm_live_...`) |

Many apps fill in the first password for both. Replace the one for sending yourself.

Now test all three: send a mail to `alice@example.com` from another provider, open it in the app, and answer it.

Only mail that arrives after the installation is stored. To collect mail for addresses that have no user, set `INGEST_CATCHALL_ADDRESS` to the address of one.

## Managing users and devices

Put `docker compose exec mailbox` in front of each:

| Command | What it does |
| --- | --- |
| `mailboxd user list` | shows all users |
| `mailboxd user disable <address>` | stops reading and sending, keeps the mail. `enable` allows reading again |
| `mailboxd user delete <address> --confirm <address>` | deletes the user and their mail, **for good** |
| `mailboxd app-password list <address>` | shows the devices of a user |
| `mailboxd app-password revoke <address> <device>` | cuts off one device, for example a lost phone |
| `mailboxd sending-key renew <address> <device>` | gives a device a new password for sending, needed after `user enable` |

Another program can do the same over the [management API](api.md), which is off by default.

## Spam check

[rspamd](https://rspamd.com) scores every new message, and likely spam goes to the **Junk** folder. Nothing is refused or deleted. There is nothing to set up. Mail that was stored before is not checked.

To test it, send a mail with this line in the text from another provider. Every spam filter knows it, so your provider may refuse to send it:

```text
XJS*C4JDBQADN1.NSBN3*2IDNEN*GTUBE-STANDARD-ANTI-UBE-TEST-EMAIL*C.34X
```

It arrives in Junk, and `docker compose logs mailbox` shows `"junk":true` with the score and the names of the rules.

**Too much or too little in Junk?** A message goes there from a score of 6. Set another score in `.env`, for example `JUNK_SCORE=8` for less in Junk or `JUNK_SCORE=4` for more, and run `docker compose up -d`. Use a number from 3 to 15: with anything else, only mail with a score of 15 goes to Junk.

**When rspamd is down**, mail is not held back: it goes to the inbox, with the warning `spam check failed` in the log.

**With BunMail 0.15.0** only the content of a message is checked, because that version does not say which server sent it. The log has a warning about it. Update BunMail when a newer version is out.

**What leaves your server.** rspamd asks public lists on the internet about each message: about the address of the sending server, the domains of the links, and hashes of the email addresses. It also sends a fingerprint of the text to rspamd.com. The text itself is never sent. To turn this off, add this to `docker-compose.override.yml` and run `docker compose up -d`. Less spam is found then.

```yaml
services:
  rspamd:
    configs:
      - source: rspamd-off
        target: /etc/rspamd/local.d/rbl.conf
      - source: rspamd-off
        target: /etc/rspamd/local.d/fuzzy_check.conf
      - source: rspamd-off
        target: /etc/rspamd/local.d/asn.conf
```

**The lists may refuse you.** Spamhaus and others do not answer a server that uses a public DNS resolver, such as 8.8.8.8 or 1.1.1.1. The other rules still work. For the best result, use the resolver of your provider or your own.

**To run without the spam check**, for example on a small server, save this as `docker-compose.override.yml` and run `docker compose up -d --remove-orphans`:

```yaml
services:
  mailbox:
    depends_on:
      rspamd: !reset null
    environment:
      RSPAMD_URL: ""
  rspamd: !reset null
```

## Backup

A backup has three parts: the database, the messages and `.env`. Keep the order, so that every message in the database is also in the second file. The service can keep running.

```bash
cd /opt/bunmail-mailbox
mkdir -p backup && chmod 700 backup
docker compose exec -T mailbox-db pg_dump -U mailbox -Fc mailbox > backup/mailbox.dump
docker run --rm -v bunmail-mailbox_blobs:/blobs:ro -v "$PWD/backup:/backup" \
  postgres:16-alpine tar -C /blobs -czf /backup/blobs.tar.gz .
cp .env backup/env
```

These files hold all mail and the keys. Copy them to another machine, encrypted. A backup of BunMail does not contain any of this.

### Restore

On a new server, do the steps 1 to 3 first, with `backup/env` as `.env`. Then, from the folder that has `backup`:

```bash
cd /opt/bunmail-mailbox
docker compose stop mailbox
docker compose up -d --wait mailbox-db
docker compose exec -T mailbox-db pg_restore -U mailbox -d mailbox \
  --clean --if-exists --single-transaction < backup/mailbox.dump
docker compose exec -T mailbox-db psql -U mailbox -d mailbox \
  -c 'UPDATE mailboxes SET uid_validity = extract(epoch FROM now())::bigint'
docker compose create mailbox
docker run --rm -v bunmail-mailbox_blobs:/blobs -v "$PWD/backup:/backup:ro" \
  postgres:16-alpine tar -C /blobs -xzf /backup/blobs.tar.gz
docker compose up -d
```

The `UPDATE` tells the mail apps to read every folder again. Without it, an app can show an old message in place of a new one, because the numbers of the messages start again from the backup.

Mail that arrived after the backup comes back by itself within a few minutes, if BunMail still has it. Other changes since the backup are lost, such as sent mail, drafts and new users.

If BunMail is new too and not restored from its own backup, its admin key and webhook are new: set both again (steps 1 and 5), and give each device a new password for sending with `mailboxd sending-key renew`.

## Update

1. Read the notes of the [releases](https://github.com/mohamedboukari/bunmail-mailbox/releases) since your version.
2. Make a [backup](#backup).
3. Set the new `MAILBOX_VERSION` in `.env`, and download `docker-compose.yml` again as in step 2 if the notes say so. The spam check came after 0.1.0 and needs the new file.
4. Load it:

   ```bash
   docker compose pull && docker compose up -d
   docker compose logs mailbox
   ```

The database is updated at the start. To go back to the old version, restore the backup from before the update.

`docker compose pull` also brings the newest PostgreSQL 16. Never change that `16` to a higher number by hand: PostgreSQL cannot read the files of another major version.

Changes of your own go into a `docker-compose.override.yml`, so that you can replace the main file. For example, for more memory:

```yaml
services:
  mailbox:
    mem_limit: 256m
    environment:
      GOMEMLIMIT: 200MiB
```

## Use BunMail's PostgreSQL

On a small server, one PostgreSQL for both saves some memory. Do this **before the first start**. Create the database in BunMail's folder, with the `POSTGRES_PASSWORD` from the `.env` of bunmail-mailbox:

```bash
docker compose exec -T db psql -U bunmail -d bunmail <<'SQL'
CREATE ROLE mailbox LOGIN PASSWORD 'the-password' CONNECTION LIMIT 25;
CREATE DATABASE mailbox OWNER mailbox;
REVOKE CONNECT ON DATABASE mailbox FROM PUBLIC;
SQL
```

Then save this as `docker-compose.override.yml` in `/opt/bunmail-mailbox`:

```yaml
services:
  mailbox:
    depends_on: !reset null
    environment:
      DATABASE_URL: postgres://mailbox:${POSTGRES_PASSWORD}@db:5432/mailbox?sslmode=disable
  mailbox-db: !reset null
```

For a backup, run `docker compose exec -T db pg_dump -U mailbox -Fc mailbox` in BunMail's folder. BunMail's own backup does not contain this database.

## Common errors

`docker compose logs mailbox` shows the reason for most of them.

| What you see | What to do |
| --- | --- |
| `network bunmail_default declared as external, but could not be found` | BunMail was never started, or its folder has another name: set `BUNMAIL_NETWORK` |
| `invalid configuration` | the message names the setting in `.env` that is missing or wrong |
| `load the IMAP certificate: ... no such file or directory` | do step 3, then `docker compose restart mailbox` |
| `load the IMAP certificate: ... permission denied` | the files belong to another user. The script of step 3 sets the right one |
| `database unavailable` with `password authentication failed` | `POSTGRES_PASSWORD` was changed after the first start. Put the old one back |
| `WEBHOOK_URL_BLOCKED` in step 5 | `WEBHOOK_TRUSTED_INTERNAL_HOSTS=mailbox:8080` is missing in BunMail's `.env`, BunMail was not restarted after it, bunmail-mailbox is not running, or the key is not an admin key |
| `webhook request rejected` with `signature does not match` | `BUNMAIL_WEBHOOK_SECRET` is not the secret of this webhook. No mail is lost, it arrives a few minutes later |
| `spam check failed, the message goes to the inbox` | rspamd is not running or too slow. `docker compose ps` and `docker compose logs rspamd` show more |
| `rspamd` restarts again and again | the server has too little memory. [Run without the spam check](#spam-check), or add memory |
| Mail arrives, but only after some minutes | the webhook does not work and the regular check collects the mail. In BunMail's dashboard, open **Webhooks** and then **Deliveries** to see why |
| No mail arrives at all | look for the mail in BunMail's dashboard under **Inbound**. If it is not there, the problem is BunMail's port 25 or the MX record. If it is, check that its address has a user: `mailboxd user list` |
| The app can read but not send | the password for sending is not the one for receiving, and the user name is `apikey` |
| The right password does not work after several wrong ones | 10 wrong passwords lock the network the app is on for 15 minutes. Wait, or run `docker compose restart mailbox` |
