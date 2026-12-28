# Management API

Another program, such as BunMail's dashboard, manages users and their devices with this API. It does the same as the commands `mailboxd user`, `mailboxd app-password` and `mailboxd sending-key`, with the same rules.

It is **off by default**. Set `MANAGEMENT_API_SECRET` (at least 32 characters, for example from `openssl rand -hex 32`) and it answers on the port of the webhook (`WEBHOOK_LISTEN_ADDR`, 8080 by default). Without the secret its paths answer 404.

> **Whoever has the secret can create a device for any user and read all their mail.** The port has no encryption, so keep it on a private network that only trusted programs share, and never publish it. The secret must not be the webhook secret or the BunMail API key; the service refuses to start with either.

## Requests

Send the secret with every request:

```
Authorization: Bearer <MANAGEMENT_API_SECRET>
```

Bodies are JSON, at most 4 KiB. `{id}` and `{deviceId}` are the numbers from the lists, never an address or a name.

| Request | Body | Answer |
| --- | --- | --- |
| `GET /api/v1/users` | | 200, a list of users, sorted by address |
| `POST /api/v1/users` | `{"address": "alice@example.com"}` | 201, the user. They get the standard folders, and no device yet |
| `POST /api/v1/users/{id}/disable` | | 200, a change. The user cannot log in or send; their mail stays and new mail is still stored |
| `POST /api/v1/users/{id}/enable` | | 200, a change. The devices can receive again; to send, each needs a new sending key |
| `DELETE /api/v1/users/{id}` | `{"address": "alice@example.com"}` | 200, a change. Deletes the user and all their mail, **for good**. The address must be the one of this user, or nothing is deleted |
| `GET /api/v1/users/{id}/devices` | | 200, a list of devices, oldest first and revoked ones included |
| `POST /api/v1/users/{id}/devices` | `{"name": "phone"}` | 201, the device and its two passwords |
| `DELETE /api/v1/users/{id}/devices/{deviceId}` | | 200, a change. The device cannot log in or send any more |
| `POST /api/v1/users/{id}/devices/{deviceId}/sending-key` | | 200, a new password for sending. The old one stops, the one for receiving stays |

## Answers

`{"success": true, "data": ...}`, where `data` is one of these:

```jsonc
// a user
{ "id": 1, "address": "alice@example.com", "status": "active", "createdAt": "2026-12-27T14:04:05Z" }  // or "disabled"

// a device; label is the first group of its app password, which is not secret
{ "id": 3, "name": "phone", "label": "a1b2", "createdAt": "2026-12-27T14:04:05Z", "lastUsedAt": null, "revokedAt": null, "canSend": true }

// a new device
{ "device": { }, "imap": { "userName": "alice@example.com", "password": "..." }, "smtp": { "userName": "apikey", "password": "..." } }

// a new password for sending
{ "smtp": { "userName": "apikey", "password": "..." }, "sendingKeyPending": false }

// a change
{ "sendingKeyPending": false }
```

- **The passwords are in this one answer only.** They cannot be shown again. If the answer is lost, revoke the device and create it again, or ask for a new sending key.
- **`sendingKeyPending: true`** means that the change was made, but BunMail could not be reached to stop a sending key, which still works. Nothing has to be repeated: the service tries again every minute.
- Every answer has `Cache-Control: no-store`.

## Errors

`{"success": false, "error": "<text for a person>", "code": "<CODE>"}`

| Status | Code | Meaning |
| --- | --- | --- |
| 400 | `INVALID_BODY` | The body is not the expected JSON |
| 400 | `INVALID_ADDRESS` | Not a usable email address (ASCII only) |
| 400 | `INVALID_NAME` | The name of a device is 1 to 64 printable characters |
| 400 | `NOT_CONFIRMED` | The address in a delete is not the one of this user |
| 401 | `UNAUTHORIZED` | The secret is missing or wrong |
| 404 | `USER_NOT_FOUND` | No user has this id |
| 404 | `DEVICE_NOT_FOUND` | This user has no such device, or it is revoked already |
| 409 | `USER_EXISTS` | The address belongs to a user already |
| 409 | `DEVICE_NAME_TAKEN` | The user has another live device with this name |
| 409 | `USER_DISABLED` | A disabled user cannot get a device or a sending key |
| 413 | `BODY_TOO_LARGE` | The body is over 4 KiB |
| 429 | `TOO_MANY_ATTEMPTS` | Too many wrong secrets, see `Retry-After` |
| 500 | `INTERNAL_ERROR` | The log of the service says why |
| 502 | `BUNMAIL_UNAVAILABLE` | BunMail did not create a sending key in time, so nothing was changed here. If it was only slow, an unused key `Mailbox: <device>` can stay in BunMail, whose password nobody has seen |

An unknown path (404) or method (405) is answered in plain text.

**Limits:** after 10 wrong secrets within a minute, every request from that IP address is refused for a minute, also with the right secret. Other addresses are not affected. A request may take up to 25 seconds while BunMail is slow, and up to 10 more to take back a key, so let the caller wait for 40.

## Log

Every change is one line with the ids, the caller's address and the shortened address of the user (`a***@example.com`). A refused request is a warning with its code. The log never holds a password, the secret or the name of a device.
