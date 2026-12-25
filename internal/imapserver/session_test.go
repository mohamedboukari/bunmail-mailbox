package imapserver

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

// pipeListener accepts connections in memory, which the fake clock of synctest
// needs.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	close(l.closed)
	return nil
}

func (*pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// remoteConn is a connection from an address of our choice.
type remoteConn struct {
	net.Conn
	remote net.Addr
}

func (c remoteConn) RemoteAddr() net.Addr { return c.remote }

// Read ends like that of a real connection when it was closed on our side.
func (c remoteConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.ErrClosedPipe) {
		err = net.ErrClosed
	}
	return n, err
}

func (l *pipeListener) dial() net.Conn { return l.dialFrom("192.0.2.1") }

func (l *pipeListener) dialFrom(address string) net.Conn {
	client, server := net.Pipe()
	remote := net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(address), 50000))
	l.conns <- remoteConn{Conn: server, remote: remote}
	return client
}

// textClient speaks IMAP line by line and keeps what it reads.
type textClient struct {
	conn  net.Conn
	lines chan string
}

// dialText connects a client and reads the greeting.
func dialText(t *testing.T, listener *pipeListener) *textClient {
	t.Helper()
	return readText(t, listener.dial())
}

// readText encrypts a connection and reads the greeting.
func readText(t *testing.T, conn net.Conn) *textClient {
	t.Helper()
	client := &textClient{conn: tls.Client(conn, testTLS), lines: make(chan string, 100)}
	go func() {
		defer close(client.lines)
		for lines := bufio.NewScanner(client.conn); lines.Scan(); {
			client.lines <- lines.Text()
		}
		client.conn.Close()
	}()
	if greeting := <-client.lines; !strings.HasPrefix(greeting, "* OK ") {
		t.Fatalf("greeting = %q", greeting)
	}
	return client
}

// send writes a command and returns the answer.
func (c *textClient) send(command string) string {
	io.WriteString(c.conn, command+"\r\n")
	return <-c.lines
}

// next returns the next line, or "closed" after the end of the connection, and
// how long it took.
func (c *textClient) next() (line string, took time.Duration) {
	begin := time.Now()
	line, ok := <-c.lines
	if !ok {
		line = "closed"
	}
	return line, time.Since(begin).Round(time.Second)
}

func (c *textClient) wantGoodbye(t *testing.T, text string, after time.Duration) {
	t.Helper()
	line, took := c.next()
	if line != "* BYE "+text || took != after {
		t.Errorf("got %q after %v, want %q after %v", line, took, text, after)
	}
	if line, _ := c.next(); line != "closed" {
		t.Errorf("got %q after the goodbye", line)
	}
}

func TestClientThatDoesNotEncrypt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 1)
		conn := listener.dial()
		begin := time.Now()
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("Read() error = %v, want EOF", err)
		}
		if took := time.Since(begin); took != handshakeTimeout {
			t.Errorf("closed after %v, want %v", took, handshakeTimeout)
		}
		// Its place is free again.
		synctest.Wait()
		dialText(t, listener)
		server.stopped(t)
	})
}

func TestClientThatDoesNotLogIn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 1)
		client := dialText(t, listener)
		// Being busy does not help, and neither does a wrong password.
		for range 2 {
			time.Sleep(20 * time.Second)
			if answer := client.send("a NOOP"); !strings.HasPrefix(answer, "a OK") {
				t.Errorf("NOOP = %q", answer)
			}
		}
		if answer := client.send("b LOGIN " + testAddress + " wrong"); !strings.HasPrefix(answer, "b NO") {
			t.Errorf("LOGIN = %q", answer)
		}
		client.wantGoodbye(t, "Too slow to log in", loginTimeout-40*time.Second)
		server.stopped(t)
	})
}

// The answer to the last login comes before the goodbye, and no login is
// checked in between.
func TestTooManyWrongLogins(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 1)
		client := dialText(t, listener)
		for range maxWrongLogins {
			if answer := client.send("a LOGIN " + testAddress + " wrong"); !strings.HasPrefix(answer, "a NO [AUTHENTICATIONFAILED]") {
				t.Errorf("LOGIN = %q", answer)
			}
		}
		if answer := client.send("b LOGIN " + testAddress + " " + testPassword); !strings.HasPrefix(answer, "b NO [AUTHENTICATIONFAILED]") {
			t.Errorf("right LOGIN after too many wrong ones = %q", answer)
		}
		client.wantGoodbye(t, "Too many failed logins", hangUpDelay)
		synctest.Wait()
		server.accounts.set(func(f *fakeAccounts) {
			if want := slices.Repeat([]netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}, maxWrongLogins); !slices.Equal(f.clients, want) {
				t.Errorf("logins checked for %v, want %v", f.clients, want)
			}
		})
		if got := strings.Count(server.logs.String(), `"msg":"imap login refused","remote":"192.0.2.1:50000","address":"a***@example.com"`); got != maxWrongLogins {
			t.Errorf("%d refused logins in the log: %s", got, server.logs.String())
		}

		// Its place is free again, and the count starts over.
		next := dialText(t, listener)
		if answer := next.send("a LOGIN " + testAddress + " " + testPassword); !strings.HasPrefix(answer, "a OK") {
			t.Errorf("LOGIN = %q", answer)
		}
		server.stopped(t)
	})
}

func TestStopDuringTheHangUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 1)
		client := dialText(t, listener)
		for range maxWrongLogins {
			client.send("a LOGIN " + testAddress + " wrong")
		}
		server.stop()
		client.wantGoodbye(t, "The server is stopping, please reconnect", 0)
		server.stopped(t)
	})
}

func TestLockedClient(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 5)
		until := time.Now().Add(15 * time.Minute)
		refused := func(command string) {
			t.Helper()
			client := dialText(t, listener)
			if answer := client.send("a " + command); !strings.HasPrefix(answer, "a NO [UNAVAILABLE] ") || !strings.Contains(answer, "try again later") {
				t.Errorf("answer = %q", answer)
			}
			client.wantGoodbye(t, "Too many failed logins", hangUpDelay)
			synctest.Wait()
		}
		logged := func(want ...string) {
			t.Helper()
			logs := server.logs.String()
			for line := range strings.Lines(logs) {
				if !strings.Contains(line, `"level":"WARN"`) {
					continue
				}
				if len(want) == 0 || !strings.Contains(line, want[0]) || !strings.Contains(line, `"remote":"192.0.2.1:50000"`) ||
					!strings.Contains(line, `"address":"a***@example.com"`) || !strings.Contains(line, `"until":"`+until.Format(time.RFC3339Nano)) {
					t.Fatalf("warning %s, want %q", line, want)
				}
				want = want[1:]
			}
			if len(want) > 0 {
				t.Errorf("the log misses %q: %s", want, logs)
			}
		}

		right := "LOGIN " + testAddress + " " + testPassword
		const started, locked = `"msg":"imap client locked after too many wrong logins"`, `"msg":"imap login refused, the client is locked"`
		server.accounts.set(func(f *fakeAccounts) { f.locked = &users.LockedError{Until: until, Started: true} })
		refused(right)
		logged(started)

		// One warning a minute is enough for those that go on.
		server.accounts.set(func(f *fakeAccounts) { f.locked = &users.LockedError{Until: until} })
		for range 3 {
			refused(right)
		}
		refused("AUTHENTICATE PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00"+testAddress+"\x00"+testPassword)))
		logged(started, locked)
		time.Sleep(warningInterval)
		refused(right)
		logged(started, locked, locked)
		if logs := server.logs.String(); strings.Count(logs, `"left_out":3`) != 1 || strings.Count(logs, `"client":"192.0.2.1/32"`) != 1 {
			t.Errorf("log = %s", logs)
		}
		server.stopped(t)
	})
}

// A device with a revoked password tries it for days.
func TestRepeatedLoginIsLoggedOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 1)
		server.accounts.set(func(f *fakeAccounts) { f.repeated = "revoked" })
		client := dialText(t, listener)
		for range maxWrongLogins {
			if answer := client.send("a LOGIN " + testAddress + " revoked"); !strings.HasPrefix(answer, "a NO [AUTHENTICATIONFAILED]") {
				t.Errorf("LOGIN = %q", answer)
			}
		}
		client.wantGoodbye(t, "Too many failed logins", hangUpDelay)
		if logs := server.logs.String(); strings.Count(logs, `"level":"WARN"`) != 1 || !strings.Contains(logs, `"msg":"imap login refused again, nothing changed","remote":"192.0.2.1:50000","address":"a***@example.com"`) {
			t.Errorf("log = %s", logs)
		}
		server.stopped(t)
	})
}

// The library limits a line to 50 KiB, and an address or a password that is
// announced with its size to 4 KiB.
func TestHugeCommands(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 3)
		for name, command := range map[string]string{
			"line":     "a LOGIN " + testAddress + " " + strings.Repeat("x", 60<<10),
			"password": "a LOGIN " + testAddress + " {5000}",
			"address":  "a LOGIN {99999999999}",
		} {
			client := dialText(t, listener)
			if answer := client.send(command); !strings.HasPrefix(answer, "a BAD Command line too long") && !strings.HasPrefix(answer, "a NO [TOOBIG] ") {
				t.Errorf("%s: answer = %.100q", name, answer)
			}
			client.conn.Close()
		}
		synctest.Wait()
		server.accounts.set(func(f *fakeAccounts) {
			if len(f.clients) != 0 {
				t.Errorf("%d logins were checked", len(f.clients))
			}
		})
		server.stopped(t)
	})
}

func TestSessionEndsWithItsLogin(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 1)
		client := dialText(t, listener)
		if answer := client.send("a LOGIN " + testAddress + " " + testPassword); !strings.HasPrefix(answer, "a OK") {
			t.Fatalf("LOGIN = %q", answer)
		}
		if answer := client.send("b IDLE"); !strings.HasPrefix(answer, "+") {
			t.Fatalf("IDLE = %q", answer)
		}

		// Valid, then a database that is down: the session goes on.
		time.Sleep(10*loginCheckInterval + time.Second)
		server.accounts.set(func(f *fakeAccounts) { f.down = errors.New("database is down") })
		time.Sleep(loginCheckInterval)
		if !strings.Contains(server.logs.String(), `"level":"ERROR","msg":"imap login not checked again"`) {
			t.Error("the failed check was not logged")
		}
		server.accounts.set(func(f *fakeAccounts) {
			if f.checks != 11 {
				t.Errorf("%d checks in 11 minutes", f.checks)
			}
			f.down, f.revoked = nil, true
		})
		client.wantGoodbye(t, "This login is no longer valid", loginCheckInterval-time.Second)
		synctest.Wait()
		if logs := server.logs.String(); !strings.Contains(logs, "its login was withdrawn") || !strings.Contains(logs, `"duration_ms":720000`) {
			t.Errorf("log = %s", logs)
		}
		server.stopped(t)
	})
}
