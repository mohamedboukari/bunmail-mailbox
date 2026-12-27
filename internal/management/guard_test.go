package management

import (
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testSecret = "test-management-secret-not-a-real-one"
	rightAuth  = "Bearer " + testSecret
)

var office, home = netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")

// newTestGuard returns a guard and its clock.
func newTestGuard() (g *guard, now *time.Time) {
	clock := time.Unix(1_800_000_000, 0)
	g = newGuard(testSecret)
	g.now = func() time.Time { return clock }
	return g, &clock
}

func TestGuardSecret(t *testing.T) {
	t.Parallel()

	tests := []struct {
		header string
		want   verdict
	}{
		{rightAuth, accepted},
		{"bearer " + testSecret, accepted},
		{"", wrong},
		{"Bearer", wrong},
		{"Bearer ", wrong},
		{testSecret, wrong},
		{"Basic " + testSecret, wrong},
		{"Bearer  " + testSecret, wrong},
		{rightAuth + " ", wrong},
		{rightAuth + "x", wrong},
		{rightAuth[:len(rightAuth)-1], wrong},
		{"Bearer Test" + testSecret[4:], wrong},
	}
	for _, tt := range tests {
		g, _ := newTestGuard()
		if got, _ := g.check(office, tt.header); got != tt.want {
			t.Errorf("check(%q) = %v, want %v", tt.header, got, tt.want)
		}
	}
}

func TestGuardLock(t *testing.T) {
	t.Parallel()

	g, now := newTestGuard()
	want := func(step string, caller netip.Addr, header string, result verdict, wait time.Duration) {
		t.Helper()
		if got, left := g.check(caller, header); got != result || (result == locked && left != wait) {
			t.Fatalf("%s: check() = %v, %v, want %v, %v", step, got, left, result, wait)
		}
	}
	// Nine in a minute lock nobody, also when it happens again.
	for range 2 {
		for range maxWrong - 1 {
			want("under the limit", office, "", wrong, 0)
		}
		want("right in between", office, rightAuth, accepted, 0)
		*now = now.Add(lockTime)
	}

	for range maxWrong - 1 {
		want("before the lock", office, "Bearer x", wrong, 0)
	}
	*now = now.Add(lockTime - time.Second)
	want("the tenth", office, "Bearer x", locks, 0)
	want("right during the lock", office, rightAuth, locked, lockTime)
	want("another caller", home, rightAuth, accepted, 0)
	want("another caller, wrong", home, "", wrong, 0)
	*now = now.Add(lockTime - time.Second)
	// Trying on does not make it longer.
	want("the last second", office, "Bearer x", locked, time.Second)
	*now = now.Add(time.Second)
	want("after the lock", office, "", wrong, 0)
	want("after the lock, right", office, rightAuth, accepted, 0)
}

func TestGuardAtOnce(t *testing.T) {
	t.Parallel()

	g, _ := newTestGuard()
	var counts [locked + 1]atomic.Int32
	var calls sync.WaitGroup
	for range 200 {
		calls.Go(func() {
			result, _ := g.check(office, "Bearer x")
			counts[result].Add(1)
		})
	}
	calls.Wait()
	if w, l, refused := counts[wrong].Load(), counts[locks].Load(), counts[locked].Load(); w != maxWrong-1 || l != 1 || refused != 200-maxWrong {
		t.Errorf("%d wrong, %d locks, %d locked", w, l, refused)
	}
}

func TestGuardMemory(t *testing.T) {
	t.Parallel()

	g, now := newTestGuard()
	caller := func(i int) netip.Addr { return netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}) }
	for i := range maxCallers - 1 {
		g.check(caller(i), "")
	}
	*now = now.Add(lockTime / 2)
	for range maxWrong {
		g.check(office, "")
	}
	if len(g.callers) != maxCallers {
		t.Fatalf("%d callers, want %d: a known one needs no room", len(g.callers), maxCallers)
	}
	// Those that are over make room, so this lock stays.
	*now = now.Add(lockTime / 2)
	g.check(home, "")
	if len(g.callers) != 2 {
		t.Errorf("%d callers, want 2", len(g.callers))
	}
	if got, _ := g.check(office, rightAuth); got != locked {
		t.Errorf("check() = %v, want the lock to stay", got)
	}
	for i := range 3 * maxCallers {
		g.check(caller(i), "")
		if len(g.callers) > maxCallers {
			t.Fatalf("%d callers", len(g.callers))
		}
	}
	// A right secret is not remembered at all.
	before := len(g.callers)
	g.check(caller(9*maxCallers), rightAuth)
	if len(g.callers) != before {
		t.Error("a right secret takes up memory")
	}
}

func TestCallerOf(t *testing.T) {
	t.Parallel()

	for remote, want := range map[string]netip.Addr{
		"192.0.2.1:1234":          office,
		"[::ffff:192.0.2.1]:1234": office,
		"[2001:db8::1]:1":         netip.MustParseAddr("2001:db8::1"),
		"[2001:db8::2]:1":         netip.MustParseAddr("2001:db8::2"),
		"pipe":                    {},
	} {
		// A header never says who it is.
		r := &http.Request{RemoteAddr: remote, Header: http.Header{"X-Forwarded-For": {"198.51.100.1"}}}
		if got := callerOf(r); got != want {
			t.Errorf("callerOf(%s) = %v, want %v", remote, got, want)
		}
	}
}
