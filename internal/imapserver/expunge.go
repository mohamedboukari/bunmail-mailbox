package imapserver

import (
	"slices"

	"github.com/emersion/go-imap/v2"
	goimap "github.com/emersion/go-imap/v2/imapserver"
)

// Expunge removes the messages with the flag \Deleted for good. It answers
// EXPUNGE, and UID EXPUNGE with a set. CLOSE calls it too, with a writer that
// tells the client nothing.
//
// Like STORE it goes in steps, and the ones before a failure stay.
func (s *session) Expunge(w *goimap.ExpungeWriter, set *imap.UIDSet) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.open.readOnly {
		return errReadOnly
	}
	// Only what the client knows about. A message that it was never told of
	// could not be reported to it as removed either.
	known := s.open.uids
	if set != nil {
		if imap.IsSearchRes(*set) {
			return errNotAvailable
		}
		known = s.open.in(*set)
	}

	ctx, cancel := s.command()
	defer cancel()
	marked, err := s.server.services.Messages.Deleted(ctx, s.login.UserID, s.open.id)
	if err != nil {
		return s.failed(ctx, "EXPUNGE", err)
	}
	marked = slices.DeleteFunc(marked, func(uid uint32) bool {
		_, found := slices.BinarySearch(known, uid)
		return !found
	})
	for batch := range slices.Chunk(marked, batchSize) {
		if err := s.expunge(w, batch); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) expunge(w *goimap.ExpungeWriter, uids []uint32) error {
	ctx, cancel := s.command()
	defer cancel()
	removed, err := s.server.services.Messages.Expunge(ctx, s.login.UserID, s.open.id, uids)
	if err != nil {
		return s.failed(ctx, "EXPUNGE", err)
	}
	// There is no way back, so somebody may ask later where a message went.
	s.logger.InfoContext(ctx, "imap messages removed", "user_id", s.login.UserID, "mailbox_id", s.open.id, "count", len(removed))
	return s.open.remove(removed, w.WriteExpunge)
}

// remove takes messages out of the list and reports each with its number. The
// last one goes first, because the numbers behind a removed message change.
func (f *openFolder) remove(gone []uint32, report func(number uint32) error) error {
	for _, uid := range slices.Backward(gone) {
		if err := report(f.number(uid)); err != nil {
			return err // The connection is broken.
		}
	}
	f.uids = slices.DeleteFunc(f.uids, func(uid uint32) bool {
		_, found := slices.BinarySearch(gone, uid)
		return found
	})
	return nil
}
