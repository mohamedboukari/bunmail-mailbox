package messages

import "context"

// Copied tells which messages were copied or moved, and their UIDs in the
// target folder: the one at the same place. Both are in ascending order.
type Copied struct {
	Source, Target []uint32
}

// Copy adds copies of messages to a folder of the same user: of all of them,
// or of none when it fails. A message that does not exist is left out. A copy
// has the same flags and date, and the same raw bytes in the blob store.
func (s *Service) Copy(ctx context.Context, userID, source, target int64, uids []uint32) (Copied, error) {
	copied, err := s.store.copy(ctx, userID, source, target, uids)
	if len(copied.Source) > 0 {
		s.watchers.changed(userID)
	}
	return copied, err
}

// Move is like Copy, and the messages are gone from the source folder. At no
// moment is one in both folders or in none.
func (s *Service) Move(ctx context.Context, userID, source, target int64, uids []uint32) (Copied, error) {
	copied, err := s.store.move(ctx, userID, source, target, uids)
	if len(copied.Source) > 0 {
		s.watchers.changed(userID)
	}
	return copied, err
}
