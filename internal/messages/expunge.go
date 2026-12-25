package messages

import "context"

// Deleted returns the messages in a folder of the user that a client marked
// with `\Deleted`, by ascending UID. They are there until Expunge removes them.
func (s *Service) Deleted(ctx context.Context, userID, mailboxID int64) ([]uint32, error) {
	return s.store.deleted(ctx, userID, mailboxID)
}

// Expunge removes messages from a folder of the user, for good, and returns
// which ones by ascending UID. One without `\Deleted` stays: another device may
// have taken the flag away since the caller looked. The raw bytes stay in the
// blob store, because other users can have the same message.
func (s *Service) Expunge(ctx context.Context, userID, mailboxID int64, uids []uint32) ([]uint32, error) {
	removed, err := s.store.expunge(ctx, userID, mailboxID, uids)
	if len(removed) > 0 {
		s.watchers.changed(userID)
	}
	return removed, err
}
