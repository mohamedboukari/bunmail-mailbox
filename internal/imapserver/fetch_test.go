package imapserver

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// receive delivers a message to users of the test server.
func (m *testMail) receive(t *testing.T, id, raw string, at time.Time, userIDs ...int64) {
	t.Helper()
	if stored, err := m.messages.Receive(t.Context(), id, at, []byte(raw), userIDs); err != nil || stored != len(userIDs) {
		t.Fatalf("receive %s: %d, %v", id, stored, err)
	}
}

// check sends commands and compares the whole answers.
func check(t *testing.T, send func(string) []string, tests []exchange) {
	t.Helper()
	for _, tt := range tests {
		if got := send(tt.command); !slices.Equal(got, tt.want) {
			t.Errorf("%s\n got %q\nwant %q", tt.command, got, tt.want)
		}
	}
}

type exchange struct {
	command string
	want    []string
}

const (
	fetched     = "a OK FETCH completed"
	searched    = "a OK SEARCH completed"
	uidFetched  = "a OK UID FETCH completed"
	uidSearched = "a OK UID SEARCH completed"
	corrupted   = "a NO [CORRUPTION] A message is damaged and cannot be read"
	refused     = "a NO [CANNOT] Not available yet"
)

func TestFetch(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	// Neither proper line ends nor text, which must all survive.
	mail.receive(t, "inb_1", "Subject: hi\n\r\nA\x00\xff\n.\r\nend", time.Date(2026, 12, 24, 23, 30, 0, 0, time.FixedZone("", -3600)), mail.aliceID)
	mail.receive(t, "inb_2", "B", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), mail.aliceID)
	mail.alice("SELECT INBOX")

	whole := []string{"Subject: hi\n", "", "A\x00\xff\n", ".", "end)"}
	check(t, mail.alice, []exchange{
		// Alice has the UIDs 1, 2, 5, 8, 9 and 10.
		{"FETCH 1:* UID", []string{
			"* 1 FETCH (UID 1)", "* 2 FETCH (UID 2)", "* 3 FETCH (UID 5)", "* 4 FETCH (UID 8)", "* 5 FETCH (UID 9)", "* 6 FETCH (UID 10)", fetched,
		}},
		{"FETCH 3 FLAGS", []string{`* 3 FETCH (FLAGS (\Seen \Deleted))`, fetched}},
		{"UID FETCH 5:8 FLAGS", []string{`* 3 FETCH (UID 5 FLAGS (\Seen \Deleted))`, "* 4 FETCH (UID 8 FLAGS ())", uidFetched}},
		{"FETCH 5 FAST", []string{`* 5 FETCH (FLAGS () INTERNALDATE "25-Dec-2026 00:30:00 +0000" RFC822.SIZE 24)`, fetched}},

		// The last message, also for a range that begins behind it.
		{"FETCH * UID", []string{"* 6 FETCH (UID 10)", fetched}},
		{"FETCH 50:* UID", []string{"* 6 FETCH (UID 10)", fetched}},
		{"FETCH *:6 UID", []string{"* 6 FETCH (UID 10)", fetched}},
		{"UID FETCH 50:* UID", []string{"* 6 FETCH (UID 10)", uidFetched}},
		{"FETCH 6:5,5,5:6 UID", []string{"* 5 FETCH (UID 9)", "* 6 FETCH (UID 10)", fetched}},
		{"FETCH 7:4294967295 UID", []string{fetched}},
		{"UID FETCH 3:4,6,7 UID", []string{uidFetched}},

		{"FETCH 5 BODY.PEEK[]", append(append([]string{"* 5 FETCH (BODY[] {24}"}, whole...), fetched)},
		{"UID FETCH 9 RFC822", append(append([]string{"* 5 FETCH (UID 9 RFC822 {24}"}, whole...), uidFetched)},
		{"FETCH 5 (UID BODY[]<13.6> BODY[]<22.100>)", []string{
			"* 5 FETCH (UID 9 BODY[]<13> {6}", "\n", "A\x00\xff\n", ". BODY[]<22> {2}", "nd)", fetched,
		}},
		{"FETCH 6 BODY[]<1.10>", []string{"* 6 FETCH (BODY[]<1> {0}", ")", fetched}},
		{"FETCH 6 BODY[]<9223372036854775807.9223372036854775807>", []string{"* 6 FETCH (BODY[]<9223372036854775807> {0}", ")", fetched}},
		{"FETCH 6 BODY[]<0.9223372036854775807>", []string{"* 6 FETCH (BODY[]<0> {1}", "B)", fetched}},

		// Reading does not mark as read before #10.
		{"FETCH 5:6 FLAGS", []string{"* 5 FETCH (FLAGS ())", "* 6 FETCH (FLAGS ())", fetched}},

		// The first four have no file. The others arrive all the same.
		{"FETCH 4:6 (UID BODY[]<0.1>)", []string{"* 5 FETCH (UID 9 BODY[]<0> {1}", "S)", "* 6 FETCH (UID 10 BODY[]<0> {1}", "B)", corrupted}},

		{"FETCH 6 ENVELOPE", []string{refused}},
		{"FETCH 6 ALL", []string{refused}},
		{"FETCH 6 BODYSTRUCTURE", []string{refused}},
		{"FETCH 6 BODY", []string{refused}},
		{"FETCH 6 (UID BODY[HEADER])", []string{refused}},
		{"FETCH 6 (UID BODY[1])", []string{refused}},
		{"FETCH 6 BINARY[1]", []string{refused}},
		{"FETCH 6 BINARY.SIZE[1]", []string{refused}},
		{"UID FETCH $ UID", []string{refused}},
	})

	if got := strings.Count(mail.logs.String(), `"level":"ERROR"`); got != 1 {
		t.Errorf("%d errors logged, want only the damaged message: %s", got, mail.logs)
	}
	if logs := mail.logs.String(); !strings.Contains(logs, `"msg":"imap message is damaged"`) || !strings.Contains(logs, `"uid":8`) {
		t.Errorf("the damaged message was not logged: %s", mail.logs)
	}
}

func TestNewMail(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	noop := "a OK NOOP completed"
	mail.receive(t, "inb_1", "to bob", time.Now(), mail.bobID)
	check(t, mail.alice, []exchange{{"NOOP", []string{noop}}})
	mail.alice("SELECT INBOX")
	check(t, mail.alice, []exchange{{"NOOP", []string{noop}}})

	mail.receive(t, "inb_2", "one", time.Now(), mail.aliceID)
	mail.receive(t, "inb_3", "two", time.Now(), mail.aliceID)
	check(t, mail.alice, []exchange{
		// The numbers only change after the command.
		{"FETCH * UID", []string{"* 4 FETCH (UID 8)", "* 6 EXISTS", fetched}},
		{"FETCH 5:* UID", []string{"* 5 FETCH (UID 9)", "* 6 FETCH (UID 10)", fetched}},
		{"NOOP", []string{noop}},
	})

	// A message that is gone keeps its number until #10.
	if _, err := mail.pool.Exec(t.Context(), "DELETE FROM messages WHERE uid = 2"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	check(t, mail.alice, []exchange{
		{"FETCH 1:3 UID", []string{"* 1 FETCH (UID 1)", "* 3 FETCH (UID 5)", fetched}},
		{"UID SEARCH FLAGGED", []string{"* SEARCH", uidSearched}},
		{"SEARCH DELETED", []string{"* SEARCH 3", searched}},
		{"CLOSE", []string{"a OK CLOSE completed"}},
	})
}

// TestBetweenUsers reads what only the other user has, with every number that
// Bob could guess.
func TestBetweenUsers(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	mail.receive(t, "inb_1", "for alice", time.Now(), mail.aliceID)
	mail.bob("SELECT INBOX")
	check(t, mail.bob, []exchange{
		{"UID FETCH 1:4294967295 UID", []string{"* 1 FETCH (UID 1)", uidFetched}},
		{"FETCH 1:4294967295 UID", []string{"* 1 FETCH (UID 1)", fetched}},
		{"UID SEARCH ALL", []string{"* SEARCH 1", uidSearched}},
		{"UID FETCH 9 BODY[]", []string{uidFetched}},
	})
}

// TestFetchLarge has more messages than one batch, and one of 5 MB.
func TestFetchLarge(t *testing.T) {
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
	raw := bytes.Repeat([]byte("0123456789abcde\n"), 5<<16)
	mail.receive(t, "inb_1", string(raw), time.Now(), mail.aliceID)

	mail.alice("SELECT INBOX")
	got := mail.alice("FETCH 1:* FLAGS")
	if len(got) != 4+count+1+1 || got[len(got)-1] != fetched {
		t.Fatalf("%d lines, the last is %q", len(got), got[len(got)-1])
	}
	for i, line := range got[:len(got)-1] {
		if !strings.HasPrefix(line, "* "+strconv.Itoa(i+1)+" FETCH ") {
			t.Fatalf("line %d = %q", i+1, line)
		}
	}
	check(t, mail.alice, []exchange{
		{"UID SEARCH UNDELETED LARGER 100", []string{"* SEARCH 5000", uidSearched}},
		{"SEARCH RETURN (MIN MAX COUNT) UNSEEN", []string{`* ESEARCH (TAG "a") MIN 2 MAX 2006 COUNT 2004`, searched}},
	})

	client := dial(t, mail.address)
	if err := client.Login("alice@example.com", mail.passwords["alice@example.com"]).Wait(); err != nil {
		t.Fatalf("log in: %v", err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("select: %v", err)
	}
	section := &imap.FetchItemBodySection{}
	answer, err := client.Fetch(imap.UIDSetNum(5000), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil || len(answer) != 1 || !bytes.Equal(answer[0].FindBodySection(section), raw) {
		t.Errorf("the large message changed (%d answers, %v)", len(answer), err)
	}
	mail.noProblems(t)
}

// endless is a message of any size that is never in memory.
type endless struct {
	t *testing.T
	// size is where it ends, whatever the database says.
	size int64
}

func (e endless) ReadAt(p []byte, offset int64) (int, error) {
	if len(p) > 1<<16 {
		e.t.Errorf("read %d bytes at once", len(p))
	}
	if offset >= e.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), e.size-offset))
	for i := range p[:n] {
		p[i] = 'x'
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (endless) Close() error { return nil }

// startFake serves one message that is said to have a size.
func startFake(t *testing.T, listener net.Listener, size int64, raw messages.Raw) (*testServer, *fakeMessages) {
	t.Helper()
	stored := &fakeMessages{message: messages.Message{UID: 1, Size: size}, raw: raw}
	folders := &fakeFolders{inbox: mailboxes.Status{ID: 1, Messages: 1, UIDNext: 2, UIDValidity: 1}}
	return startWith(t, Services{Accounts: &fakeAccounts{}, Folders: folders, Messages: stored}, listener, 2), stored
}

// fetchSlowly downloads the message and waits before each 64 KB. It returns how
// much of it arrived.
func fetchSlowly(t *testing.T, listener *pipeListener, wait time.Duration) (int64, error) {
	t.Helper()
	conn := tls.Client(listener.dial(), testTLS)
	defer conn.Close()
	from := bufio.NewReader(conn)
	from.ReadString('\n')
	for _, command := range []string{"LOGIN " + testAddress + " " + testPassword, "SELECT INBOX"} {
		io.WriteString(conn, "a "+command+"\r\n")
		for line := ""; !strings.HasPrefix(line, "a "); {
			var err error
			if line, err = from.ReadString('\n'); err != nil {
				t.Fatalf("%s: %v", command, err)
			}
		}
	}
	io.WriteString(conn, "a FETCH 1 BODY[]\r\n")
	line, err := from.ReadString('\n')
	if err != nil {
		return 0, err
	}
	var size int64
	if _, err := fmt.Sscanf(line, "* 1 FETCH (BODY[] {%d}", &size); err != nil {
		t.Fatalf("FETCH = %q", line)
	}
	var got int64
	for got < size {
		time.Sleep(wait)
		n, err := io.CopyN(io.Discard, from, min(1<<16, size-got))
		got += n
		if err != nil {
			return got, err
		}
	}
	rest, err := from.ReadString('\n')
	if rest != ")\r\n" {
		t.Errorf("after the message: %q", rest)
	}
	return got, err
}

func TestSlowDownload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const size = 2 << 20
		listener := newPipeListener()
		server, _ := startFake(t, listener, size, endless{t, size})

		// Slow all the time: half an hour in total.
		begin := time.Now()
		if got, err := fetchSlowly(t, listener, stallTimeout-time.Second); got != size || err != nil {
			t.Errorf("got %d bytes, %v", got, err)
		}
		if took := time.Since(begin); took < 25*time.Minute {
			t.Errorf("took only %v", took)
		}
		// Not reading at all: the server gives up.
		if got, err := fetchSlowly(t, listener, stallTimeout+time.Second); got == size || err == nil {
			t.Errorf("got %d bytes, %v, want the connection closed", got, err)
		}
		synctest.Wait()
		server.noProblems(t)
		server.stopped(t)
	})
}

// TestMessageCutShort loses the end of a file while it is being sent. The
// client must not take an error message for the rest of the mail.
func TestMessageCutShort(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server, _ := startFake(t, listener, 1<<20, endless{t, 100_000})
		if got, err := fetchSlowly(t, listener, 0); got > 100_000 || err == nil {
			t.Errorf("got %d bytes, %v, want at most those in the file", got, err)
		}
		synctest.Wait()
		if logs := server.logs.String(); !strings.Contains(logs, `"level":"ERROR","msg":"imap message cut short, connection closed"`) || strings.Count(logs, `"level":"ERROR"`) != 1 {
			t.Errorf("log = %s", logs)
		}
		server.stopped(t)
	})
}

// TestMailDuringSelect has a message that arrives after the numbers of the
// folder were read. It must not be counted with a UIDNEXT that is too low.
func TestMailDuringSelect(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	folders := &fakeFolders{inbox: mailboxes.Status{ID: 1, UIDNext: 1, UIDValidity: 1}}
	startWith(t, Services{Accounts: &fakeAccounts{}, Folders: folders, Messages: &fakeMessages{}}, listener, 1)
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	if got := send("SELECT INBOX"); got[0] != "* 0 EXISTS" || !slices.Contains(got, "* OK [UIDNEXT 1] Predicted next UID") {
		t.Errorf("SELECT = %q", got)
	}
	check(t, send, []exchange{{"NOOP", []string{"* 1 EXISTS", "a OK NOOP completed"}}})
}

func TestMessagesWithoutADatabase(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	const unavailable = "a NO [UNAVAILABLE] "
	server, stored := startFake(t, listener, 1, nil)
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	send("SELECT INBOX")
	if got := send("FETCH 1 BODY[]"); len(got) != 1 || !strings.HasPrefix(got[0], unavailable) {
		t.Errorf("FETCH without a disk = %q", got)
	}

	stored.set(func(f *fakeMessages) { f.down = errors.New("database is down") })
	for _, command := range []string{"FETCH 1 FLAGS", "SEARCH SEEN"} {
		if got := send(command); len(got) != 1 || !strings.HasPrefix(got[0], unavailable) {
			t.Errorf("%s = %q, want UNAVAILABLE", command, got)
		}
	}
	// The command worked, only the look for new mail did not.
	if got := send("NOOP"); !slices.Equal(got, []string{"a OK NOOP completed"}) {
		t.Errorf("NOOP = %q", got)
	}
	if !strings.Contains(server.logs.String(), `"command":"look for new mail"`) {
		t.Errorf("the failed look for new mail was not logged: %s", server.logs)
	}
	if got := send("SELECT INBOX"); !strings.HasPrefix(got[len(got)-1], unavailable) {
		t.Errorf("SELECT = %q", got)
	}
	if got := send("FETCH 1 UID"); !strings.HasPrefix(got[0], "a BAD") {
		t.Errorf("FETCH after the failed SELECT = %q", got)
	}
}
