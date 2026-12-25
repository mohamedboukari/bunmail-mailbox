// Package imapserver lets mail apps read their mailbox over IMAP. It
// translates between the go-imap library and the services, and holds no
// business logic and no SQL.
package imapserver

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"

	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

const (
	// maxConnections is how many clients may be connected at once. A mail app
	// opens about five for each account.
	maxConnections = 1000
	// drainTimeout is how long a stop waits for the sessions. It is longer than
	// byeTimeout, and with it stays under the 10 seconds Docker waits.
	drainTimeout = byeTimeout + time.Second
)

// Accounts is what the server needs from the users service.
type Accounts interface {
	// Authenticate returns users.ErrBadLogin for a login that is refused, and
	// any other error when it could not be checked.
	Authenticate(ctx context.Context, address, password string) (users.Login, error)
	// LoginActive reports whether a login would still be accepted.
	LoginActive(ctx context.Context, login users.Login) (bool, error)
}

// Folders is what the server needs from the mailboxes service.
type Folders interface {
	List(ctx context.Context, userID int64) ([]mailboxes.Mailbox, error)
	// Status returns mailboxes.ErrNoMailbox for a name that is no folder of
	// this user.
	Status(ctx context.Context, userID int64, name string) (mailboxes.Status, error)
}

// Messages is what the server needs from the messages service.
type Messages interface {
	UIDs(ctx context.Context, userID, mailboxID int64) ([]uint32, error)
	Get(ctx context.Context, userID, mailboxID int64, uids []uint32) ([]messages.Message, error)
	// Open returns messages.ErrDamaged when the bytes are not there any more.
	Open(ctx context.Context, message *messages.Message) (messages.Raw, error)
	// Save stores the bytes of a message as they arrive, and Append adds it to a
	// folder.
	Save(ctx context.Context, raw io.Reader) (messages.Blob, error)
	Append(ctx context.Context, userID, mailboxID int64, upload *messages.Upload) (uid uint32, err error)
	// ChangeFlags returns messages.ErrBadFlag or messages.ErrFlagLimit for flags
	// that are not accepted.
	ChangeFlags(ctx context.Context, userID, mailboxID int64, uids []uint32, change messages.FlagChange) (messages.FlagResult, error)
	Changes(ctx context.Context, userID, mailboxID, since int64) (messages.Changes, error)
	Deleted(ctx context.Context, userID, mailboxID int64) ([]uint32, error)
	Expunge(ctx context.Context, userID, mailboxID int64, uids []uint32) ([]uint32, error)
	Copy(ctx context.Context, userID, source, target int64, uids []uint32) (messages.Copied, error)
	Move(ctx context.Context, userID, source, target int64, uids []uint32) (messages.Copied, error)
}

// Services are the features the server gives access to.
type Services struct {
	Accounts Accounts
	Folders  Folders
	Messages Messages
}

// Server is the IMAP server.
type Server struct {
	services Services
	tls      *tls.Config
	// slots holds one item for each open connection.
	slots  chan struct{}
	logger *slog.Logger
}

// NewServer returns a Server with the certificate in the two PEM files. It
// fails when they cannot be used, because there is no unencrypted IMAP.
func NewServer(certFile, keyFile string, services Services, logger *slog.Logger) (*Server, error) {
	certificate, err := loadCertificate(certFile, keyFile, logger)
	if err != nil {
		return nil, err
	}
	return &Server{
		services: services,
		tls:      &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certificate.get},
		slots:    make(chan struct{}, maxConnections),
		logger:   logger,
	}, nil
}

// Serve answers the clients that connect to plain, which it closes, until ctx
// is cancelled. Then it says goodbye to every client and returns nil.
func (s *Server) Serve(ctx context.Context, plain net.Listener) error {
	serving, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	defer context.AfterFunc(serving, func() { _ = plain.Close() })()

	encrypted := &listener{
		Listener: plain,
		tls:      s.tls,
		slots:    s.slots,
		ready:    make(chan net.Conn),
		stop:     serving.Done(),
		logger:   s.logger,
	}
	go func() { stop(encrypted.run(serving)) }()

	library := goimap.New(&goimap.Options{
		NewSession: func(conn *goimap.Conn) (goimap.Session, *goimap.GreetingData, error) {
			return s.newSession(serving, conn), nil, nil
		},
		// SPECIAL-USE and CHILDREN are what List adds to a folder. UIDPLUS is
		// UID EXPUNGE, and the new UIDs in the answers of APPEND and COPY.
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {}, imap.CapSpecialUse: {}, imap.CapChildren: {}, imap.CapUIDPlus: {}, imap.CapMove: {},
		},
		Logger: libraryLogger{s.logger},
	})
	// It returns after a stop, whose reason this does not replace.
	stop(library.Serve(encrypted))

	if !s.drain() {
		s.logger.WarnContext(ctx, "imap sessions did not end in time", "open", len(s.slots))
	}
	// Closes whatever is left.
	_ = library.Close()
	if ctx.Err() != nil {
		return nil
	}
	return context.Cause(serving)
}

// drain waits until every connection has given its slot back.
func (s *Server) drain() bool {
	timeout := time.After(drainTimeout)
	for range cap(s.slots) {
		select {
		case s.slots <- struct{}{}:
		case <-timeout:
			return false
		}
	}
	return true
}
