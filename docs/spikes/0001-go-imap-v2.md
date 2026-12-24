# Spike 0001: go-imap v2 as the IMAP server library

- **Issue:** [#1](https://github.com/mohamedboukari/bunmail-mailbox/issues/1)
- **Version tried:** `github.com/emersion/go-imap/v2 v2.0.0-beta.9` (tagged 2026-11-12). The service uses beta.10: on the server side it only adds that a command line that cannot be skipped ends the connection
- **Decision:** **go**, with the conditions in "Decision" below
- **Real mail apps:** see "Real mail apps"; the automated part is done
- **Code:** not merged, as planned. It stays readable in [#29](https://github.com/mohamedboukari/bunmail-mailbox/pull/29) at commit `d564ae4`; the dependency arrives with the IMAP server (#8)

## What was built

`cmd/spike`: a throwaway server. It uses go-imap's own in-memory backend (`imapserver/imapmemserver`) with one user, the six standard folders and three messages, served over implicit TLS with a self-signed certificate made at start. A timer drops a new message into INBOX every 30 seconds so IDLE can be watched.

```bash
git fetch origin pull/29/head && git checkout d564ae4
go run ./cmd/spike                      # 127.0.0.1:1993, prints the user and a fresh password
go run ./cmd/spike -addr 0.0.0.0:1993 -host mail.test -deliver-every 10s -debug
```

`cmd/spike/main_test.go` drives it with go-imap's own client over TLS. Python's `imaplib`, as a second and independent client, could also log in, list the folders, fetch, move a message and see new mail arrive.

## What worked

All of it through the real protocol, client to server over TLS:

| MVP feature (plan, section 7) | Result |
| --- | --- |
| LOGIN over implicit TLS, wrong password refused | Works. Without TLS the library advertises `LOGINDISABLED` and refuses LOGIN on its own (`InsecureAuth` is off by default) |
| LIST, with SPECIAL-USE attributes | Works, see the note on SPECIAL-USE below |
| SELECT / EXAMINE, STATUS | Works: EXISTS, UIDVALIDITY, UIDNEXT |
| FETCH and UID FETCH | Works. `BODY[]` came back **byte for byte**, including bare LF, trailing spaces, 8 bit bytes and a NUL, and `RFC822.SIZE` matched |
| STORE flags | Works |
| COPY with UIDPLUS | Works: `COPYUID` with UIDVALIDITY, source and destination UIDs |
| MOVE with UIDPLUS | Works: `COPYUID`, and the message leaves the source |
| EXPUNGE and UID EXPUNGE | Works: UID EXPUNGE removed only the named message |
| APPEND (Sent copy) | Works: `APPENDUID` returned |
| IDLE | Works: a message delivered from outside the session reached the idling client as `EXISTS` at once |

How UIDPLUS is exposed: there is no separate interface. `Session.Copy` returns `*imap.CopyData`, `Session.Append` returns `*imap.AppendData`, `SessionMove.Move` writes `CopyData` through a `MoveWriter`, and `Session.Expunge` receives an optional `*imap.UIDSet` (non-nil for UID EXPUNGE). The backend fills in the UIDs and the library writes the response codes when `UIDPLUS` is in `Options.Caps`.

## How the server side is shaped

- We implement one interface, `imapserver.Session` (about 20 methods), plus small optional ones: `SessionMove`, `SessionNamespace`, `SessionAppendLimit`, `SessionSASL`. One session object per connection, created in `Options.NewSession`. That maps cleanly onto our thin `internal/imapserver` adapter calling services.
- FETCH is streamed: the backend gets a `FetchResponseWriter` and `WriteBodySection(section, size)` returns an `io.WriteCloser`, so a large message never has to sit in memory. APPEND hands us a reader with the size known up front.
- `imapserver.MailboxTracker` and `SessionTracker` do the hard part of IMAP: per-session sequence numbers and queued updates (EXISTS, EXPUNGE, FETCH flags), and `SessionTracker.Idle` is the whole of IDLE. Ingest only has to call `QueueNumMessages` on the tracker of the mailbox. With more than one instance, something (PostgreSQL `LISTEN` / `NOTIFY`) has to carry that call between processes (#12).
- Helpers do the MIME work from the raw bytes: `ExtractBodySection`, `ExtractEnvelope`, `ExtractBodyStructure`, `MatchList`.
- The library recovers a panic in a command handler and keeps the server up.
- `imapmemserver` (about 1,000 lines) is a complete worked example of a backend, including the tracker use. It is the reference to read before M2.

## What was missing or awkward

Ordered by how much it matters to the plan.

1. **Extensions of phases 2 and 3 are not in the server.** `imapserver` has no CONDSTORE / QRESYNC (no MODSEQ in `FetchResponseWriter`, no `HIGHESTMODSEQ`), no QUOTA, no ID, no COMPRESS, and no NOTIFY, SORT or THREAD. The client package has several of them, the server has none. An unknown command gets `BAD`, and the command switch is not extensible from outside, so these cannot be added in our code: they need an upstream contribution or a fork. This touches #18 (QUOTA) and the phase 3 list. The MVP and SEARCH, CREATE, RENAME, DELETE are covered.
2. **No `context.Context` anywhere.** Session methods take none, so our rule "every session takes a context and honours cancellation" has to be met in the adapter: one context per connection, cancelled in `Session.Close`, passed to every service call.
3. **No graceful shutdown.** `Server.Close` drops every connection at once. A deploy cuts sessions mid-command; mail apps reconnect, but a clean `BYE` needs our own tracking of connections (`Conn.Bye` exists).
4. **No limits beyond APPEND size.** No maximum number of connections (total, per IP or per user) and no hook for them; timeouts are fixed constants (30 seconds per command, 35 minutes in IDLE, 5 minutes per literal). Connection limits (threat T7) have to wrap the `net.Listener` we pass to `Serve`. Login throttling (#13) can live in `Session.Login`, which can read the peer address from `Conn.NetConn()`.
5. **Advertising IMAP4rev2 switches on more than it looks.** `CapSet.Has` treats every capability that is part of IMAP4rev2 as present, so with `IMAP4rev2` in `Options.Caps` the server also advertised `CHILDREN` and `SEARCHRES`, which the spike never listed. The backend then has to honour all of them (the `$` search result, extended LIST, ESEARCH). Recommendation: start M2 with `IMAP4rev1` plus the extensions we implement, and add `IMAP4rev2` when the backend covers it.
6. **SPECIAL-USE needs care in our backend.** The protocol layer is fine, but `imapmemserver` ignores the special use passed to CREATE, and returns the attributes only when the client asks with `RETURN (SPECIAL-USE)`. Several mail apps send a plain `LIST` and still expect `\Sent` and `\Trash`. The spike replaces `List` to return the attributes always; our backend should do the same.
7. **Logging is `Printf` only** (`imapserver.Logger`), so library errors arrive as one formatted string. A small adapter to `slog` is enough, but they carry no IDs, and `Options.DebugWriter` dumps passwords: never enable it outside a spike.
8. **Read-only is not enforced for us.** Upstream issue [#797](https://github.com/emersion/go-imap/issues/797): after EXAMINE the library still passes STORE, EXPUNGE and MOVE to the backend, and [#672](https://github.com/emersion/go-imap/issues/672): `Expunge` is called on CLOSE for a read-only mailbox. Our session must remember that it was opened read-only and refuse writes itself. Needs a test in M2.
9. **Sharp edges in `imapmemserver` only** (we will not ship it): `User.Append` panics on nil options, and there is no way to list a user's folders from outside.

## Risk: it is a beta

- Tags: beta.5 2025-02, beta.6 2025-07, beta.7 2025-09, beta.8 2025-12, beta.9 2026-11. Releases are slow and there was an eleven month gap before the current one. The repository is active (last push 2026-11-14) and v2 is its default branch.
- No stable v2 and no promise of API stability between betas. The surface we depend on is small (the `Session` interface, the writers, the tracker), so a breaking beta means changes in `internal/imapserver` only, provided no business logic leaks into that package, which CLAUDE.md already demands.
- 91 open issues on the repository; the search for open ones about `imapserver` gave the two read-only ones above and nothing that blocks the MVP.

## Decision

**Go: build the MVP on go-imap v2.** Every MVP command works through the real protocol, the raw bytes survive untouched, and the session interface fits the planned architecture. Writing the protocol ourselves would cost months for no gain.

Conditions:

- Pin `v2.0.0-beta.9` exactly; review every bump by hand against the `Session` interface (already the plan).
- Keep the adapter thin, so a beta that changes the interface stays a one package change.
- Enforce read-only, connection limits, contexts and SPECIAL-USE on plain LIST ourselves (points 2 to 6 and 8).
- **Plan change to consider:** phase 2 QUOTA (#18) and phase 3 CONDSTORE / QRESYNC, COMPRESS and ID are not available in the library. Either contribute them upstream when their phase comes, or drop them from the plan. None of them blocks the pilot. Keeping `mailboxes.highest_modseq` and `messages.modseq` in the schema (#3) costs nothing and keeps the door open.

## Real mail apps

The issue asks for Apple Mail and, if possible, Thunderbird: log in, list folders, read a message, see a new one arrive.

| App | Log in | Folders with their roles | Read | New mail arrives (IDLE) | Copy, move, delete |
| --- | --- | --- | --- | --- | --- |
| Thunderbird | not tested yet | | | | |
| Apple Mail | not tested yet | | | | |

How to test: check out the spike commit (see "What was built"), run `go run ./cmd/spike`, add an IMAP account for `test@example.com` on `localhost`, port `1993`, SSL/TLS, normal password (printed at start), and accept the self-signed certificate. Skip or cancel the outgoing server: the spike has no SMTP.
