package imapserver

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

const (
	copied = "COPY completed"
	moved  = "a OK MOVE completed"
)

func TestCopy(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	mail.receive(t, "inb_1", "hello", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), mail.aliceID)
	if got := mail.alice("CAPABILITY")[0]; !strings.Contains(got, " UIDPLUS") || !strings.Contains(got, " MOVE") {
		t.Errorf("CAPABILITY = %q", got)
	}
	mail.alice("SELECT INBOX")
	mail.alice(`STORE 5 +FLAGS.SILENT (\Flagged work)`)
	// Alice has the UIDs 1, 2, 5, 8 and 9. Each other folder begins at 9.
	check(t, mail.alice, []exchange{
		{"COPY 1,3:4 Archive", []string{"a OK [COPYUID 77 1,5,8 9:11] " + copied}},
		{"UID COPY 9,99 Archive", []string{"a OK [COPYUID 77 9 12] " + copied}},
		{"UID COPY 99 Archive", []string{"a OK " + copied}},
		{"UID COPY $ Archive", []string{refused}},
		{"COPY 1 Nothing", []string{"a NO [TRYCREATE] No such mailbox"}},
		{"COPY 1 Secret", []string{"a NO [TRYCREATE] No such mailbox"}},
		// Into the same folder: the client hears of the copy at once.
		{"COPY 5 INBOX", []string{"* 6 EXISTS", "a OK [COPYUID 77 9 10] " + copied}},
		{"NOOP", []string{idle}},
	})
	// Also out of a folder that is read-only.
	mail.alice("EXAMINE Archive")
	check(t, mail.alice, []exchange{
		{"FETCH 1:* (UID FLAGS)", []string{
			`* 1 FETCH (UID 9 FLAGS (\Seen))`, `* 2 FETCH (UID 10 FLAGS (\Seen \Deleted))`, "* 3 FETCH (UID 11 FLAGS ())",
			`* 4 FETCH (UID 12 FLAGS (\Flagged work))`, fetched,
		}},
		{"FETCH 4 (INTERNALDATE RFC822.SIZE BODY[])", []string{
			`* 4 FETCH (INTERNALDATE " 2-Jan-2026 03:04:05 +0000" RFC822.SIZE 5 BODY[] {5}`, "hello)", fetched,
		}},
		{"COPY 4 Drafts", []string{"a OK [COPYUID 77 12 9] " + copied}},
		{"MOVE 4 Drafts", []string{"a NO [CANNOT] The mailbox was opened read-only"}},
	})
	if got := mail.blobs(t); len(got) != 1 {
		t.Errorf("files = %v, want one for all copies", got)
	}
	mail.noProblems(t)
}

func TestMove(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	laptop, archive := talkAsAlice(t, mail), talkAsAlice(t, mail)
	mail.alice("SELECT INBOX")
	laptop("SELECT INBOX")
	archive("SELECT Archive")
	// Alice has the UIDs 1, 2, 5 and 8.
	check(t, mail.alice, []exchange{
		{"MOVE 1,3 Archive", []string{"* OK [COPYUID 77 1,5 9:10] " + copied, "* 3 EXPUNGE", "* 1 EXPUNGE", moved}},
		{"FETCH 1:* UID", []string{"* 1 FETCH (UID 2)", "* 2 FETCH (UID 8)", fetched}},
		{"UID MOVE 5 Archive", []string{"a OK UID MOVE completed"}},
		{"MOVE 1 Nothing", []string{"a NO [TRYCREATE] No such mailbox"}},
		{"UID MOVE $ Archive", []string{refused}},
		{"NOOP", []string{idle}},
	})
	// Two other devices, one with each folder.
	check(t, laptop, []exchange{
		{"FETCH 1:2 UID", []string{"* 2 FETCH (UID 2)", fetched}},
		// The laptop still knows the UID 1, which is gone: nothing to move.
		{"MOVE 1 Trash", []string{"* 3 EXPUNGE", "* 1 EXPUNGE", moved}},
		{"MOVE 2 Trash", []string{"* OK [COPYUID 77 8 9] " + copied, "* 2 EXPUNGE", moved}},
	})
	check(t, archive, []exchange{
		{"NOOP", []string{"* 2 EXISTS", idle}},
		{"FETCH 1:* (UID FLAGS)", []string{`* 1 FETCH (UID 9 FLAGS (\Seen))`, `* 2 FETCH (UID 10 FLAGS (\Seen \Deleted))`, fetched}},
	})
	// Into the same folder: a new number at the end.
	check(t, mail.alice, []exchange{
		{"NOOP", []string{"* 2 EXPUNGE", idle}},
		{"MOVE 1 INBOX", []string{"* OK [COPYUID 77 2 9] " + copied, "* 1 EXPUNGE", "* 1 EXISTS", moved}},
		{"UID FETCH 1:* UID", []string{"* 1 FETCH (UID 9)", uidFetched}},
	})
	check(t, laptop, []exchange{{"NOOP", []string{"* 2 EXISTS", "* 1 EXPUNGE", idle}}})

	// Bob can only reach his own folders, which have the same names.
	mail.bob("SELECT INBOX")
	check(t, mail.bob, []exchange{
		{"UID MOVE 1:* Projects", []string{"a NO [TRYCREATE] No such mailbox"}},
		{"UID MOVE 1:* Archive", []string{"* OK [COPYUID 77 1 9] " + copied, "* 1 EXPUNGE", "a OK UID MOVE completed"}},
	})
	check(t, archive, []exchange{{"NOOP", []string{idle}}})
	mail.noProblems(t)
	if got := strings.Count(mail.logs.String(), `"msg":"imap messages transferred"`); got != 4 {
		t.Errorf("%d moves logged, want 4: %s", got, mail.logs)
	}
}

// TestMoveMany moves more messages than other commands change in one step: here
// it is all or nothing.
func TestMoveMany(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	const count = 2*batchSize + 1
	const fill = `INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq, flags)
		SELECT user_id, id, 100 + 2 * n, sha256('x'), 100, now(), 1, '{}' FROM mailboxes, generate_series(1, $2::int) AS n WHERE user_id = $1 AND name = 'INBOX'`
	if _, err := mail.pool.Exec(t.Context(), fill, mail.aliceID, count); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := mail.pool.Exec(t.Context(), "UPDATE mailboxes SET next_uid = 5000 WHERE name = 'INBOX'"); err != nil {
		t.Fatalf("update: %v", err)
	}
	mail.alice("SELECT INBOX")

	// Something is in the way of the last one.
	const block = `INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq)
		SELECT user_id, id, 9 + $2::int, sha256('x'), 100, now(), 1 FROM mailboxes WHERE user_id = $1 AND name = 'Trash'`
	if _, err := mail.pool.Exec(t.Context(), block, mail.aliceID, count+3); err != nil {
		t.Fatalf("insert: %v", err)
	}
	for _, command := range []string{"MOVE 1:* Trash", "COPY 1:* Trash"} {
		if got := mail.alice(command); len(got) != 1 || !strings.HasPrefix(got[0], "a NO [UNAVAILABLE] ") {
			t.Errorf("%s = %q, want UNAVAILABLE", command, got)
		}
	}
	check(t, mail.alice, []exchange{
		{"STATUS Trash (MESSAGES UIDNEXT)", []string{`* STATUS "Trash" (MESSAGES 1 UIDNEXT 9)`, "a OK STATUS completed"}},
		{"NOOP", []string{idle}},
	})

	got := mail.alice("MOVE 1:* Archive")
	if len(got) != 1+4+count+1 || got[1] != fmt.Sprintf("* %d EXPUNGE", 4+count) || got[len(got)-1] != moved {
		t.Fatalf("%d lines: %q ... %q", len(got), got[1], got[len(got)-1])
	}
	if want := fmt.Sprintf(",%d 9:%d] %s", 100+2*count, 9+4+count-1, copied); !strings.HasSuffix(got[0], want) {
		t.Errorf("COPYUID ends with %q, want %q", got[0][len(got[0])-60:], want)
	}
	check(t, mail.alice, []exchange{
		{"STATUS INBOX (MESSAGES)", []string{"* STATUS INBOX (MESSAGES 0)", "a OK STATUS completed"}},
		{"NOOP", []string{idle}},
	})
}

func TestCopyWithoutADatabase(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server, _ := startFake(t, listener, 1, nil)
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	send("SELECT INBOX")
	for _, command := range []string{"COPY", "MOVE"} {
		if got := send(command + " 1 INBOX"); len(got) != 1 || !strings.HasPrefix(got[0], "a NO [UNAVAILABLE] ") {
			t.Errorf("%s = %q, want UNAVAILABLE", command, got)
		}
		if logs := server.logs.String(); !strings.Contains(logs, `"command":"`+command+`"`) {
			t.Errorf("the failed %s was not logged: %s", command, logs)
		}
	}
	check(t, send, []exchange{{"NOOP", []string{idle}}})
}
