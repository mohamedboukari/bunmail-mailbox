package imapserver

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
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

func (l *pipeListener) dial() net.Conn {
	client, server := net.Pipe()
	l.conns <- server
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
	client := &textClient{conn: tls.Client(listener.dial(), testTLS), lines: make(chan string, 100)}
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
