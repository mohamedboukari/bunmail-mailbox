package management

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	// maxWrong is how many wrong secrets one caller may send within lockTime
	// before it is refused for lockTime. The secret is far too long to guess:
	// this keeps the log readable, and shows a caller with an old secret.
	maxWrong = 10
	lockTime = time.Minute
	// maxCallers bounds the memory. More callers than this at once are no
	// operator, and forgetting them all costs nothing but a few log lines.
	maxCallers = 1000
)

// verdict is what guard says about a request.
type verdict int

const (
	accepted verdict = iota
	// wrong is a secret that is missing or not the right one.
	wrong
	// locks is the wrong one that starts a lock.
	locks
	// locked is a request, right or wrong, during a lock.
	locked
)

// guard decides who may use the API.
type guard struct {
	// digest is the hash of the secret. Comparing hashes takes the same time for
	// a secret of any length.
	digest [sha256.Size]byte
	now    func() time.Time

	mutex   sync.Mutex
	callers map[netip.Addr]strikes
}

// strikes are the wrong secrets of one caller.
type strikes struct {
	wrong int
	// until is when they are forgotten, and when a lock ends.
	until time.Time
}

func newGuard(secret string) *guard {
	return &guard{digest: sha256.Sum256([]byte(secret)), now: time.Now, callers: make(map[netip.Addr]strikes)}
}

// check decides about one request by its Authorization header. For a refusal
// because of a lock it also returns how long that goes on.
func (g *guard) check(caller netip.Addr, authorization string) (verdict, time.Duration) {
	scheme, secret, _ := strings.Cut(authorization, " ")
	digest := sha256.Sum256([]byte(secret))
	right := subtle.ConstantTimeCompare(digest[:], g.digest[:]) == 1 && strings.EqualFold(scheme, "Bearer")

	// Counting and looking are one step, so many requests at once do not get
	// more tries than one after the other.
	g.mutex.Lock()
	defer g.mutex.Unlock()
	now := g.now()
	entry := g.callers[caller]
	if !now.Before(entry.until) {
		entry = strikes{until: now.Add(lockTime)}
	}
	if entry.wrong >= maxWrong {
		return locked, entry.until.Sub(now)
	}
	if right {
		return accepted, 0
	}

	entry.wrong++
	result := wrong
	if entry.wrong == maxWrong {
		entry.until = now.Add(lockTime)
		result = locks
	}
	if _, known := g.callers[caller]; !known {
		g.makeRoom(now)
	}
	g.callers[caller] = entry
	return result, entry.until.Sub(now)
}

// makeRoom makes sure that one more caller fits in.
func (g *guard) makeRoom(now time.Time) {
	if len(g.callers) < maxCallers {
		return
	}
	for caller, entry := range g.callers {
		if !now.Before(entry.until) {
			delete(g.callers, caller)
		}
	}
	if len(g.callers) >= maxCallers {
		clear(g.callers)
	}
}

// callerOf returns the address a request comes from. Every address counts for
// itself, also in IPv6: the containers of a private network share a /64.
func callerOf(r *http.Request) netip.Addr {
	// It only fails for an address that is not valid, which then is the zero
	// Addr and shares its count.
	remote, _ := netip.ParseAddrPort(r.RemoteAddr)
	return remote.Addr().Unmap()
}
