package users

import (
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

var (
	office = netip.MustParsePrefix("192.0.2.1/32")
	hotel  = netip.MustParsePrefix("2001:db8:1:2::/64")
)

// try does what Authenticate does around a check. The right password is
// "right". It reports whether the password was checked.
func (t *throttle) try(client netip.Prefix, password string) (checked bool, err error) {
	attempt := t.attempt(alice, password)
	if err := t.before(client, attempt); err != nil {
		return false, err
	}
	return true, t.after(client, attempt, password == "right")
}

// guess tries count different wrong passwords and fails when one gets another
// answer than ErrBadLogin.
func guess(t *testing.T, limit *throttle, client netip.Prefix, count int) {
	t.Helper()
	for i := range count {
		if checked, err := limit.try(client, fmt.Sprintf("wrong at %v, %d", time.Now(), i)); !checked || err != ErrBadLogin { //nolint:errorlint // nothing may be added to it
			t.Fatalf("wrong login %d: checked = %t, error = %v", i+1, checked, err)
		}
	}
}

// wantLocked fails unless even the right password is refused, unchecked.
func wantLocked(t *testing.T, limit *throttle, client netip.Prefix, until time.Time) {
	t.Helper()
	checked, err := limit.try(client, "right")
	locked, ok := errors.AsType[*LockedError](err)
	if checked || !ok || locked.Started || !locked.Until.Equal(until) || errors.Is(err, ErrBadLogin) {
		t.Fatalf("right login: checked = %t, error = %#v, want locked until %v", checked, err, until)
	}
}

func wantRight(t *testing.T, limit *throttle, client netip.Prefix) {
	t.Helper()
	if checked, err := limit.try(client, "right"); !checked || err != nil {
		t.Fatalf("right login: checked = %t, error = %v", checked, err)
	}
}

func TestThrottleLocks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		limit := newThrottle()
		// The numbers are written out here, because the docs promise them.
		guess(t, limit, office, 9)
		// A right login neither locks nor clears the count.
		wantRight(t, limit, office)
		time.Sleep(time.Minute)

		checked, err := limit.try(office, "the last one")
		until := time.Now().Add(15 * time.Minute)
		if locked, ok := errors.AsType[*LockedError](err); !checked || !ok || !locked.Started || !locked.Until.Equal(until) {
			t.Fatalf("wrong login 10: checked = %t, error = %#v", checked, err)
		}
		wantLocked(t, limit, office, until)
		wantRight(t, limit, hotel)

		// Trying while locked does not make it longer.
		time.Sleep(lockTime - time.Nanosecond)
		wantLocked(t, limit, office, until)
		time.Sleep(time.Nanosecond)
		wantRight(t, limit, office)
		guess(t, limit, office, maxWrongLogins-1)
	})
}

func TestThrottleForgets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		limit := newThrottle()
		guess(t, limit, office, 1)
		time.Sleep(wrongWindow - time.Nanosecond)
		guess(t, limit, office, maxWrongLogins-2)
		time.Sleep(time.Nanosecond)
		guess(t, limit, office, maxWrongLogins-1)
	})
}

// A device with a revoked password goes on trying for days.
func TestThrottleCountsTheSameLoginOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		limit := newThrottle()
		for i := range 24 * 60 {
			checked, err := limit.try(office, "revoked")
			if !errors.Is(err, ErrBadLogin) || checked == errors.Is(err, ErrRepeatedLogin) {
				t.Fatalf("after %d minutes: checked = %t, error = %v", i, checked, err)
			}
			if checked != (i%5 == 0) {
				t.Fatalf("after %d minutes: checked = %t, want a check every 5 minutes", i, checked)
			}
			time.Sleep(time.Minute)
		}
		wantRight(t, limit, office)

		// The same password for another address is another login.
		if limit.attempt(alice, "revoked") == limit.attempt(bob, "revoked") || limit.attempt("a", "bc") == limit.attempt("ab", "c") {
			t.Error("two logins count as the same")
		}
	})
}

// Every one of many checks at the same moment ends after the lock began, except
// the first ones.
func TestThrottleHidesResultsOnceLocked(t *testing.T) {
	t.Parallel()

	limit := newThrottle()
	right := limit.attempt(alice, "right")
	if err := limit.before(office, right); err != nil {
		t.Fatalf("before() error = %v", err)
	}
	guess(t, limit, office, maxWrongLogins-1)
	last := limit.attempt(alice, "the last one")
	if locked, ok := errors.AsType[*LockedError](limit.after(office, last, false)); !ok || !locked.Started {
		t.Fatal("the client is not locked")
	}
	if locked, ok := errors.AsType[*LockedError](limit.after(office, right, true)); !ok || locked.Started {
		t.Error("the right password was confirmed to a locked client")
	}
	if locked, ok := errors.AsType[*LockedError](limit.after(office, last+1, false)); !ok || locked.Started {
		t.Error("the lock started twice")
	}
}

func TestThrottleLimitsItsMemory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		limit := newThrottle()
		number := func(i int) netip.Prefix {
			return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), 32)
		}
		for i := range maxClients {
			guess(t, limit, number(i), 1)
			time.Sleep(time.Millisecond)
		}
		// The oldest one makes room.
		guess(t, limit, office, 1)
		if len(limit.clients) != maxClients || limit.clients[number(0)] != nil || limit.clients[number(1)] == nil {
			t.Errorf("%d clients, want %d without the oldest", len(limit.clients), maxClients)
		}
		// And everybody whose time is over.
		time.Sleep(wrongWindow)
		guess(t, limit, hotel, 1)
		if len(limit.clients) != 1 {
			t.Errorf("%d clients after the window, want 1", len(limit.clients))
		}
	})
}
