package imapserver

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These limits are in our patch of the library, see internal/third_party. The
// tests fail when go.mod uses the library without it.

// connect opens an encrypted connection and reads the greeting.
func connect(t *testing.T, address string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := tls.Dial("tcp", address, testTLS)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	from := bufio.NewReader(conn)
	if greeting := readLine(t, from); !strings.HasPrefix(greeting, "* OK") {
		t.Fatalf("greeting = %q", greeting)
	}
	return conn, from
}

func readLine(t *testing.T, from *bufio.Reader) string {
	t.Helper()
	line, err := from.ReadString('\n')
	if err != nil {
		t.Fatalf("read an answer: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

// Each command ends in the middle, with a literal that never comes. One that is
// read in full would wait for it and not answer.
func TestCommandsBeforeLogin(t *testing.T) {
	t.Parallel()

	_, address := startTCP(t, 10)
	conn, from := connect(t, address)
	const refused = "a BAD [CLIENTBUG] This command is only valid after the login"
	for _, command := range []string{
		"SEARCH TEXT", "UID SEARCH TEXT", "SELECT", "EXAMINE", "CREATE", "DELETE", "RENAME", "SUBSCRIBE", "UNSUBSCRIBE",
		"STATUS", "LIST", "LSUB", "APPEND", "COPY 1", "UID COPY 1", "MOVE 1", "UID MOVE 1",
		"FETCH 1 BODY[HEADER.FIELDS (", "UID FETCH 1 BODY[HEADER.FIELDS (", "STORE 1 FLAGS", "UID STORE 1 FLAGS",
		"ENABLE", "IDLE", "NAMESPACE", "EXPUNGE", "UID EXPUNGE", "CLOSE", "UNSELECT", "UNAUTHENTICATE",
	} {
		io.WriteString(conn, "a "+command+" {10}\r\n")
		if got := readLine(t, from); got != refused {
			t.Errorf("%s was answered with %q", command, got)
		}
	}

	io.WriteString(conn, "b LOGIN "+testAddress+" "+testPassword+"\r\n")
	if got := readLine(t, from); !strings.HasPrefix(got, "b OK") {
		t.Errorf("the login after them was answered with %q", got)
	}
}

func TestLongCommandBeforeLogin(t *testing.T) {
	t.Parallel()

	_, address := startTCP(t, 10)
	conn, from := connect(t, address)
	io.WriteString(conn, "a SEARCH "+strings.Repeat("NOT ", 15_000))
	if got := readLine(t, from); !strings.HasPrefix(got, "a BAD") {
		t.Errorf("answer = %q", got)
	}
	if got := readLine(t, from); !strings.HasPrefix(got, "* BYE") {
		t.Errorf("then %q, want a goodbye", got)
	}
}

func TestSearchLimit(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	mail.alice("SELECT INBOX")
	const (
		found   = "* SEARCH 1 2 3 4"
		tooMany = "a NO [LIMIT] Too many conditions in one search"
	)
	check(t, mail.alice, []exchange{
		{"SEARCH " + strings.Repeat("NOT ", 100) + "ALL", []string{found, searched}},
		{"SEARCH " + strings.Repeat("NOT ", 101) + "ALL", []string{tooMany}},
		{"SEARCH " + strings.Repeat("(", 100) + "ALL" + strings.Repeat(")", 100), []string{found, searched}},
		{"SEARCH " + strings.Repeat("(", 101) + "ALL" + strings.Repeat(")", 101), []string{tooMany}},
		{"SEARCH " + strings.Repeat("OR ALL ", 100) + "ALL", []string{found, searched}},
		// Beside each other they take memory too.
		{"SEARCH" + strings.Repeat(" OR ALL ALL", 101), []string{tooMany}},
		// The session goes on.
		{"SEARCH ALL", []string{found, searched}},
	})
}

func TestLiteralsCountTowardsTheCommand(t *testing.T) {
	t.Parallel()

	_, address := startTCP(t, 10)
	conn, from := connect(t, address)
	io.WriteString(conn, "a LOGIN "+testAddress+" "+testPassword+"\r\n")
	if got := readLine(t, from); !strings.HasPrefix(got, "a OK") {
		t.Fatalf("login was answered with %q", got)
	}

	// The client may send each one only after the server has asked for it.
	io.WriteString(conn, "b SEARCH")
	asked := 0
	for {
		io.WriteString(conn, " TEXT {4096}\r\n")
		answer := readLine(t, from)
		if !strings.HasPrefix(answer, "+") {
			if answer != "b BAD Command line too long" {
				t.Errorf("answer = %q", answer)
			}
			break
		}
		if asked++; asked > 20 {
			t.Fatal("the literals have no limit")
		}
		io.WriteString(conn, strings.Repeat("x", 4096))
	}
	if asked != 12 {
		t.Errorf("%d literals of 4 KiB were accepted, want 12", asked)
	}

	io.WriteString(conn, "c NOOP\r\n")
	if got := readLine(t, from); !strings.HasPrefix(got, "c OK") {
		t.Errorf("the next command was answered with %q", got)
	}
}

func TestHeaderTextLimit(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	// 200 KiB in one header, so five times fit into the limit.
	field := "X-Long: " + strings.Repeat(strings.Repeat("y", 98)+"\r\n ", 2048)
	raw := field + "y\r\nContent-Type: message/rfc822\r\n\r\n" + field + "y\r\n\r\nbody"
	mail.receive(t, "inb_1", raw, time.Now(), mail.aliceID)
	mail.alice("SELECT INBOX")

	const tooMuch = "a NO [LIMIT] Too many header fields in one command, please ask for less"
	for _, section := range []string{"HEADER.FIELDS (X-Long)", "HEADER.FIELDS.NOT (Subject)", "1.HEADER.FIELDS (X-Long)"} {
		// Different ranges, as the same section twice would be pointless.
		ask := func(times int) []string {
			var items []string
			for i := range times {
				items = append(items, "BODY.PEEK["+section+"]<"+strconv.Itoa(i)+".1>")
			}
			return mail.alice("FETCH 5 (" + strings.Join(items, " ") + ")")
		}
		if got := ask(4); got[len(got)-1] != fetched {
			t.Errorf("four times %s ended with %.200q", section, got[len(got)-1])
		}
		if got := ask(6); len(got) != 1 || got[0] != tooMuch {
			t.Errorf("six times %s: %.200q", section, got)
		}
	}
	// What comes from the disk has no such limit.
	if got := mail.alice("FETCH 5 (" + strings.Repeat("BODY.PEEK[HEADER]<0.1> ", 99) + "BODY.PEEK[]<0.1>)"); got[len(got)-1] != fetched {
		t.Errorf("many whole headers ended with %.200q", got[len(got)-1])
	}
	mail.noProblems(t)
}
