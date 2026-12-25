package imapserver

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Why a connection is refused.
var (
	errTooMany           = errors.New("too many are open")
	errTooManyFromClient = errors.New("too many are open from this client")
)

// connections counts the open connections, in total and for each client.
type connections struct {
	// slots holds one item for each open connection.
	slots     chan struct{}
	perClient int

	mutex sync.Mutex
	open  map[netip.Prefix]int
}

func newConnections(total, perClient int) *connections {
	return &connections{slots: make(chan struct{}, total), perClient: perClient, open: make(map[netip.Prefix]int)}
}

// add counts a new connection, or returns why there is no place for it.
func (c *connections) add(client netip.Prefix) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.open[client] >= c.perClient {
		return errTooManyFromClient
	}
	select {
	case c.slots <- struct{}{}:
		c.open[client]++
		return nil
	default:
		return errTooMany
	}
}

// remove takes a connection off the count.
func (c *connections) remove(client netip.Prefix) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.open[client]--; c.open[client] == 0 {
		delete(c.open, client)
	}
	<-c.slots
}

// count returns how many connections are open.
func (c *connections) count() int { return len(c.slots) }

// drain waits until every connection was removed, and lets no new one in.
func (c *connections) drain() bool {
	timeout := time.After(drainTimeout)
	for range cap(c.slots) {
		select {
		case c.slots <- struct{}{}:
		case <-timeout:
			return false
		}
	}
	return true
}

// clientOf returns who is at the other end of a connection, as the limits count
// it: an IPv4 address, or the /64 network that one IPv6 user usually has.
func clientOf(conn net.Conn) netip.Prefix {
	remote, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return netip.Prefix{}
	}
	address := remote.AddrPort().Addr().Unmap()
	bits := 64
	if address.Is4() {
		bits = 32
	}
	// It only fails for an address that is not valid, which then is the zero
	// Prefix like above.
	client, _ := address.Prefix(bits)
	return client
}
