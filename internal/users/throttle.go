package users

import (
	"hash/maphash"
	"net/netip"
	"sync"
	"time"
)

const (
	// maxWrongLogins is how many different wrong logins within wrongWindow lock
	// a client, for lockTime.
	maxWrongLogins = 10
	wrongWindow    = 15 * time.Minute
	lockTime       = 15 * time.Minute
	// repeatTime is how long a wrong login is refused without checking it again.
	// It is also how long one that has become right, because the user was enabled
	// again, may still be refused.
	repeatTime = 5 * time.Minute
	// maxClients limits the memory for clients with wrong logins.
	maxClients = 10_000
)

// throttle slows down the guessing of passwords. It counts the wrong logins of
// each client, and never those of an account: anybody could then lock users out
// of their own mail.
//
// The same wrong login counts once. A device that keeps trying a revoked
// password would otherwise lock every device behind the same address.
//
// The counts are only in memory, so a restart clears them.
type throttle struct {
	// seed keeps the numbers that stand for logins from being predictable.
	seed maphash.Seed

	mutex   sync.Mutex
	clients map[netip.Prefix]*wrongLogins
}

// wrongLogins is what is known about one client.
type wrongLogins struct {
	since time.Time
	// checked has the time each wrong login was last checked.
	checked map[uint64]time.Time
	// lockedUntil is zero when the client is not locked.
	lockedUntil time.Time
}

func newThrottle() *throttle {
	return &throttle{seed: maphash.MakeSeed(), clients: make(map[netip.Prefix]*wrongLogins)}
}

// attempt returns the number that stands for a login, so that no password is
// kept in memory.
func (t *throttle) attempt(address, password string) uint64 {
	return maphash.Comparable(t.seed, [2]string{address, password})
}

// before returns why a login is refused without checking it, or nil.
func (t *throttle) before(client netip.Prefix, attempt uint64) error {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	now := time.Now()
	known := t.known(client, now)
	if known == nil {
		return nil
	}
	if !known.lockedUntil.IsZero() {
		return &LockedError{Until: known.lockedUntil}
	}
	if checked, ok := known.checked[attempt]; ok && now.Sub(checked) < repeatTime {
		return ErrRepeatedLogin
	}
	return nil
}

// after takes the result of a check and returns the error for the login, or nil
// for a right one. A client that was locked during the check does not get the
// result, so guessing many passwords at the same moment does not help.
func (t *throttle) after(client netip.Prefix, attempt uint64, right bool) error {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	now := time.Now()
	known := t.known(client, now)
	if known != nil && !known.lockedUntil.IsZero() {
		return &LockedError{Until: known.lockedUntil}
	}
	if right {
		return nil
	}
	if known == nil {
		t.makeRoom(now)
		known = &wrongLogins{since: now, checked: make(map[uint64]time.Time, 1)}
		t.clients[client] = known
	}
	known.checked[attempt] = now
	if len(known.checked) < maxWrongLogins {
		return ErrBadLogin
	}
	known.lockedUntil = now.Add(lockTime)
	return &LockedError{Until: known.lockedUntil, Started: true}
}

// known returns what still counts about a client, or nil.
func (t *throttle) known(client netip.Prefix, now time.Time) *wrongLogins {
	known := t.clients[client]
	if known != nil && known.over(now) {
		delete(t.clients, client)
		return nil
	}
	return known
}

// over reports whether the lock, or the time to count in, has ended.
func (w *wrongLogins) over(now time.Time) bool {
	if w.lockedUntil.IsZero() {
		return now.Sub(w.since) >= wrongWindow
	}
	return !now.Before(w.lockedUntil)
}

// makeRoom removes what no longer counts when there are too many clients, and
// the oldest one when that is not enough.
func (t *throttle) makeRoom(now time.Time) {
	if len(t.clients) < maxClients {
		return
	}
	var oldest netip.Prefix
	var since time.Time
	for client, known := range t.clients {
		if known.over(now) {
			delete(t.clients, client)
		} else if since.IsZero() || known.since.Before(since) {
			oldest, since = client, known.since
		}
	}
	if len(t.clients) >= maxClients {
		delete(t.clients, oldest)
	}
}
