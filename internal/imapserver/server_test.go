package imapserver

import (
	"bufio"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
)

// codeOf returns the response code of a command that was answered with NO.
func codeOf(t *testing.T, err error) imap.ResponseCode {
	t.Helper()
	answer, ok := errors.AsType[*imap.Error](err)
	if !ok || answer.Type != imap.StatusResponseTypeNo {
		t.Fatalf("error = %v, want a NO", err)
	}
	return answer.Code
}

func TestLogin(t *testing.T) {
	t.Parallel()

	server, address := startTCP(t, 10)
	client := dial(t, address)
	if got := codeOf(t, client.Login(testAddress, "wrong").Wait()); got != imap.ResponseCodeAuthenticationFailed {
		t.Errorf("wrong password: code %q", got)
	}
	if got := codeOf(t, client.Login("bob@example.com", testPassword).Wait()); got != imap.ResponseCodeAuthenticationFailed {
		t.Errorf("unknown user: code %q", got)
	}
	client.Close()
	client = dial(t, address)
	if got := codeOf(t, client.Login(strings.Repeat("x", 300)+"@example.com", testPassword).Wait()); got != imap.ResponseCodeAuthenticationFailed {
		t.Errorf("address that is too long: code %q", got)
	}
	// A client must not take this for a wrong password.
	server.accounts.set(func(f *fakeAccounts) { f.down = errors.New("database is down") })
	if got := codeOf(t, client.Login(testAddress, testPassword).Wait()); got != imap.ResponseCodeUnavailable {
		t.Errorf("database down: code %q", got)
	}
	server.accounts.set(func(f *fakeAccounts) { f.down = nil })
	if err := client.Login(testAddress, testPassword).Wait(); err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if err := client.Noop().Wait(); err != nil {
		t.Errorf("Noop() error = %v", err)
	}
	if client.Caps().Has(imap.CapIMAP4rev2) {
		t.Error("the server offers IMAP4rev2, which it does not have")
	}
	if err := client.Create("Projects", nil).Wait(); codeOf(t, err) != imap.ResponseCodeCannot {
		t.Errorf("Create() error = %v", err)
	}
	if err := client.Logout().Wait(); err != nil {
		t.Errorf("Logout() error = %v", err)
	}

	eventually(t, "the end of the session", func() bool { return strings.Contains(server.logs.String(), "imap session closed") })
	logs := server.logs.String()
	for _, secret := range []string{testPassword, testAddress, "alice", "xxx"} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log contains %q: %s", secret, logs)
		}
	}
	for _, want := range []string{
		`"level":"WARN","msg":"imap login refused"`, `"address":"a***@example.com"`, `"address":"(too long)"`,
		`"level":"ERROR","msg":"imap login not checked"`, `"remote":"127.0.0.1:`, `"msg":"imap login","`, `"user_id":7`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log misses %s: %s", want, logs)
		}
	}
}

func TestAuthenticatePlain(t *testing.T) {
	t.Parallel()

	server, address := startTCP(t, 10)
	client := dial(t, address)
	if err := client.Authenticate(sasl.NewPlainClient("", testAddress, "wrong")); err == nil {
		t.Error("wrong password was accepted")
	}
	// Nobody reads the mail of somebody else with their own password.
	if err := client.Authenticate(sasl.NewPlainClient("bob@example.com", testAddress, testPassword)); err == nil {
		t.Error("another identity was accepted")
	}
	if err := client.Authenticate(sasl.NewPlainClient("", testAddress, testPassword)); err != nil {
		t.Errorf("Authenticate() error = %v", err)
	}
	client.Close()
	server.stopped(t)
}

// Nothing is said to a client that does not encrypt, and nothing it says is
// understood.
func TestNoPlaintext(t *testing.T) {
	t.Parallel()

	server, address := startTCP(t, 10)
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close()
	conn.Write([]byte("a LOGIN " + testAddress + " " + testPassword + "\r\n"))
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	answer, _ := bufio.NewReader(conn).ReadString('\n')
	if strings.Contains(answer, "OK") || strings.Contains(answer, "NO") {
		t.Errorf("plaintext login was answered with %q", answer)
	}
	eventually(t, "the warning", func() bool { return strings.Contains(server.logs.String(), "imap client did not start encryption") })
	if logs := server.logs.String(); strings.Contains(logs, testPassword) || strings.Contains(logs, "alice") {
		t.Errorf("the log contains the login: %s", logs)
	}

	if _, err := tls.Dial("tcp", address, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}); err == nil {
		t.Error("TLS 1.1 was accepted")
	}
}

func TestStopSaysGoodbye(t *testing.T) {
	t.Parallel()

	server, address := startTCP(t, 10)
	idling := login(t, address)
	if _, err := idling.Idle(); err != nil {
		t.Fatalf("Idle() error = %v", err)
	}
	conn, err := tls.Dial("tcp", address, testTLS)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close()
	lines := bufio.NewScanner(conn)
	lines.Scan()

	begin := time.Now()
	server.stopped(t)
	if took := time.Since(begin); took > byeTimeout {
		t.Errorf("the stop took %v", took)
	}
	if !strings.Contains(server.logs.String(), "imap session closed") {
		t.Error("Serve() returned before the session was over")
	}
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "* BYE ") {
		t.Errorf("last line = %q, want a BYE", lines.Text())
	}
	select {
	case <-idling.Closed():
	case <-time.After(10 * time.Second):
		t.Error("the idling client is still connected")
	}
	if _, err := net.Dial("tcp", address); err == nil {
		t.Error("the port is still open")
	}
	server.noProblems(t)
}

// A client in the middle of AUTHENTICATE keeps the goodbye from being written.
func TestStopDoesNotWaitForClients(t *testing.T) {
	t.Parallel()

	server, address := startTCP(t, 10)
	conn, err := tls.Dial("tcp", address, testTLS)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close()
	lines := bufio.NewScanner(conn)
	lines.Scan()
	conn.Write([]byte("a AUTHENTICATE PLAIN\r\n"))
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "+") {
		t.Fatalf("answer = %q, want a +", lines.Text())
	}
	begin := time.Now()
	server.stopped(t)
	if took := time.Since(begin); took > drainTimeout {
		t.Errorf("the stop took %v", took)
	}
	server.noProblems(t)
}

func TestConnectionLimit(t *testing.T) {
	t.Parallel()

	server, address := startTCP(t, 2)
	first := login(t, address)
	// One that is not encrypted yet counts too.
	second, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	refused := func() bool {
		client, err := imapclient.DialTLS(address, &imapclient.Options{TLSConfig: testTLS})
		if err != nil {
			return true
		}
		defer client.Close()
		return client.WaitGreeting() != nil
	}
	eventually(t, "the limit", refused)
	extra, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer extra.Close()
	extra.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("Read() error = %v, want a closed connection", err)
	}
	if got := strings.Count(server.logs.String(), "too many are open"); got != 1 {
		t.Errorf("%d warnings, want one a minute", got)
	}

	second.Close()
	eventually(t, "the place of the client that did not encrypt", func() bool { return !refused() })
	third, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer third.Close()
	first.Close()
	eventually(t, "the place of the session", func() bool { return !refused() })
}

func TestServeReturnsWhenTheListenerFails(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := start(t, listener, 10)
	listener.Close()
	select {
	case err := <-server.served:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Serve() error = %v, want %v", err, net.ErrClosed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve() did not return")
	}
}

// brokenListener fails a few times before it works.
type brokenListener struct {
	net.Listener
	failures int
}

func (l *brokenListener) Accept() (net.Conn, error) {
	if l.failures > 0 {
		l.failures--
		return nil, errors.New("too many open files")
	}
	return l.Listener.Accept()
}

func TestServeGoesOnAfterAFailedAccept(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := start(t, &brokenListener{Listener: listener, failures: 2}, 10)
	login(t, listener.Addr().String())
	if got := strings.Count(server.logs.String(), "too many open files"); got != 1 {
		t.Errorf("%d warnings, want one a minute", got)
	}
}

func TestNewServerNeedsACertificate(t *testing.T) {
	t.Parallel()

	if _, err := NewServer(Options{TLSCertFile: "/does/not/exist.pem", TLSKeyFile: "/does/not/exist.key"}, Services{}, nil); err == nil {
		t.Error("NewServer() accepted files that do not exist")
	}
}
