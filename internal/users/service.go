package users

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/argon2"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
)

// Folders is what users needs from the mailboxes service.
type Folders interface {
	CreateStandard(ctx context.Context, tx pgx.Tx, userID int64) error
}

// Service manages accounts and checks logins.
type Service struct {
	store   *Store
	folders Folders
	hasher  *hasher
	// throttle is asked before and after each check of a password.
	throttle *throttle
	// generate makes the label and the secret of a new app password.
	generate func() (label, secret string)
}

// NewService returns a Service on store.
func NewService(store *Store, folders Folders) *Service {
	return &Service{store: store, folders: folders, hasher: newHasher(argon2.IDKey), throttle: newThrottle(), generate: newAppPassword}
}

// Create adds a user with the standard folders. They cannot log in before they
// have an app password.
func (s *Service) Create(ctx context.Context, address string) (User, error) {
	address, err := cleanAddress(address)
	if err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	user, err := s.store.create(ctx, address, s.folders.CreateStandard)
	if err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	return user, nil
}

// List returns every user, sorted by address.
func (s *Service) List(ctx context.Context) ([]User, error) {
	return s.store.list(ctx)
}

// Disable stops the logins of a user. Their mail stays and new mail is still
// stored. Disabling twice is no error.
func (s *Service) Disable(ctx context.Context, address string) error {
	address, err := cleanAddress(address)
	if err != nil {
		return fmt.Errorf("disable user: %w", err)
	}
	if err := s.store.setStatus(ctx, address, "disabled"); err != nil {
		return fmt.Errorf("disable user: %w", err)
	}
	return nil
}

// Enable lets a disabled user log in again, with the same app passwords.
func (s *Service) Enable(ctx context.Context, address string) error {
	address, err := cleanAddress(address)
	if err != nil {
		return fmt.Errorf("enable user: %w", err)
	}
	if err := s.store.setStatus(ctx, address, "active"); err != nil {
		return fmt.Errorf("enable user: %w", err)
	}
	return nil
}

// Delete removes a user with their app passwords, folders and messages. It
// cannot be undone. The files of the messages stay in the blob store, where
// another user may still need them.
func (s *Service) Delete(ctx context.Context, address string) error {
	address, err := cleanAddress(address)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if err := s.store.delete(ctx, address); err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	return nil
}

// userID finds a user by the address an operator typed.
func (s *Service) userID(ctx context.Context, address string) (int64, error) {
	address, err := cleanAddress(address)
	if err != nil {
		return 0, err
	}
	return s.store.userID(ctx, address)
}

// AddAppPassword creates a password for one device and returns it. Only its
// hash is stored, so this is the one time it can be shown.
func (s *Service) AddAppPassword(ctx context.Context, address, name string) (bunmail.Secret, error) {
	name, err := cleanName(name)
	if err != nil {
		return "", fmt.Errorf("add app password: %w", err)
	}
	userID, err := s.userID(ctx, address)
	if err != nil {
		return "", fmt.Errorf("add app password: %w", err)
	}

	for {
		label, secret := s.generate()
		hash, err := s.hasher.hash(ctx, secret)
		if err != nil {
			return "", fmt.Errorf("add app password: %w", err)
		}
		err = s.store.addAppPassword(ctx, userID, name, label, hash)
		if errors.Is(err, errLabelTaken) {
			// One in a million for each password the user has.
			continue
		}
		if err != nil {
			return "", fmt.Errorf("add app password: %w", err)
		}
		return bunmail.Secret(formatAppPassword(label, secret)), nil
	}
}

// AppPasswords returns the app passwords of a user, oldest first and revoked
// ones included.
func (s *Service) AppPasswords(ctx context.Context, address string) ([]AppPassword, error) {
	userID, err := s.userID(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("list app passwords: %w", err)
	}
	return s.store.appPasswords(ctx, userID)
}

// RevokeAppPassword stops the live app password with this name from working.
func (s *Service) RevokeAppPassword(ctx context.Context, address, name string) error {
	name, err := cleanName(name)
	if err != nil {
		return fmt.Errorf("revoke app password: %w", err)
	}
	userID, err := s.userID(ctx, address)
	if err != nil {
		return fmt.Errorf("revoke app password: %w", err)
	}
	if err := s.store.revokeAppPassword(ctx, userID, name); err != nil {
		return fmt.Errorf("revoke app password: %w", err)
	}
	return nil
}

// Authenticate checks a login from client, which is an IPv4 address or an IPv6
// network. Every login that is wrong gets the same ErrBadLogin after the same
// work: one query and one hash, also for an address that does not exist.
//
// Two kinds are refused without any work: the same wrong login again within a
// few minutes, with ErrRepeatedLogin, and every login from a client with too
// many wrong ones, with a *LockedError. Any other error means the login could
// not be checked, which is not counted.
func (s *Service) Authenticate(ctx context.Context, client netip.Prefix, address, password string) (Login, error) {
	attempt := s.throttle.attempt(address, password)
	if err := s.throttle.before(client, attempt); err != nil {
		return Login{}, err
	}

	// What cannot be right goes on as empty text, which matches no row.
	address, err := cleanAddress(address)
	if err != nil {
		address = ""
	}
	label, secret, _ := parseAppPassword(password)

	login, hash, err := s.store.findLogin(ctx, address, label)
	if err != nil {
		return Login{}, fmt.Errorf("check login: %w", err)
	}
	ok, err := s.hasher.matches(ctx, secret, hash)
	if err != nil {
		return Login{}, fmt.Errorf("check login: %w", err)
	}
	if err := s.throttle.after(client, attempt, ok); err != nil {
		return Login{}, err
	}
	if err := s.store.markUsed(ctx, login.AppPasswordID); err != nil {
		return Login{}, fmt.Errorf("check login: %w", err)
	}
	return login, nil
}

// LoginActive reports whether a login would still be accepted: the user is not
// disabled or deleted, and the app password is not revoked.
func (s *Service) LoginActive(ctx context.Context, login Login) (bool, error) {
	return s.store.loginActive(ctx, login)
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
