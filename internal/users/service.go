// Package users holds the accounts people log in with. For now it only finds
// the user behind an address, which is what storing received mail needs;
// passwords and the admin commands arrive with #7.
package users

import (
	"context"
	"strings"
)

// Service answers questions about users.
type Service struct {
	store *Store
}

// NewService returns a Service on store.
func NewService(store *Store) *Service {
	return &Service{store: store}
}

// IDsByAddress returns the user id of each address that belongs to a user,
// keyed by the address as it was given. An address without a user is left out.
//
// A disabled user is included: disabling stops the login, and mail that
// arrives meanwhile must be there when the user is enabled again.
func (s *Service) IDsByAddress(ctx context.Context, addresses []string) (map[string]int64, error) {
	lowered := make([]string, len(addresses))
	for i, address := range addresses {
		lowered[i] = strings.ToLower(address)
	}
	known, err := s.store.idsByAddress(ctx, lowered)
	if err != nil {
		return nil, err
	}

	ids := make(map[string]int64, len(known))
	for i, address := range addresses {
		if id, ok := known[lowered[i]]; ok {
			ids[address] = id
		}
	}
	return ids, nil
}
