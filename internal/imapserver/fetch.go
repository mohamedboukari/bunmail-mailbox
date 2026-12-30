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

// Fetch answers FETCH and UID FETCH.
func (s *session) Fetch(w *goimap.FetchWriter, set imap.NumSet, options *imap.FetchOptions) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if imap.IsSearchRes(set) || len(options.BinarySection)+len(options.BinarySectionSize) > 0 {
		return errNotAvailable
	}
	damaged := false
	for batch := range slices.Chunk(s.open.in(set), batchSize) {
		found, err := s.get("FETCH", batch)
		if err != nil {
			return err
		}
		for i := range found {
			err := s.sendMessage(w, &found[i], options)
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

// in returns the UIDs of the messages in a set.
func (f *openFolder) in(set imap.NumSet) []uint32 {
	var uids []uint32
	for i, uid := range f.uids {
		if f.contains(set, i) {
			uids = append(uids, uid)
		}
	}
	return uids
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

// sendMessage sends what was asked for about one message.
func (s *session) sendMessage(w *goimap.FetchWriter, message *messages.Message, options *imap.FetchOptions) error {
	var content content
	if len(options.BodySection) > 0 || options.Envelope || options.BodyStructure != nil {
		// Before anything is sent, because an answer cannot be taken back.
		ctx, cancel := s.command()
		defer cancel()
		raw, err := s.server.services.Messages.Open(ctx, message)
		if err == nil {
			defer func() { _ = raw.Close() }() // It was only read.
			content, err = readContent(raw, message.Size, options)
		}
		if errors.Is(err, messages.ErrDamaged) || errors.Is(err, errTooMuchHeader) {
			return err
		}
		if err != nil {
			return s.failed(ctx, "FETCH", err)
		}
	}

	// Only now, because a message that cannot be read was not read.
	withFlags := options.Flags
	if marksSeen(options.BodySection) && s.markSeen(message) {
		withFlags = true
	}

	answer := w.CreateMessage(s.open.number(message.UID))
	if options.UID {
		answer.WriteUID(imap.UID(message.UID))
	}
	if withFlags {
		answer.WriteFlags(imapFlags(message.Flags))
	}
	if options.InternalDate {
		answer.WriteInternalDate(message.InternalDate.UTC())
	}
	if options.RFC822Size {
		answer.WriteRFC822Size(message.Size)
	}
	if options.Envelope {
		answer.WriteEnvelope(content.envelope)
	}
	if options.BodyStructure != nil {
		answer.WriteBodyStructure(content.structure)
	}
	var failure error
	for i, section := range options.BodySection {
		if failure = s.sendSection(answer, section, content.sections[i], message); failure != nil {
			break
		}
	}
	return errors.Join(failure, answer.Close())
}

// sendSection streams a section, or the range of it that was asked for.
func (s *session) sendSection(answer *goimap.FetchResponseWriter, section *imap.FetchItemBodySection, content *io.SectionReader, message *messages.Message) error {
	offset, size := int64(0), content.Size()
	if partial := section.Partial; partial != nil {
		offset = min(partial.Offset, size)
		size = min(partial.Size, size-offset)
	}
	literal := answer.WriteBodySection(section, size)
	to := &steadyWriter{conn: s.conn.NetConn(), to: literal}
	sent, err := io.Copy(to, io.NewSectionReader(content, offset, size))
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
