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
)

// listener hands the library connections that are already encrypted.
//
// Every connection counts from the moment it is accepted. It is taken off the
// count here when the encryption fails, and by the session otherwise.
type listener struct {
	net.Listener
	tls         *tls.Config
	connections *connections
	ready       chan net.Conn
	stop        <-chan struct{}
	logger      *slog.Logger
	warner      *warner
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
	for {
		conn, err := l.Listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("accept connections: %w", err)
		}
		if err != nil {
			l.warner.warn(ctx, l.logger, "imap connection not accepted", "error", err)
			select {
			case <-time.After(acceptRetryWait):
			case <-ctx.Done():
			}
			continue
		}
		if err := l.connections.add(clientOf(conn)); err != nil {
			_ = conn.Close() // Nothing was written that could be lost.
			l.warner.warn(ctx, l.logger, "imap connection refused, "+err.Error(), "remote", conn.RemoteAddr().String())
			continue
		}
		go l.encrypt(ctx, conn)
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
	l.connections.remove(clientOf(conn))
	// A port check connects and leaves, and a stop is no failure.
	if err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
		l.warner.warn(ctx, l.logger, "imap client did not start encryption", "remote", conn.RemoteAddr().String(), "error", err)
	}
}
