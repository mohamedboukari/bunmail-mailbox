package imapserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"
)

const (
	// handshakeTimeout is how long a client may take to start the encryption.
	// The library would wait forever.
	handshakeTimeout = 10 * time.Second
	// acceptRetryWait is the pause after a connection could not be accepted,
	// for example because the process has too many files open.
	acceptRetryWait = time.Second
	// warningInterval keeps a flood of connections from flooding the log.
	warningInterval = time.Minute
)

// listener hands the library connections that are already encrypted.
//
// Every connection holds a slot from the moment it is accepted. The slot is
// given back here when the encryption fails, and by the session otherwise.
type listener struct {
	net.Listener
	tls    *tls.Config
	slots  chan struct{}
	ready  chan net.Conn
	stop   <-chan struct{}
	logger *slog.Logger
}

// Accept returns the next encrypted connection, and net.ErrClosed after the
// stop.
func (l *listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case <-l.stop:
		return nil, net.ErrClosed
	}
}

// run accepts connections until the listener is closed. It returns why.
func (l *listener) run(ctx context.Context) error {
	var lastWarning time.Time
	warn := func(msg string, args ...any) {
		if time.Since(lastWarning) >= warningInterval {
			lastWarning = time.Now()
			l.logger.WarnContext(ctx, msg, args...)
		}
	}
	for {
		conn, err := l.Listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("accept connections: %w", err)
		}
		if err != nil {
			warn("imap connection not accepted", "error", err)
			select {
			case <-time.After(acceptRetryWait):
			case <-ctx.Done():
			}
			continue
		}
		select {
		case l.slots <- struct{}{}:
			go l.encrypt(ctx, conn)
		default:
			_ = conn.Close() // Nothing was written that could be lost.
			warn("imap connection refused, too many are open", "limit", cap(l.slots), "remote", conn.RemoteAddr().String())
		}
	}
}

// encrypt does the TLS handshake and passes the connection on.
func (l *listener) encrypt(ctx context.Context, conn net.Conn) {
	encrypted := tls.Server(conn, l.tls)
	handshake, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	err := encrypted.HandshakeContext(handshake)
	if err == nil {
		select {
		case l.ready <- encrypted:
			return
		case <-ctx.Done():
		}
	}
	_ = conn.Close() // The handshake may have closed it already.
	<-l.slots
	// A port check connects and leaves, and a stop is no failure.
	if err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
		l.logger.WarnContext(ctx, "imap client did not start encryption", "remote", conn.RemoteAddr().String(), "error", err)
	}
}
