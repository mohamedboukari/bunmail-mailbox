package imapserver

import (
	"errors"
	"io"
	"net"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"

	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

const (
	// batchSize is how many messages are looked up at once, so that a command
	// for a whole folder neither holds everything in memory nor keeps a
	// database connection while a slow client reads.
	batchSize = 1000
	// stallTimeout is how long a client may take for the next piece of a
	// message. A large attachment on a slow line can take as long as it needs,
	// while the library would give up after five minutes.
	stallTimeout = time.Minute
)

// errDamaged answers a FETCH in which a message could not be read. The others
// have been sent.
var errDamaged = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeCorruption,
	Text: "A message is damaged and cannot be read",
}

// Poll is called after each command, and tells the client about new messages.
func (s *session) Poll(w *goimap.UpdateWriter, _ bool) error {
	if s.open == nil {
		return nil
	}
	ctx, cancel := s.command()
	defer cancel()
	added, err := s.server.services.Messages.UIDs(ctx, s.login.UserID, s.open.id, s.open.last())
	if err != nil {
		// The command itself has worked, and an error here would end the
		// connection. The next command looks again.
		_ = s.failed(ctx, "look for new mail", err)
		return nil
	}
	if len(added) == 0 {
		return nil
	}
	s.open.uids = append(s.open.uids, added...)
	return w.WriteNumMessages(s.open.count())
}

// Fetch answers FETCH and UID FETCH.
func (s *session) Fetch(w *goimap.FetchWriter, set imap.NumSet, options *imap.FetchOptions) error {
	if imap.IsSearchRes(set) || !fetchable(options) {
		return errNotAvailable
	}
	var uids []uint32
	for i, uid := range s.open.uids {
		if s.open.contains(set, i) {
			uids = append(uids, uid)
		}
	}

	damaged := false
	for batch := range slices.Chunk(uids, batchSize) {
		found, err := s.get("FETCH", batch)
		if err != nil {
			return err
		}
		for i := range found {
			err := s.writeMessage(w, &found[i], options)
			if errors.Is(err, messages.ErrDamaged) {
				s.logger.ErrorContext(s.ctx, "imap message is damaged", "user_id", s.login.UserID, "mailbox_id", s.open.id, "uid", found[i].UID, "error", err)
				damaged = true
				continue
			}
			if err != nil {
				return err
			}
		}
	}
	if damaged {
		return errDamaged
	}
	return nil
}

// fetchable reports whether everything asked for can be answered. The parts of
// a message come with the second half of #9.
func fetchable(options *imap.FetchOptions) bool {
	if options.Envelope || options.BodyStructure != nil || len(options.BinarySection) > 0 || len(options.BinarySectionSize) > 0 {
		return false
	}
	return !slices.ContainsFunc(options.BodySection, func(section *imap.FetchItemBodySection) bool {
		return len(section.Part) > 0 || section.Specifier != imap.PartSpecifierNone
	})
}

// contains reports whether the message at place i of the list is in the set.
func (f *openFolder) contains(set imap.NumSet, i int) bool {
	// "*" is the last message, and so is a range like 50:* in a folder with 10.
	if i == len(f.uids)-1 && set.Dynamic() {
		return true
	}
	switch set := set.(type) {
	case imap.SeqSet:
		return set.Contains(uint32(i) + 1) //nolint:gosec // See count.
	case imap.UIDSet:
		return set.Contains(imap.UID(f.uids[i]))
	default:
		return false
	}
}

// get looks up messages of the open folder.
func (s *session) get(command string, uids []uint32) ([]messages.Message, error) {
	ctx, cancel := s.command()
	defer cancel()
	found, err := s.server.services.Messages.Get(ctx, s.login.UserID, s.open.id, uids)
	if err != nil {
		return nil, s.failed(ctx, command, err)
	}
	return found, nil
}

// writeMessage sends what was asked for about one message.
func (s *session) writeMessage(w *goimap.FetchWriter, message *messages.Message, options *imap.FetchOptions) error {
	var raw messages.Raw
	if len(options.BodySection) > 0 {
		// Before anything is sent, because an answer cannot be taken back.
		ctx, cancel := s.command()
		defer cancel()
		var err error
		raw, err = s.server.services.Messages.Open(ctx, message)
		if errors.Is(err, messages.ErrDamaged) {
			return err
		}
		if err != nil {
			return s.failed(ctx, "FETCH", err)
		}
		defer func() { _ = raw.Close() }() // It was only read.
	}

	place, _ := slices.BinarySearch(s.open.uids, message.UID)
	answer := w.CreateMessage(uint32(place) + 1) //nolint:gosec // See count.
	if options.UID {
		answer.WriteUID(imap.UID(message.UID))
	}
	if options.Flags {
		flags := make([]imap.Flag, len(message.Flags))
		for i, flag := range message.Flags {
			flags[i] = imap.Flag(flag)
		}
		answer.WriteFlags(flags)
	}
	if options.InternalDate {
		answer.WriteInternalDate(message.InternalDate.UTC())
	}
	if options.RFC822Size {
		answer.WriteRFC822Size(message.Size)
	}
	var failure error
	for _, section := range options.BodySection {
		if failure = s.writeBody(answer, section, raw, message); failure != nil {
			break
		}
	}
	return errors.Join(failure, answer.Close())
}

// writeBody streams a message, or the part of it that was asked for.
func (s *session) writeBody(answer *goimap.FetchResponseWriter, section *imap.FetchItemBodySection, raw io.ReaderAt, message *messages.Message) error {
	offset, size := int64(0), message.Size
	if partial := section.Partial; partial != nil {
		offset = min(partial.Offset, message.Size)
		size = min(partial.Size, message.Size-offset)
	}
	literal := answer.WriteBodySection(section, size)
	to := &steadyWriter{conn: s.conn.NetConn(), to: literal}
	sent, err := io.Copy(to, io.NewSectionReader(raw, offset, size))
	if err == nil && sent == size {
		return literal.Close()
	}

	// The client was promised more bytes. Whatever is sent next, even an error,
	// it would take for the rest of the message and might keep for good. So the
	// connection has to end here.
	if to.err == nil {
		s.logger.ErrorContext(s.ctx, "imap message cut short, connection closed", "user_id", s.login.UserID, "mailbox_id", s.open.id, "uid", message.UID, "sent", sent, "size", size, "error", err)
	}
	s.drop()
	_ = literal.Close() // Reports the missing bytes once more.
	return net.ErrClosed
}

// steadyWriter gives the client stallTimeout for each piece, and remembers when
// the client was the one who failed.
type steadyWriter struct {
	conn net.Conn
	to   io.Writer
	err  error
}

func (w *steadyWriter) Write(piece []byte) (int, error) {
	if w.err = w.conn.SetWriteDeadline(time.Now().Add(stallTimeout)); w.err != nil {
		return 0, w.err
	}
	var n int
	n, w.err = w.to.Write(piece)
	return n, w.err
}
