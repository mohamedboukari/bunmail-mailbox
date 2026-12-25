package imapserver

import (
	"errors"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// finish sends a command and reads until its answer, which must be OK.
func (c *textClient) finish(t *testing.T, command string) {
	t.Helper()
	line := c.send("z " + command)
	for ; !strings.HasPrefix(line, "z "); line, _ = c.next() {
		if line == "closed" {
			t.Fatalf("%s: the connection is closed", command)
		}
	}
	if !strings.HasPrefix(line, "z OK") {
		t.Fatalf("%s = %q", command, line)
	}
}

// idle opens a folder and starts to wait for changes.
func (c *textClient) idle(t *testing.T, user, password, open string) {
	t.Helper()
	c.finish(t, "LOGIN "+user+" "+password)
	c.finish(t, open)
	if answer := c.send("i IDLE"); answer != "+ idling" {
		t.Fatalf("IDLE = %q", answer)
	}
}

func (c *textClient) wantLine(t *testing.T, want string, after time.Duration) {
	t.Helper()
	if line, took := c.next(); line != want || took != after {
		t.Errorf("got %q after %v, want %q after %v", line, took, want, after)
	}
}

// TestIdle changes a folder while another device waits. It would take a minute
// without the signals.
func TestIdle(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	conn, err := net.Dial("tcp", mail.address)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	const address = "alice@example.com"
	laptop := readText(t, conn)
	defer conn.Close()
	laptop.idle(t, address, mail.passwords[address], "EXAMINE INBOX")
	mail.alice("SELECT INBOX")
	mail.bob("SELECT INBOX")

	phone := func(command string) func() {
		return func() {
			if answer := mail.alice(command); !strings.HasPrefix(answer[len(answer)-1], "a OK") {
				t.Errorf("%s = %q", command, answer)
			}
		}
	}
	for _, step := range []struct {
		name   string
		change func()
		want   []string
	}{
		{"new mail", func() { mail.receive(t, "inb_1", "x", time.Now(), mail.aliceID) }, []string{"* 5 EXISTS"}},
		{"flag", phone(`STORE 2 +FLAGS.SILENT (\Flagged)`), []string{`* 2 FETCH (UID 2 FLAGS (\Flagged))`}},
		{"copy", phone("COPY 2 INBOX"), []string{"* 6 EXISTS"}},
		{"move", phone("MOVE 1:2 Archive"), []string{"* 2 EXPUNGE", "* 1 EXPUNGE"}},
		{"expunge", phone("EXPUNGE"), []string{"* 1 EXPUNGE"}},
	} {
		// Others are not told, and it is not told of others.
		mail.bob(`STORE 1 -FLAGS.SILENT (\Seen)`)
		mail.bob(`STORE 1 +FLAGS.SILENT (\Seen)`)
		step.change()
		for _, want := range step.want {
			if line, took := laptop.next(); line != want || took > idleLookInterval/4 {
				t.Errorf("%s: got %q after %v, want %q", step.name, line, took, want)
			}
		}
	}
	if answer := laptop.send("DONE"); answer != "i OK IDLE completed" {
		t.Errorf("DONE = %q", answer)
	}
	// The numbers are right afterwards.
	if answer := laptop.send("a UID SEARCH ALL"); answer != "* SEARCH 8 9 10" {
		t.Errorf("SEARCH = %q", answer)
	}
	mail.noProblems(t)
}

// startIdle has a client that waits, on a fake clock.
func startIdle(t *testing.T) (*testServer, *fakeMessages, *textClient) {
	t.Helper()
	listener := newPipeListener()
	stored := &fakeMessages{message: messages.Message{UID: 1}}
	folders := &fakeFolders{inbox: mailboxes.Status{ID: 1, Messages: 1, UIDNext: 2, UIDValidity: 1, ModSeq: 1}}
	accounts := &fakeAccounts{}
	server := startWith(t, Services{Accounts: accounts, Folders: folders, Messages: stored}, listener, 1)
	server.accounts = accounts
	client := dialText(t, listener)
	client.idle(t, testAddress, testPassword, "SELECT INBOX")
	synctest.Wait()
	return server, stored, client
}

const flagged, removed = "* 1 FETCH (UID 1 FLAGS ())", "* 1 EXPUNGE"

func TestIdleLooksAtOnceAndEveryMinute(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server, stored, client := startIdle(t)
		client.send("DONE")
		// This is after the last look of the command, and before IDLE.
		stored.set(func(f *fakeMessages) { f.flagged = true })
		if answer := client.send("i IDLE"); answer != "+ idling" {
			t.Fatalf("IDLE = %q", answer)
		}
		client.wantLine(t, flagged, 0)

		// A change without a signal, and a database that is down for a while.
		stored.set(func(f *fakeMessages) { f.down = errors.New("database is down") })
		stored.signal()
		time.Sleep(idleLookInterval - time.Second)
		stored.set(func(f *fakeMessages) { f.down, f.gone = nil, true })
		client.wantLine(t, removed, time.Second)
		if logs := server.logs.String(); strings.Count(logs, `"command":"look for changes"`) != 1 {
			t.Errorf("log = %s", logs)
		}
		server.stopped(t)
	})
}

// Many changes in a row must not make as many answers.
func TestIdlePausesBetweenLooks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server, stored, client := startIdle(t)
		time.Sleep(10 * time.Second)
		stored.set(func(f *fakeMessages) { f.looks = 0 })
		for range 500 {
			stored.signal()
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(10 * time.Second)
		// The first at once, then one a second, and one for the last signal.
		stored.set(func(f *fakeMessages) {
			if f.looks != 6 {
				t.Errorf("%d looks in 5 seconds, want 6", f.looks)
			}
			f.flagged = true
		})
		stored.signal()
		client.wantLine(t, flagged, 0)
		// The next change right after one waits for the pause.
		stored.set(func(f *fakeMessages) { f.gone = true })
		stored.signal()
		client.wantLine(t, removed, idlePause)

		if answer := client.send("DONE"); answer != "i OK IDLE completed" {
			t.Errorf("DONE = %q", answer)
		}
		stored.set(func(f *fakeMessages) {
			if len(f.signals) != 0 {
				t.Errorf("%d watchers are left", len(f.signals))
			}
		})
		server.noProblems(t)
		server.stopped(t)
	})
}

func TestIdleEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server, stored, client := startIdle(t)
		client.wantGoodbye(t, "Waiting for too long, please reconnect", 30*time.Minute)
		synctest.Wait()
		stored.set(func(f *fakeMessages) {
			if len(f.signals) != 0 {
				t.Errorf("%d watchers are left", len(f.signals))
			}
		})
		server.noProblems(t)
		server.stopped(t)
	})
}

func TestIdleWithoutAFolder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server, stored, client := startIdle(t)
		client.send("DONE")
		client.finish(t, "UNSELECT")
		if answer := client.send("i IDLE"); answer != "+ idling" {
			t.Fatalf("IDLE = %q", answer)
		}
		stored.set(func(f *fakeMessages) { f.flagged = true })
		stored.signal()
		time.Sleep(2 * idleLookInterval)
		if answer := client.send("DONE"); answer != "i OK IDLE completed" {
			t.Errorf("DONE = %q", answer)
		}
		server.stopped(t)
	})
}

// A client that ends IDLE in the wrong way gets an error, and its next command
// is read while IDLE may still look for changes.
func TestIdleThatEndsBadly(t *testing.T) {
	t.Parallel()

	for _, command := range []string{
		"NOOP", "SELECT INBOX", "UNSELECT", "EXPUNGE", "UID EXPUNGE 1", "SEARCH ALL", "FETCH 1 FLAGS", `STORE 1 +FLAGS (\Seen)`, "COPY 1 INBOX", "MOVE 1 INBOX",
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			_, stored := startFake(t, listener, 5, nil)
			conn, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer conn.Close()
			client := readText(t, conn)
			client.finish(t, "LOGIN "+testAddress+" "+testPassword)
			client.finish(t, "SELECT INBOX")
			stored.set(func(f *fakeMessages) { f.flagged, f.slow, f.looks = true, 200*time.Millisecond, 0 })
			if answer := client.send("i IDLE"); answer != "+ idling" {
				t.Fatalf("IDLE = %q", answer)
			}
			eventually(t, "the look of IDLE", func() (looking bool) {
				stored.set(func(f *fakeMessages) { looking = f.looks == 1 })
				return looking
			})
			// What IDLE has found comes before any answer to the next command.
			want := []string{"i BAD ", flagged, ""}
			for answer := client.send("STOP\r\nb " + command); !strings.HasPrefix(answer, "b "); answer, _ = client.next() {
				if answer == "closed" || !strings.HasPrefix(answer, want[0]) {
					t.Fatalf("answer = %q, want %q", answer, want[0])
				}
				if len(want) > 1 {
					want = want[1:]
				}
			}
			if len(want) != 1 {
				t.Errorf("the command was answered before %q", want[0])
			}
		})
	}
}
