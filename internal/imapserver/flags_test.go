package imapserver

import (
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	stored    = "a OK STORE completed"
	uidStored = "a OK UID STORE completed"
	idle      = "a OK NOOP completed"
)

func TestStore(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	mail.alice("SELECT INBOX")
	// Alice has the UIDs 1 (seen), 2, 5 (seen, deleted) and 8.
	check(t, mail.alice, []exchange{
		{`STORE 1:2 +FLAGS (\Flagged $Forwarded)`, []string{
			`* 1 FETCH (FLAGS (\Seen \Flagged $Forwarded))`, `* 2 FETCH (FLAGS (\Flagged $Forwarded))`, stored,
		}},
		{`UID STORE 5:* -flags \Seen`, []string{`* 3 FETCH (UID 5 FLAGS (\Deleted))`, "* 4 FETCH (UID 8 FLAGS ())", uidStored}},
		{`STORE 1 FLAGS (\Draft \answered work)`, []string{`* 1 FETCH (FLAGS (\Draft \Answered work))`, stored}},
		{`STORE 1 +FLAGS (WORK)`, []string{`* 1 FETCH (FLAGS (\Draft \Answered work))`, stored}},
		{`STORE 1:4 FLAGS.SILENT ()`, []string{stored}},
		{`STORE 4 +FLAGS.SILENT (\Seen)`, []string{stored}},
		{`STORE 4 -FLAGS.SILENT (\Seen)`, []string{stored}},
		// Nothing about its own changes comes later.
		{"NOOP", []string{idle}},
		{"FETCH 1:* FLAGS", []string{"* 1 FETCH (FLAGS ())", "* 2 FETCH (FLAGS ())", "* 3 FETCH (FLAGS ())", "* 4 FETCH (FLAGS ())", fetched}},

		{`STORE 9 FLAGS (\Seen)`, []string{stored}},
		{`UID STORE 3,99 FLAGS (\Seen)`, []string{uidStored}},
		{`UID STORE $ FLAGS (\Seen)`, []string{refused}},
		{`STORE 1 FLAGS (\Recent)`, []string{"a BAD There is no such system flag"}},
		{`STORE 1 FLAGS (\*)`, []string{"a BAD There is no such system flag"}},
		{`STORE 1 +FLAGS (` + strings.Repeat("x", 65) + `)`, []string{"a NO [LIMIT] Too many keywords, or one is too long"}},
	})
	mail.alice("EXAMINE INBOX")
	check(t, mail.alice, []exchange{{`STORE 1 FLAGS (\Seen)`, []string{"a NO [CANNOT] The mailbox was opened read-only"}}})
	mail.noProblems(t)
}

// TestReading marks messages as read by downloading them.
func TestReading(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	for _, id := range []string{"inb_1", "inb_2", "inb_3", "inb_4"} {
		mail.receive(t, id, "A: b\r\n\r\nx", time.Now(), mail.aliceID)
	}
	mail.alice("EXAMINE INBOX")
	check(t, mail.alice, []exchange{{"FETCH 5 BODY[TEXT]", []string{"* 5 FETCH (BODY[TEXT] {1}", "x)", fetched}}})
	mail.alice("SELECT INBOX")
	check(t, mail.alice, []exchange{
		{"FETCH 5 BODY.PEEK[TEXT]", []string{"* 5 FETCH (BODY[TEXT] {1}", "x)", fetched}},
		{"FETCH 5 (ENVELOPE RFC822.HEADER)", []string{"* 5 FETCH (ENVELOPE (NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL) RFC822.HEADER {8}", "A: b", "", ")", fetched}},
		{"FETCH 5 (FLAGS BODY.PEEK[1])", []string{"* 5 FETCH (FLAGS () BODY[1] {1}", "x)", fetched}},
		{"UID FETCH 9 BODY[TEXT]", []string{`* 5 FETCH (UID 9 FLAGS (\Seen) BODY[TEXT] {1}`, "x)", uidFetched}},
		{"FETCH 5 BODY[TEXT]", []string{"* 5 FETCH (BODY[TEXT] {1}", "x)", fetched}},
		{"FETCH 6 (FLAGS BODY[1])", []string{`* 6 FETCH (FLAGS (\Seen) BODY[1] {1}`, "x)", fetched}},
		{"FETCH 7 (BODY.PEEK[1] BODY[TEXT])", []string{`* 7 FETCH (FLAGS (\Seen) BODY[1] {1}`, "x BODY[TEXT] {1}", "x)", fetched}},
		{"NOOP", []string{idle}},
		// One that could not be read is still unread.
		{"FETCH 2 BODY[]", []string{corrupted}},
		{"SEARCH UNSEEN", []string{"* SEARCH 2 4 8", searched}},
	})
}

// TestSessionsOfOneUser changes the same folder from two devices.
func TestSessionsOfOneUser(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	const address = "alice@example.com"
	phone, laptop := mail.alice, talk(t, mail.address, address, mail.passwords[address])
	phone("SELECT INBOX")
	laptop("EXAMINE INBOX")

	phone(`STORE 2 +FLAGS.SILENT (\Flagged)`)
	phone(`STORE 4 FLAGS.SILENT (\Seen work)`)
	check(t, laptop, []exchange{
		{"NOOP", []string{`* 2 FETCH (UID 2 FLAGS (\Flagged))`, `* 4 FETCH (UID 8 FLAGS (\Seen work))`, idle}},
		{"NOOP", []string{idle}},
	})

	// Both change something before they hear of the other.
	laptop("SELECT INBOX")
	phone(`STORE 1 FLAGS.SILENT (phone)`)
	mail.receive(t, "inb_1", "new", time.Now(), mail.aliceID)
	check(t, laptop, []exchange{
		{`STORE 2 FLAGS.SILENT (laptop)`, []string{
			"* 1 FETCH (UID 1 FLAGS (phone))", "* 2 FETCH (UID 2 FLAGS (laptop))", "* 5 EXISTS", stored,
		}},
		{"NOOP", []string{idle}},
	})
	check(t, phone, []exchange{
		{"NOOP", []string{"* 2 FETCH (UID 2 FLAGS (laptop))", "* 5 EXISTS", idle}},
		{"UID FETCH 1:2 FLAGS", []string{"* 1 FETCH (UID 1 FLAGS (phone))", "* 2 FETCH (UID 2 FLAGS (laptop))", uidFetched}},
	})

	// Bob has a message with the same UID.
	mail.bob("SELECT INBOX")
	mail.bob(`UID STORE 1:* FLAGS (bob)`)
	check(t, phone, []exchange{{"NOOP", []string{idle}}})
	check(t, mail.bob, []exchange{{"UID FETCH 1:* FLAGS", []string{"* 1 FETCH (UID 1 FLAGS (bob))", uidFetched}}})
	mail.noProblems(t)
}

// TestStoreMany changes more messages than one step has.
func TestStoreMany(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	const count = 2*batchSize + 1
	const fill = `INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq, flags)
		SELECT user_id, id, 100 + n, sha256('x'), 100, now(), 1, '{}' FROM mailboxes, generate_series(1, $2::int) AS n WHERE user_id = $1 AND name = 'INBOX'`
	if _, err := mail.pool.Exec(t.Context(), fill, mail.aliceID, count); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := mail.pool.Exec(t.Context(), "UPDATE mailboxes SET next_uid = 5000 WHERE name = 'INBOX'"); err != nil {
		t.Fatalf("update: %v", err)
	}
	const address = "alice@example.com"
	laptop := talk(t, mail.address, address, mail.passwords[address])
	laptop("SELECT INBOX")
	mail.alice("SELECT INBOX")

	if got := mail.alice(`STORE 1:* +FLAGS (\Seen)`); len(got) != 4+count+1 || got[len(got)-1] != stored || got[0] != `* 1 FETCH (FLAGS (\Seen))` {
		t.Errorf("%d lines, the last is %q", len(got), got[len(got)-1])
	}
	check(t, mail.alice, []exchange{{"SEARCH UNSEEN", []string{"* SEARCH", searched}}})
	var modseq int
	if err := mail.pool.QueryRow(t.Context(), "SELECT highest_modseq FROM mailboxes WHERE user_id = $1 AND name = 'INBOX'", mail.aliceID).Scan(&modseq); err != nil || modseq != 1+3 {
		t.Errorf("highest_modseq = %d, %v, want 3 steps", modseq, err)
	}
	// Two were seen before.
	if got := laptop("NOOP"); len(got) != 2+count+1 || got[len(got)-1] != idle {
		t.Errorf("%d lines, the last is %q", len(got), got[len(got)-1])
	}
}

func TestStoreWithoutADatabase(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server, _ := startFake(t, listener, 5, endless{t, 5})
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	send("SELECT INBOX")
	if got := send(`STORE 1 FLAGS (secret)`); len(got) != 1 || !strings.HasPrefix(got[0], "a NO [UNAVAILABLE] ") {
		t.Errorf("STORE = %q, want UNAVAILABLE", got)
	}
	// The message can be read all the same.
	if got := send("FETCH 1 BODY[]"); !slices.Equal(got, []string{"* 1 FETCH (BODY[] {5}", "xxxxx)", fetched}) {
		t.Errorf("FETCH = %q", got)
	}
	logs := server.logs.String()
	if !strings.Contains(logs, `"command":"STORE"`) || !strings.Contains(logs, `"command":"FETCH"`) || strings.Contains(logs, "secret") {
		t.Errorf("log = %s", logs)
	}
}
