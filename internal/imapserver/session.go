package imapserver

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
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

	// logins tells watch about the login.
	logins chan users.Login
	// login and open are only used by the commands.
	login users.Login
	// open is the selected folder, or nil.
	open *openFolder
}

// newSession starts the session of a client that holds a slot.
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
	<-s.server.slots
	return nil
}

// watch ends the session when the client does not log in, when the login stops
// being valid, and when the server stops.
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
	active, err := s.server.accounts.LoginActive(check, login)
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
	conn := s.conn.NetConn()
	if encrypted, ok := conn.(*tls.Conn); ok {
		conn = encrypted.NetConn()
	}
	force := time.AfterFunc(byeTimeout, func() { _ = conn.Close() })
	defer force.Stop()
	if err := s.conn.Bye(goodbye); err != nil {
		s.logger.DebugContext(ctx, "imap goodbye not sent", "error", err)
	}
}

// command returns the context for the work of one command.
func (s *session) command() (context.Context, context.CancelFunc) {
	return context.WithTimeout(s.ctx, commandTimeout)
}

// Login checks the address and the app password. The library also calls it for
// AUTHENTICATE PLAIN.
func (s *session) Login(address, password string) error {
	ctx, cancel := s.command()
	defer cancel()
	login, err := s.server.accounts.Authenticate(ctx, address, password)
	if errors.Is(err, users.ErrBadLogin) {
		s.logger.WarnContext(ctx, "imap login refused", "address", redact(address))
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

// Poll is called after each command, to report changes in the open folder.
func (*session) Poll(*goimap.UpdateWriter, bool) error {
	return nil
}

// Idle runs until the client ends it or the connection is closed.
func (*session) Idle(_ *goimap.UpdateWriter, stop <-chan struct{}) error {
	<-stop
	return nil
}

// errTryLater answers a command that failed for a reason of ours.
var errTryLater = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeUnavailable,
	Text: "Temporary problem, please try again later",
}

// redact prepares what a client sent as its address for the log.
func redact(address string) string {
	if len(address) > maxAddressLength {
		return "(too long)"
	}
	return logx.RedactEmail(address)
}
