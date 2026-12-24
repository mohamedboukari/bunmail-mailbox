package mailboxes

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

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

// List returns the folders of a user, INBOX first and the others by name.
func (s *Service) List(ctx context.Context, userID int64) ([]Mailbox, error) {
	return s.store.list(ctx, userID)
}

// Status returns what a folder of the user holds, or ErrNoMailbox.
func (s *Service) Status(ctx context.Context, userID int64, name string) (Status, error) {
	// PostgreSQL refuses such text with an error, and no folder can have it.
	if !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return Status{}, ErrNoMailbox
	}
	return s.store.status(ctx, userID, name)
}
