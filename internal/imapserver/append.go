package imapserver

import (
	"errors"
	"io"
	"net"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// maxUploadSize is the largest message a client can store. BunMail sends up to
// about 35 MB at its highest setting, and a copy of all of that has to fit.
const maxUploadSize = 36 << 20

// errTryCreate answers an APPEND to a folder that does not exist. The code
// tells the client that it could create it first.
var errTryCreate = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeTryCreate,
	Text: "No such mailbox",
}

// AppendLimit makes the library refuse larger messages before they are sent.
func (*session) AppendLimit() uint32 { return maxUploadSize }

// Append stores a message in a folder, usually one that was just sent, or a
// draft. The library reports it to the client when that folder is open.
func (s *session) Append(name string, literal imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	from := &steadyReader{conn: s.conn.NetConn(), from: literal, left: literal.Size()}
	data, err := s.upload(name, from, options)
	if err != nil {
		// The client sends the whole message, whatever the answer will be. When
		// the rest does not come, the library ends the connection.
		_, _ = io.Copy(io.Discard, from)
	}
	return data, err
}

func (s *session) upload(name string, from *steadyReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	start := time.Now()
	folder, err := s.status("APPEND", name)
	if errors.Is(err, errNoMailbox) {
		return nil, errTryCreate
	}
	if err != nil {
		return nil, err
	}
	blob, err := s.server.services.Messages.Save(s.ctx, from)
	if from.err != nil {
		return nil, from.err
	}
	if err != nil {
		return nil, s.failed(s.ctx, "APPEND", err)
	}

	// The time limit of a command begins here: the upload has its own.
	ctx, cancel := s.command()
	defer cancel()
	message := &messages.Upload{Blob: blob, Date: options.Time}
	for _, flag := range options.Flags {
		message.Flags = append(message.Flags, string(flag))
	}
	uid, err := s.server.services.Messages.Append(ctx, s.login.UserID, folder.ID, message)
	if err != nil {
		return nil, s.failed(ctx, "APPEND", err)
	}
	s.logger.InfoContext(ctx, "imap message stored", "user_id", s.login.UserID, "mailbox_id", folder.ID, "uid", uid, "size", blob.Size, "duration_ms", time.Since(start).Milliseconds())
	return &imap.AppendData{UID: imap.UID(uid), UIDValidity: folder.UIDValidity}, nil
}

// steadyReader gives the client stallTimeout for each piece of an upload, and
// remembers when the client was the one who failed.
type steadyReader struct {
	conn net.Conn
	from io.Reader
	// left is how much the client still has to send. The library reports the
	// end of the connection like the end of the message, so half a message
	// would look complete.
	left int64
	err  error
}

func (r *steadyReader) Read(piece []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.err = r.conn.SetReadDeadline(time.Now().Add(stallTimeout)); r.err != nil {
		return 0, r.err
	}
	n, err := r.from.Read(piece)
	r.left -= int64(n)
	switch {
	case errors.Is(err, io.EOF) && r.left == 0:
		return n, io.EOF
	case errors.Is(err, io.EOF):
		r.err = io.ErrUnexpectedEOF
	default:
		r.err = err
	}
	return n, r.err
}
