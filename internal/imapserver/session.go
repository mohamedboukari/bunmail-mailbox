package imapserver

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"

	"github.com/mohamedboukari/bunmail-mailbox/internal/logx"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

const (
	// loginTimeout is how long a client may stay without logging in.
	loginTimeout = time.Minute
	// loginCheckInterval is how often an open session is checked, so that it
	// is how long a session outlives a revoked password.
	loginCheckInterval = time.Minute
	// commandTimeout limits the work for one command.
	commandTimeout = 30 * time.Second
	// byeTimeout is how long a client may take to read the goodbye.
	byeTimeout = 3 * time.Second
	// maxWrongLogins is how many wrong logins end a connection.
	maxWrongLogins = 3
	// hangUpDelay is the time between the answer to a login that ends the
	// connection and the goodbye. The library writes the answer after Login has
	// returned, and the goodbye must not come first.
	hangUpDelay = time.Second
	// maxAddressLength is the longest an email address can be.
	maxAddressLength = 254
)

// errSessionOver is why the context of a session that has ended is cancelled.
var errSessionOver = errors.New("session is over")

// session is one connected client. The library runs its commands one after the
// other. Only watch runs beside them.
type session struct {
	unavailable

	server *Server
	conn   *goimap.Conn
	logger *slog.Logger
	start  time.Time

	// ctx is cancelled when the session is over or the server stops. It is
	// here because the library passes none to the commands.
	ctx    context.Context
	cancel context.CancelCauseFunc

	// logins tells watch about the login, and hangUp about the refused one that
	// ends the connection.
	logins chan users.Login
	hangUp chan struct{}
	// client, wrong, refusal, login and open are only used by the commands.
	client netip.Prefix
	// wrong counts the wrong logins. After too many, refusal is the answer to
	// every further one.
	wrong   int
	refusal error
	login   users.Login
	// mutex guards open. The library runs one command after the other, but when
	// a client ends IDLE with something else than DONE, it goes on while Idle
	// may still be at work.
	mutex sync.Mutex
	// open is the selected folder, or nil.
	open *openFolder
}

// newSession starts the session of a connection that is counted.
func (s *Server) newSession(ctx context.Context, conn *goimap.Conn) *session {
	ctx, cancel := context.WithCancelCause(ctx)
	created := &session{
		server: s,
		conn:   conn,
		logger: s.logger.With("remote", conn.NetConn().RemoteAddr().String()),
		start:  time.Now(),
		ctx:    ctx,
		cancel: cancel,
		logins: make(chan users.Login, 1),
		hangUp: make(chan struct{}, 1),
		client: clientOf(conn.NetConn()),
	}
	go created.watch(ctx)
	return created
}

// Close is called by the library, once, when the connection is over.
func (s *session) Close() error {
	s.cancel(errSessionOver)
	if s.login.UserID != 0 {
		s.logger.InfoContext(s.ctx, "imap session closed", "user_id", s.login.UserID, "duration_ms", time.Since(s.start).Milliseconds())
	}
	s.server.connections.remove(s.client)
	return nil
}

// watch ends the session when the client does not log in or fails too often,
// when the login stops being valid, and when the server stops.
func (s *session) watch(ctx context.Context) {
	timeout := time.NewTimer(loginTimeout)
	defer timeout.Stop()
	var login users.Login
	select {
	case <-ctx.Done():
		s.stopped(ctx)
		return
	case <-timeout.C:
		s.end(ctx, "Too slow to log in")
		return
	case <-s.hangUp:
		select {
		case <-ctx.Done():
			s.stopped(ctx)
		case <-time.After(hangUpDelay):
			s.end(ctx, "Too many failed logins")
		}
		return
	case login = <-s.logins:
	}

	ticker := time.NewTicker(loginCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stopped(ctx)
			return
		case <-ticker.C:
			if !s.stillAllowed(ctx, login) {
				s.end(ctx, "This login is no longer valid")
				return
			}
		}
	}
}

// stopped says goodbye when it was the server that stopped.
func (s *session) stopped(ctx context.Context) {
	if !errors.Is(context.Cause(ctx), errSessionOver) {
		s.end(ctx, "The server is stopping, please reconnect")
	}
}

// stillAllowed reports whether the login is still valid. When that cannot be
// checked the session goes on: a database that is down would otherwise throw
// everybody out.
func (s *session) stillAllowed(ctx context.Context, login users.Login) bool {
	check, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	active, err := s.server.services.Accounts.LoginActive(check, login)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.ErrorContext(ctx, "imap login not checked again", "user_id", login.UserID, "error", err)
		}
		return true
	}
	if !active {
		s.logger.InfoContext(ctx, "imap session ended, its login was withdrawn", "user_id", login.UserID)
	}
	return active
}

// end says goodbye and closes the connection, which makes the library call
// Close.
func (s *session) end(ctx context.Context, goodbye string) {
	// The goodbye waits for its turn to write, and a client that does not read
	// could delay it for long. Closing below TLS does not wait for anything.
	force := time.AfterFunc(byeTimeout, s.drop)
	defer force.Stop()
	if err := s.conn.Bye(goodbye); err != nil {
		s.logger.DebugContext(ctx, "imap goodbye not sent", "error", err)
	}
}

// command returns the context for the work of one command.
func (s *session) command() (context.Context, context.CancelFunc) {
	return context.WithTimeout(s.ctx, commandTimeout)
}

// drop closes the connection without a goodbye.
func (s *session) drop() {
	conn := s.conn.NetConn()
	if encrypted, ok := conn.(*tls.Conn); ok {
		conn = encrypted.NetConn()
	}
	_ = conn.Close() // It may be closed already.
}

// Login checks the address and the app password. The library also calls it for
// AUTHENTICATE PLAIN.
func (s *session) Login(address, password string) error {
	if s.refusal != nil {
		return s.refusal
	}
	ctx, cancel := s.command()
	defer cancel()
	login, err := s.server.services.Accounts.Authenticate(ctx, s.client, address, password)
	if locked, ok := errors.AsType[*users.LockedError](err); ok {
		if locked.Started {
			s.logger.WarnContext(ctx, "imap client locked after too many wrong logins", "address", redact(address), "client", s.client.String(), "until", locked.Until)
		} else {
			s.server.warner.warn(ctx, s.logger, "imap login refused, the client is locked", "address", redact(address), "until", locked.Until)
		}
		return s.refuseAll(errLocked)
	}
	if errors.Is(err, users.ErrBadLogin) {
		if errors.Is(err, users.ErrRepeatedLogin) {
			s.server.warner.warn(ctx, s.logger, "imap login refused again, nothing changed", "address", redact(address))
		} else {
			s.logger.WarnContext(ctx, "imap login refused", "address", redact(address))
		}
		if s.wrong++; s.wrong >= maxWrongLogins {
			return s.refuseAll(goimap.ErrAuthFailed)
		}
		return goimap.ErrAuthFailed
	}
	if err != nil {
		if s.ctx.Err() == nil {
			s.logger.ErrorContext(ctx, "imap login not checked", "address", redact(address), "error", err)
		}
		// Not "wrong password", which makes a mail app ask for a new one.
		return errTryLater
	}
	s.login = login
	s.logger.InfoContext(ctx, "imap login", "user_id", login.UserID)
	s.logins <- login
	return nil
}

// refuseAll ends the connection soon, and until then answers every login with
// answer. It returns answer.
func (s *session) refuseAll(answer error) error {
	s.refusal = answer
	s.hangUp <- struct{}{}
	return answer
}

// errTryLater answers a command that failed for a reason of ours.
var errTryLater = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeUnavailable,
	Text: "Temporary problem, please try again later",
}

// errLocked answers a login from a client with too many wrong ones. It is not
// "wrong password": the password may be right.
var errLocked = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeUnavailable,
	Text: "Too many failed logins from your network, please try again later",
}

// redact prepares what a client sent as its address for the log.
func redact(address string) string {
	if len(address) > maxAddressLength {
		return "(too long)"
	}
	return logx.RedactEmail(address)
}
