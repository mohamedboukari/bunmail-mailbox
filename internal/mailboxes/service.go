package mailboxes

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Service manages the folders of users.
type Service struct {
	store *Store
}

// NewService returns a Service on store.
func NewService(store *Store) *Service {
	return &Service{store: store}
}

// CreateStandard gives a new user the standard folders. It works inside the
// transaction that creates the user, because a user without an INBOX cannot
// receive mail and must never exist.
func (s *Service) CreateStandard(ctx context.Context, tx pgx.Tx, userID int64) error {
	if err := s.store.create(ctx, tx, userID, standardFolders); err != nil {
		return fmt.Errorf("create standard folders: %w", err)
	}
	return nil
}
