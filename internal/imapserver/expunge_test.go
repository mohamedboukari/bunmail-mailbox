package imapserver

import (
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

const (
	expunged    = "a OK EXPUNGE completed"
	uidExpunged = "a OK UID EXPUNGE completed"
	closed      = "a OK CLOSE completed"
)

func TestExpunge(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	for _, id := range []string{"inb_1", "inb_2", "inb_3"} {
		mail.receive(t, id, "x", time.Now(), mail.aliceID)
	}
	mail.alice("SELECT INBOX")
	// Alice has the UIDs 1, 2, 5 (deleted), 8, 9, 10 and 11.
	check(t, mail.alice, []exchange{
		{`STORE 1:2,6 +FLAGS.SILENT (\Deleted)`, []string{stored}},
		{"UID EXPUNGE 8:9,99", []string{uidExpunged}},
		{"UID EXPUNGE $", []string{refused}},
		{"UID EXPUNGE 5:10", []string{"* 6 EXPUNGE", "* 3 EXPUNGE", uidExpunged}},
		{"UID FETCH 1:* FLAGS", []string{
			`* 1 FETCH (UID 1 FLAGS (\Seen \Deleted))`, `* 2 FETCH (UID 2 FLAGS (\Deleted))`,
			"* 3 FETCH (UID 8 FLAGS ())", "* 4 FETCH (UID 9 FLAGS ())", "* 5 FETCH (UID 11 FLAGS ())", uidFetched,
		}},
		{"EXPUNGE", []string{"* 2 EXPUNGE", "* 1 EXPUNGE", expunged}},
		{"EXPUNGE", []string{expunged}},
		{"NOOP", []string{idle}},
		{"FETCH 1:* UID", []string{"* 1 FETCH (UID 8)", "* 2 FETCH (UID 9)", "* 3 FETCH (UID 11)", fetched}},

		// CLOSE removes them too, without a word.
		{`STORE 2 +FLAGS.SILENT (\Deleted)`, []string{stored}},
		{"CLOSE", []string{closed}},
		{"STATUS INBOX (MESSAGES UIDNEXT)", []string{"* STATUS INBOX (MESSAGES 2 UIDNEXT 12)", "a OK STATUS completed"}},
	})

	// Every other way to leave a folder keeps them.
	mail.alice("SELECT INBOX")
	mail.alice(`STORE 1 +FLAGS.SILENT (\Deleted)`)
	for _, command := range []string{"UNSELECT", "SELECT INBOX", "EXAMINE INBOX", "CLOSE", "EXAMINE INBOX"} {
		mail.alice(command)
	}
	const readOnly = "a NO [CANNOT] The mailbox was opened read-only"
	check(t, mail.alice, []exchange{
		{"EXPUNGE", []string{readOnly}},
		{"UID EXPUNGE 1:*", []string{readOnly}},
		{"FETCH 1:* UID", []string{"* 1 FETCH (UID 8)", "* 2 FETCH (UID 11)", fetched}},
	})
	mail.noProblems(t)

	// What is final leaves a trace, for each step that removed something.
	if got := strings.Count(mail.logs.String(), `"msg":"imap messages removed"`); got != 3 {
		t.Errorf("%d removals logged, want 3: %s", got, mail.logs)
	}
}

// TestExpungeOnAnotherDevice has a phone that removes messages while a laptop
// has the same folder open.
func TestExpungeOnAnotherDevice(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	const address = "alice@example.com"
	phone, laptop := mail.alice, talk(t, mail.address, address, mail.passwords[address])
	phone("SELECT INBOX")
	laptop("SELECT INBOX")

	// The phone removes the UIDs 2 and 5, and a new message arrives.
	phone(`STORE 2 +FLAGS.SILENT (\Deleted)`)
	check(t, phone, []exchange{{"EXPUNGE", []string{"* 3 EXPUNGE", "* 2 EXPUNGE", expunged}}})
	mail.receive(t, "inb_1", "x", time.Now(), mail.aliceID)
	check(t, laptop, []exchange{
		// The numbers must not change after these commands.
		{"FETCH 1:3 UID", []string{"* 1 FETCH (UID 1)", "* 5 EXISTS", fetched}},
		{"FETCH 4:5 UID", []string{"* 4 FETCH (UID 8)", "* 5 FETCH (UID 9)", fetched}},
		{`STORE 2:4 FLAGS (laptop)`, []string{"* 4 FETCH (FLAGS (laptop))", stored}},
		{"SEARCH UNSEEN", []string{"* SEARCH 4 5", searched}},
		{"UID SEARCH UNSEEN", []string{"* SEARCH 8 9", "* 3 EXPUNGE", "* 2 EXPUNGE", uidSearched}},
		{"FETCH 1:* UID", []string{"* 1 FETCH (UID 1)", "* 2 FETCH (UID 8)", "* 3 FETCH (UID 9)", fetched}},
		{"NOOP", []string{idle}},
	})
	check(t, phone, []exchange{{"NOOP", []string{"* 2 FETCH (UID 8 FLAGS (laptop))", "* 3 EXISTS", idle}}})

	// Both remove something before they hear of the other.
	phone(`STORE 1 +FLAGS.SILENT (\Deleted)`)
	laptop(`STORE 3 +FLAGS.SILENT (\Deleted)`)
	check(t, phone, []exchange{{"UID EXPUNGE 1", []string{"* 1 EXPUNGE", `* 2 FETCH (UID 9 FLAGS (\Deleted))`, uidExpunged}}})
	check(t, laptop, []exchange{{"EXPUNGE", []string{"* 3 EXPUNGE", "* 1 EXPUNGE", expunged}}})
	check(t, phone, []exchange{
		{"NOOP", []string{"* 2 EXPUNGE", idle}},
		{"NOOP", []string{idle}},
	})

	// A message that is marked on the laptop but new to the phone stays there
	// until the phone has heard of it.
	mail.receive(t, "inb_2", "x", time.Now(), mail.aliceID)
	laptop("NOOP")
	laptop(`UID STORE 10 +FLAGS.SILENT (\Deleted)`)
	check(t, phone, []exchange{
		{"EXPUNGE", []string{"* 2 EXISTS", expunged}},
		{"EXPUNGE", []string{"* 2 EXPUNGE", expunged}},
	})
	check(t, laptop, []exchange{{"FETCH 2 UID", []string{fetched}}, {"NOOP", []string{"* 2 EXPUNGE", idle}}})

	// Bob has a message with the UID 1, and is told of nothing.
	mail.bob("SELECT INBOX")
	check(t, mail.bob, []exchange{{"FETCH 1:* UID", []string{"* 1 FETCH (UID 1)", fetched}}})
	mail.noProblems(t)
}

// TestExpungeMany removes more messages than one step has.
func TestExpungeMany(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	const count = 2*batchSize + 1
	const fill = `INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq, flags)
		SELECT user_id, id, 100 + n, sha256('x'), 100, now(), 1, '{"\\Deleted"}' FROM mailboxes, generate_series(1, $2::int) AS n WHERE user_id = $1 AND name = 'INBOX'`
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

	// With the UID 5, which was marked before.
	got := mail.alice("EXPUNGE")
	if len(got) != 1+count+1 || got[len(got)-1] != expunged {
		t.Errorf("%d lines, the last is %q", len(got), got[len(got)-1])
	}
	left := []exchange{{"FETCH 1:* UID", []string{"* 1 FETCH (UID 1)", "* 2 FETCH (UID 2)", "* 3 FETCH (UID 8)", fetched}}}
	check(t, mail.alice, left)
	if got := laptop("NOOP"); len(got) != 1+count+1 || got[0] != "* "+strconv.Itoa(4+count)+" EXPUNGE" {
		t.Errorf("%d lines, the first is %q", len(got), got[0])
	}
	check(t, laptop, left)
	var modseq int
	if err := mail.pool.QueryRow(t.Context(), "SELECT highest_modseq FROM mailboxes WHERE user_id = $1 AND name = 'INBOX'", mail.aliceID).Scan(&modseq); err != nil || modseq != 1+3 {
		t.Errorf("highest_modseq = %d, %v, want 3 steps", modseq, err)
	}
	mail.noProblems(t)
}

// device is a client that believes what it is told, as mail apps do.
type device struct {
	t    *testing.T
	name string
	send func(string) []string
	// uids has the UID of each message number, or 0 when it is not known yet.
	uids []int
}

// do sends a command and follows the answer. A message number that means another
// message than before is an error.
func (d *device) do(command string) {
	for _, line := range d.send(command) {
		var number, uid int
		var kind string
		if n, _ := fmt.Sscanf(line, "* %d %s", &number, &kind); n != 2 {
			if !strings.HasPrefix(line, "* SEARCH") && !strings.HasPrefix(line, "* OK") && !strings.HasPrefix(line, "* FLAGS") && !strings.HasPrefix(line, "a OK") {
				d.t.Errorf("%s: %s: %q", d.name, command, line)
			}
			continue
		}
		switch {
		case kind == "RECENT":
		case kind == "EXISTS" && number >= len(d.uids):
			d.uids = append(d.uids, make([]int, number-len(d.uids))...)
		case number < 1 || number > len(d.uids):
			d.t.Errorf("%s: %s: %q with %d messages", d.name, command, line, len(d.uids))
		case kind == "EXPUNGE":
			d.uids = slices.Delete(d.uids, number-1, number)
		default:
			if n, _ := fmt.Sscanf(line, "* %d FETCH (UID %d", &number, &uid); n == 2 {
				if known := d.uids[number-1]; known != 0 && known != uid {
					d.t.Errorf("%s: %s: %q, but this was UID %d", d.name, command, line, known)
				}
				d.uids[number-1] = uid
			}
		}
	}
}

// TestManyDevices has devices that all change the same folder at once, while
// mail arrives. No number may ever mean another message than a device believes,
// and in the end all of them must know what is there.
func TestManyDevices(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	const address, arriving = "alice@example.com", 60
	for i := range 40 {
		mail.receive(t, fmt.Sprintf("old_%d", i), "x", time.Now(), mail.aliceID)
	}
	devices := make([]*device, 4)
	for i := range devices {
		devices[i] = &device{t: t, name: fmt.Sprintf("device %d", i), send: talk(t, mail.address, address, mail.passwords[address])}
		devices[i].do("SELECT INBOX")
		devices[i].do("FETCH 1:* UID")
	}

	var busy sync.WaitGroup
	for i, d := range devices {
		random := rand.New(rand.NewPCG(uint64(i), 0))
		busy.Go(func() {
			for range 150 {
				// Only even UIDs are ever marked, and always by their number.
				number := random.IntN(len(d.uids)) + 1
				uid := d.uids[number-1]
				even := uid != 0 && uid%2 == 0
				switch choice := random.IntN(10); {
				case choice < 3 && even:
					d.do(fmt.Sprintf(`STORE %d +FLAGS (\Deleted)`, number))
				case choice == 3 && even:
					d.do(fmt.Sprintf(`STORE %d -FLAGS.SILENT (\Deleted)`, number))
				case choice == 4:
					d.do("EXPUNGE")
				case choice == 5 && uid != 0:
					d.do(fmt.Sprintf("UID EXPUNGE %d:*", uid))
				case choice == 6:
					d.do("UID FETCH 1:* FLAGS")
				case choice == 7:
					d.do("SEARCH DELETED")
				case choice == 8:
					d.do("NOOP")
				case choice == 9 && even:
					d.do(fmt.Sprintf("MOVE %d Archive", number))
				default:
					d.do("FETCH 1:* UID")
				}
			}
		})
	}
	busy.Go(func() {
		for i := range arriving {
			if _, err := mail.messages.Receive(t.Context(), &messages.Incoming{
				InboundID: fmt.Sprintf("new_%d", i), ReceivedAt: time.Now(), Raw: []byte("x"), UserIDs: []int64{mail.aliceID},
			}); err != nil {
				t.Errorf("receive: %v", err)
			}
		}
	})
	busy.Wait()

	// No message was moved twice.
	var archived, different int
	const archive = `SELECT count(*), count(DISTINCT m.bunmail_inbound_id) FROM messages m JOIN mailboxes b ON b.id = m.mailbox_id WHERE b.user_id = $1 AND b.name = 'Archive'`
	if err := mail.pool.QueryRow(t.Context(), archive, mail.aliceID).Scan(&archived, &different); err != nil || archived == 0 || archived > different+1 {
		t.Errorf("%d messages in the archive, %d different ones, %v", archived, different, err)
	}
	var stored []int
	const query = `SELECT array_agg(m.uid ORDER BY m.uid) FROM messages m JOIN mailboxes b ON b.id = m.mailbox_id WHERE b.user_id = $1 AND b.name = 'INBOX'`
	if err := mail.pool.QueryRow(t.Context(), query, mail.aliceID).Scan(&stored); err != nil {
		t.Fatalf("read the folder: %v", err)
	}
	for _, d := range devices {
		d.do("NOOP")
		d.do("FETCH 1:* UID")
		if !slices.Equal(d.uids, stored) {
			t.Errorf("%s knows %v, but there are %v", d.name, d.uids, stored)
		}
	}
	// The UID 1 was there before, and 5 was marked already. The others have the
	// UIDs from 9 on.
	odd := 0
	for _, uid := range stored {
		odd += uid % 2
	}
	if want := 1 + (40+arriving)/2; odd != want {
		t.Errorf("%d messages with odd UIDs, want %d: nobody marked one", odd, want)
	}
	if even := len(stored) - odd; even > 40 {
		t.Errorf("%d of 52 messages with even UIDs are left, so the devices hardly removed any", even)
	}
	mail.noProblems(t)
}

func TestExpungeWithoutADatabase(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server, messages := startFake(t, listener, 5, endless{t, 5})
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	send("SELECT INBOX")
	later := func(command string) {
		t.Helper()
		if got := send(command); len(got) != 1 || !strings.HasPrefix(got[0], "a NO [UNAVAILABLE] ") {
			t.Errorf("%s = %q, want UNAVAILABLE", command, got)
		}
	}
	// The message is marked, and cannot be removed. The folder stays open.
	later("EXPUNGE")
	later("CLOSE")
	check(t, send, []exchange{{"NOOP", []string{idle}}})
	messages.set(func(f *fakeMessages) { f.listDown = true })
	later("EXPUNGE")

	// The list is only read when a message is gone, and again when that failed.
	messages.set(func(f *fakeMessages) { f.flagged = true })
	check(t, send, []exchange{{"NOOP", []string{"* 1 FETCH (UID 1 FLAGS ())", idle}}, {"NOOP", []string{idle}}})
	messages.set(func(f *fakeMessages) { f.gone = true })
	check(t, send, []exchange{{"NOOP", []string{idle}}})
	messages.set(func(f *fakeMessages) { f.listDown = false })
	check(t, send, []exchange{{"NOOP", []string{"* 1 EXPUNGE", idle}}})
	messages.set(func(f *fakeMessages) { f.listDown = true })
	check(t, send, []exchange{{"NOOP", []string{idle}}})
	if logs := server.logs.String(); strings.Count(logs, `"command":"EXPUNGE"`) != 3 || strings.Count(logs, `"command":"look for removed messages"`) != 1 {
		t.Errorf("log = %s", logs)
	}
}
