package imapserver

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	ready   = "+ Ready for literal data"
	append9 = "a OK [APPENDUID 77 9] APPEND completed"
)

// upload is an APPEND with the message behind it.
func upload(arguments, raw string) string {
	return fmt.Sprintf("APPEND %s {%d}\r\n%s", arguments, len(raw), raw)
}

// blobs returns the files of the stored messages, and those half written.
func (m *testMail) blobs(t *testing.T) (list []string) {
	t.Helper()
	err := filepath.WalkDir(m.files, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			list = append(list, path)
		}
		return err
	})
	if err != nil {
		t.Fatalf("list files: %v", err)
	}
	return list
}

func TestAppend(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	// Neither proper line ends nor text, which must all survive.
	const raw = "Subject: hi\n\r\nA\x00\xff\n.\r\nend"
	check(t, mail.alice, []exchange{
		{upload(`Sent (\Seen $Forwarded) "24-Dec-2026 23:30:00 -0100"`, raw), []string{ready, append9}},
		{"STATUS Sent (MESSAGES UNSEEN)", []string{`* STATUS "Sent" (MESSAGES 1 UNSEEN 0)`, "a OK STATUS completed"}},
	})
	mail.alice("SELECT Sent")
	check(t, mail.alice, []exchange{
		{"FETCH 1 (FLAGS INTERNALDATE RFC822.SIZE BODY.PEEK[])", []string{
			`* 1 FETCH (FLAGS (\Seen $Forwarded) INTERNALDATE "25-Dec-2026 00:30:00 +0000" RFC822.SIZE 24 BODY[] {24}`,
			"Subject: hi\n", "", "A\x00\xff\n", ".", "end)", fetched,
		}},

		// The folder that is open: the client hears of its own message at once.
		{upload("Sent", raw), []string{ready, "* 2 EXISTS", "a OK [APPENDUID 77 10] APPEND completed"}},
		{"NOOP", []string{idle}},
		// Another folder, with a small message that does not wait for the server.
		{"APPEND Drafts (\\Draft) {3+}\r\na\r\n", []string{"a OK [APPENDUID 77 9] APPEND completed"}},
		{upload("Sent ()", ""), []string{ready, "* 3 EXISTS", "a OK [APPENDUID 77 11] APPEND completed"}},
		{"FETCH 3 (FLAGS RFC822.SIZE BODY.PEEK[])", []string{"* 3 FETCH (FLAGS () RFC822.SIZE 0 BODY[] {0}", ")", fetched}},

		// A label that cannot be stored does not cost the message.
		{upload(`Sent (\seen \Recent work `+strings.Repeat("x", 65)+` WORK \Flagged)`, raw), []string{ready, "* 4 EXISTS", "a OK [APPENDUID 77 12] APPEND completed"}},
		{"FETCH 4 FLAGS", []string{`* 4 FETCH (FLAGS (\Seen work \Flagged))`, fetched}},

		// The connection goes on after a refusal.
		{upload("Nothing", raw), []string{ready, "a NO [TRYCREATE] No such mailbox"}},
		{upload("Secret", raw), []string{ready, "a NO [TRYCREATE] No such mailbox"}},
		{"NOOP", []string{idle}},
	})
	// Without a date it arrives now.
	var age time.Duration
	if err := mail.pool.QueryRow(t.Context(), "SELECT now() - internal_date FROM messages WHERE uid = 10").Scan(&age); err != nil || age < 0 || age > time.Minute {
		t.Errorf("the message is %v old, %v", age, err)
	}

	// Bob has folders with the same names, and nothing in them.
	check(t, mail.bob, []exchange{
		{"STATUS Sent (MESSAGES UIDNEXT)", []string{`* STATUS "Sent" (MESSAGES 0 UIDNEXT 9)`, "a OK STATUS completed"}},
		{upload("Projects", raw), []string{ready, "a NO [TRYCREATE] No such mailbox"}},
		{upload("Sent", raw), []string{ready, append9}},
	})
	// The same bytes are one file, also for two users.
	if got := mail.blobs(t); len(got) != 3 {
		t.Errorf("files = %v, want 3", got)
	}
	mail.noProblems(t)
	if logs := mail.logs.String(); strings.Count(logs, `"msg":"imap message stored"`) != 6 || strings.Contains(logs, "work") {
		t.Errorf("log = %s", logs)
	}
}

func TestAppendLimit(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	if got := mail.alice("CAPABILITY")[0]; !strings.Contains(got, " APPENDLIMIT=37748736") {
		t.Errorf("CAPABILITY = %q", got)
	}
	// The largest one that is allowed, and what is after it is a command again.
	raw := strings.Repeat("0123456789abcde\n", maxUploadSize/16)
	check(t, mail.alice, []exchange{
		{upload("Sent", raw), []string{ready, append9}},
		{"NOOP", []string{idle}},
	})
	var size int64
	if err := mail.pool.QueryRow(t.Context(), "SELECT size FROM messages WHERE size > 100").Scan(&size); err != nil || size != maxUploadSize {
		t.Errorf("stored %d bytes, %v", size, err)
	}
	// One more byte is refused before it is sent.
	const tooBig = "a NO [TOOBIG] Literals are limited to 37748736 bytes for this command"
	check(t, mail.alice, []exchange{{"APPEND Sent {37748737}", []string{tooBig}}})

	// A client that sends it all the same is cut off. Its message must not be
	// taken for commands.
	conn, err := tls.Dial("tcp", mail.address, testTLS)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	io.WriteString(conn, "a LOGIN alice@example.com "+mail.passwords["alice@example.com"]+"\r\n")
	io.WriteString(conn, "b APPEND Sent {37748737+}\r\nc APPEND Drafts {1+}\r\nx\r\n")
	answer, _ := io.ReadAll(conn)
	if got := string(answer); !strings.Contains(got, "b NO [TOOBIG]") || strings.Contains(got, "\nc ") {
		t.Errorf("answer = %q", got)
	}
	check(t, talkAsAlice(t, mail), []exchange{{"STATUS Drafts (MESSAGES)", []string{`* STATUS "Drafts" (MESSAGES 0)`, "a OK STATUS completed"}}})
}

func talkAsAlice(t *testing.T, mail *testMail) func(string) []string {
	t.Helper()
	const address = "alice@example.com"
	return talk(t, mail.address, address, mail.passwords[address])
}

// TestAppendCutShort loses the connection in the middle of a message. Half a
// message must never look like a whole one.
func TestAppendCutShort(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	conn, err := tls.Dial("tcp", mail.address, testTLS)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	io.WriteString(conn, "a LOGIN alice@example.com "+mail.passwords["alice@example.com"]+"\r\n")
	io.WriteString(conn, "b APPEND Sent {100000}\r\n"+strings.Repeat("x", 50_000))
	for from := bufio.NewReader(conn); ; {
		line, err := from.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if line == ready+"\r\n" {
			break
		}
	}
	conn.Close()

	for range 100 {
		if strings.Contains(mail.logs.String(), `"msg":"imap session closed"`) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	check(t, mail.alice, []exchange{{"STATUS Sent (MESSAGES UIDNEXT)", []string{`* STATUS "Sent" (MESSAGES 0 UIDNEXT 9)`, "a OK STATUS completed"}}})
	if got := mail.blobs(t); len(got) != 0 {
		t.Errorf("files = %v, want none", got)
	}
	mail.noProblems(t)
}

// uploadSlowly sends a message in pieces of 64 KB and waits before each. It
// returns the answer.
func uploadSlowly(t *testing.T, listener *pipeListener, size int, wait time.Duration) (string, error) {
	t.Helper()
	conn := tls.Client(listener.dial(), testTLS)
	defer conn.Close()
	from := bufio.NewReader(conn)
	from.ReadString('\n')
	for _, command := range []string{"a LOGIN " + testAddress + " " + testPassword, fmt.Sprintf("b APPEND INBOX {%d}", size)} {
		io.WriteString(conn, command+"\r\n")
		for line := ""; !strings.HasPrefix(line, "a ") && !strings.HasPrefix(line, "+ "); {
			var err error
			if line, err = from.ReadString('\n'); err != nil {
				t.Fatalf("%s: %v", command, err)
			}
		}
	}
	for sent := 0; sent < size; sent += 1 << 16 {
		time.Sleep(wait)
		if _, err := conn.Write(make([]byte, 1<<16)); err != nil {
			return "", err
		}
	}
	io.WriteString(conn, "\r\n")
	return from.ReadString('\n')
}

func TestSlowUpload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const size = 2 << 20
		listener := newPipeListener()
		server, stored := startFake(t, listener, 1, nil)

		// Slow all the time: half an hour in total.
		begin := time.Now()
		if got, err := uploadSlowly(t, listener, size, stallTimeout-time.Second); !strings.HasPrefix(got, "b OK [APPENDUID 1 2]") || err != nil {
			t.Errorf("answer = %q, %v", got, err)
		}
		if took := time.Since(begin); took < 25*time.Minute {
			t.Errorf("took only %v", took)
		}
		// Also when the disk is full: the answer has to wait for the end.
		stored.set(func(f *fakeMessages) { f.diskFull = true })
		if got, err := uploadSlowly(t, listener, size, stallTimeout-time.Second); !strings.HasPrefix(got, "b NO [UNAVAILABLE]") || err != nil {
			t.Errorf("answer with a full disk = %q, %v", got, err)
		}
		if got := strings.Count(server.logs.String(), `"level":"ERROR"`); got != 1 {
			t.Errorf("%d errors logged, want the full disk: %s", got, server.logs)
		}
		stored.set(func(f *fakeMessages) { f.diskFull = false })

		// Not sending anything: the server gives up, and it is no error of ours.
		if got, err := uploadSlowly(t, listener, size, stallTimeout+time.Second); err == nil {
			t.Errorf("answer = %q, want the connection closed", got)
		}
		synctest.Wait()
		if got := strings.Count(server.logs.String(), `"level":"ERROR"`); got != 1 {
			t.Errorf("%d errors logged: %s", got, server.logs)
		}
		stored.set(func(f *fakeMessages) {
			if want := []int64{size}; !slices.Equal(f.appended, want) {
				t.Errorf("appended %v, want %v", f.appended, want)
			}
		})
		server.stopped(t)
	})
}

func TestAppendWithoutADatabase(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server, stored := startFake(t, listener, 1, nil)
	stored.set(func(f *fakeMessages) { f.down = errors.New("database is down") })
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	if got := send(upload("INBOX (secret)", "x")); len(got) != 2 || !strings.HasPrefix(got[1], "a NO [UNAVAILABLE] ") {
		t.Errorf("APPEND = %q, want UNAVAILABLE", got)
	}
	check(t, send, []exchange{{"NOOP", []string{idle}}})
	if logs := server.logs.String(); !strings.Contains(logs, `"command":"APPEND"`) || strings.Contains(logs, "secret") {
		t.Errorf("log = %s", logs)
	}
}
