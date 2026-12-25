package imapserver

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestConnectionsOfOneClient(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := start(t, listener, 2*connectionsPerClient+1)
		// The addresses of one IPv6 network are one client.
		addresses := []string{"2001:db8:1:2::1", "2001:db8:1:2::2", "2001:db8:1:2:ffff::"}
		var first *textClient
		for i := range connectionsPerClient - 1 {
			client := readText(t, listener.dialFrom(addresses[i%len(addresses)]))
			if i == 0 {
				first = client
			}
		}
		// One that is not encrypted counts too.
		silent := listener.dialFrom(addresses[0])
		refused := func(address string) {
			t.Helper()
			conn := listener.dialFrom(address)
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Errorf("Read() from %s error = %v, want a closed connection", address, err)
			}
		}
		refused(addresses[1])
		refused(addresses[2])

		// Others are not affected.
		readText(t, listener.dialFrom("2001:db8:1:3::1"))
		for range connectionsPerClient {
			readText(t, listener.dialFrom("192.0.2.1"))
		}
		refused("192.0.2.1")
		// The total is reached now.
		refused("192.0.2.2")
		synctest.Wait()
		logs := server.logs.String()
		if strings.Count(logs, `"level":"WARN"`) != 2 ||
			!strings.Contains(logs, `"msg":"imap connection refused, too many are open from this client","remote":"[2001:db8:1:2::2]:50000"`) ||
			!strings.Contains(logs, `"msg":"imap connection refused, too many are open","remote":"192.0.2.2:50000"`) {
			t.Errorf("log = %s", logs)
		}

		// A place is free after the end of a session and of a failed encryption.
		first.conn.Close()
		synctest.Wait()
		readText(t, listener.dialFrom(addresses[1]))
		refused(addresses[1])
		silent.Close()
		synctest.Wait()
		readText(t, listener.dialFrom(addresses[1]))
		server.stopped(t)
	})
}

func TestConnectionsForgetsClients(t *testing.T) {
	t.Parallel()

	open := newConnections(1, 1)
	for _, client := range []netip.Prefix{{}, netip.MustParsePrefix("192.0.2.1/32")} {
		if err := open.add(client); err != nil {
			t.Fatalf("add() error = %v", err)
		}
		if err := open.add(client); !errors.Is(err, errTooManyFromClient) {
			t.Errorf("second add() error = %v", err)
		}
		if err := open.add(netip.MustParsePrefix("192.0.2.2/32")); !errors.Is(err, errTooMany) {
			t.Errorf("add() over the total error = %v", err)
		}
		open.remove(client)
	}
	if len(open.open) != 0 || open.count() != 0 {
		t.Errorf("%v and %d connections are left", open.open, open.count())
	}
}

func TestClientOf(t *testing.T) {
	t.Parallel()

	for address, want := range map[string]string{
		"192.0.2.1:993":              "192.0.2.1/32",
		"[::ffff:192.0.2.1]:993":     "192.0.2.1/32",
		"[2001:db8:1:2:3:4:5:6]:993": "2001:db8:1:2::/64",
		"[fe80::1%eth0]:993":         "fe80::/64",
	} {
		conn := remoteConn{remote: net.TCPAddrFromAddrPort(netip.MustParseAddrPort(address))}
		if got := clientOf(conn); got.String() != want {
			t.Errorf("clientOf(%s) = %v, want %s", address, got, want)
		}
	}
	for _, remote := range []net.Addr{&net.TCPAddr{}, &net.UnixAddr{}} {
		if got := clientOf(remoteConn{remote: remote}); got != (netip.Prefix{}) {
			t.Errorf("clientOf(%#v) = %v", remote, got)
		}
	}
}

func TestWarner(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		logs := &syncBuffer{}
		logger := newTestLogger(logs)
		limit := newWarner()
		for _, step := range []struct {
			wait time.Duration
			msg  string
			want string
		}{
			{0, "flood", `"msg":"flood","n":1}`},
			{0, "flood", ""},
			{0, "other", `"msg":"other","n":1}`},
			{warningInterval - 1, "flood", ""},
			{1, "flood", `"msg":"flood","n":1,"left_out":2}`},
			{warningInterval, "flood", `"msg":"flood","n":1}`},
		} {
			time.Sleep(step.wait)
			before := len(logs.String())
			limit.warn(t.Context(), logger, step.msg, "n", 1)
			got := logs.String()[before:]
			if (got == "") != (step.want == "") || !strings.Contains(got, step.want) {
				t.Errorf("%s after %v: logged %q, want %q", step.msg, step.wait, got, step.want)
			}
		}
	})
}
