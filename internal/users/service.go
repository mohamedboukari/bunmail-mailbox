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
	// keys is nil for a command that neither creates nor revokes one.
	keys   SendingKeys
	hasher *hasher
	// throttle is asked before and after each check of a password.
	throttle *throttle
	// generate makes the label and the secret of a new app password.
	generate func() (label, secret string)
}

// NewService returns a Service on store.
func NewService(store *Store, folders Folders, keys SendingKeys) *Service {
	return &Service{store: store, folders: folders, keys: keys, hasher: newHasher(argon2.IDKey), throttle: newThrottle(), generate: newAppPassword}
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

// Disable stops the logins of a user and revokes their sending keys. Their mail
// stays and new mail is still stored. Disabling twice is no error.
//
// The user is disabled also when the error is ErrKeyStillWorks.
func (s *Service) Disable(ctx context.Context, address string) error {
	user, err := s.user(ctx, address)
	if err != nil {
		return fmt.Errorf("disable user: %w", err)
	}
	_, err = s.DisableID(ctx, user.ID)
	return err
}

// DisableID is Disable for the user with this id, and returns them.
func (s *Service) DisableID(ctx context.Context, userID int64) (User, error) {
	user, err := s.store.setStatus(ctx, userID, "disabled")
	if err != nil {
		return User{}, fmt.Errorf("disable user: %w", err)
	}
	if err := s.revokeUnusedKeysNow(ctx); err != nil {
		return user, fmt.Errorf("disable user: %w", err)
	}
	return user, nil
}

// Enable lets a disabled user log in again, with the same app passwords. To
// send, their devices need RenewSendingKey: BunMail cannot revive a revoked key.
func (s *Service) Enable(ctx context.Context, address string) error {
	user, err := s.user(ctx, address)
	if err != nil {
		return fmt.Errorf("enable user: %w", err)
	}
	_, err = s.EnableID(ctx, user.ID)
	return err
}

// EnableID is Enable for the user with this id, and returns them.
func (s *Service) EnableID(ctx context.Context, userID int64) (User, error) {
	user, err := s.store.setStatus(ctx, userID, "active")
	if err != nil {
		return User{}, fmt.Errorf("enable user: %w", err)
	}
	return user, nil
}

// Delete removes a user with their app passwords, folders and messages, and
// revokes their sending keys. It cannot be undone. The files of the messages
// stay in the blob store, where another user may still need them.
//
// The user is deleted also when the error is ErrKeyStillWorks.
func (s *Service) Delete(ctx context.Context, address string) error {
	user, err := s.user(ctx, address)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	return s.DeleteID(ctx, user.ID, address)
}

// DeleteID is Delete for the user with this id. The address has to be theirs,
// or nothing is deleted: a wrong id must not cost anyone their mail.
func (s *Service) DeleteID(ctx context.Context, userID int64, address string) error {
	user, err := s.store.userByID(ctx, userID)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if address, err := cleanAddress(address); err != nil || address != user.Address {
		return fmt.Errorf("delete user: %w", ErrNotConfirmed)
	}
	if err := s.store.delete(ctx, userID); err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if err := s.revokeUnusedKeysNow(ctx); err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	return nil
}

// user finds a user by the address an operator typed.
func (s *Service) user(ctx context.Context, address string) (User, error) {
	address, err := cleanAddress(address)
	if err != nil {
		return User{}, err
	}
	return s.store.user(ctx, address)
}

// activeUser finds a user for what a disabled one must not get.
func (s *Service) activeUser(ctx context.Context, userID int64) (User, error) {
	user, err := s.store.userByID(ctx, userID)
	if err != nil {
		return User{}, err
	}
	if user.Disabled {
		return User{}, ErrUserDisabled
	}
	return user, nil
}

// AddAppPassword creates both passwords of one device and returns them: the app
// password it receives with, and a key of its own to send with. Of the first
// only a hash is stored and of the second only its id in BunMail, so this is the
// one time they can be shown.
//
// It is all or nothing: without BunMail there is no app password either.
func (s *Service) AddAppPassword(ctx context.Context, address, name string) (Credentials, error) {
	user, err := s.user(ctx, address)
	if err != nil {
		return Credentials{}, fmt.Errorf("add app password: %w", err)
	}
	return s.AddDevice(ctx, user.ID, name)
}

// AddDevice is AddAppPassword for the user with this id.
func (s *Service) AddDevice(ctx context.Context, userID int64, name string) (Credentials, error) {
	name, err := cleanName(name)
	if err != nil {
		return Credentials{}, fmt.Errorf("add app password: %w", err)
	}
	user, err := s.activeUser(ctx, userID)
	if err != nil {
		return Credentials{}, fmt.Errorf("add app password: %w", err)
	}
	// The database would refuse the name too, but only after BunMail has made a
	// key for nothing.
	if _, err := s.store.liveAppPassword(ctx, user.ID, name); err == nil {
		return Credentials{}, fmt.Errorf("add app password: %w", ErrNameTaken)
	} else if !errors.Is(err, ErrNoAppPassword) {
		return Credentials{}, fmt.Errorf("add app password: %w", err)
	}

	credentials := Credentials{Address: user.Address}
	credentials.SendingKey, err = s.createSendingKey(ctx, name, user.Address, func(keyID string) error {
		var err error
		credentials.Device, credentials.AppPassword, err = s.storeAppPassword(ctx, user.ID, name, keyID)
		return err
	})
	if err != nil {
		return Credentials{}, fmt.Errorf("add app password: %w", err)
	}
	return credentials, nil
}

// storeAppPassword makes an app password and stores its hash with the id of the
// key the same device sends with.
func (s *Service) storeAppPassword(ctx context.Context, userID int64, name, keyID string) (AppPassword, bunmail.Secret, error) {
	for {
		label, secret := s.generate()
		hash, err := s.hasher.hash(ctx, secret)
		if err != nil {
			return AppPassword{}, "", err
		}
		device, err := s.store.addAppPassword(ctx, userID, name, label, hash, keyID)
		if errors.Is(err, errLabelTaken) {
			// One in a million for each password the user has.
			continue
		}
		if err != nil {
			return AppPassword{}, "", err
		}
		return device, bunmail.Secret(formatAppPassword(label, secret)), nil
	}
}

// AppPasswords returns the app passwords of a user, oldest first and revoked
// ones included.
func (s *Service) AppPasswords(ctx context.Context, address string) ([]AppPassword, error) {
	user, err := s.user(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("list app passwords: %w", err)
	}
	return s.store.appPasswords(ctx, user.ID)
}

// Devices is AppPasswords for the user with this id.
func (s *Service) Devices(ctx context.Context, userID int64) ([]AppPassword, error) {
	// Without this an unknown user would look like one without a device.
	if _, err := s.store.userByID(ctx, userID); err != nil {
		return nil, fmt.Errorf("list app passwords: %w", err)
	}
	return s.store.appPasswords(ctx, userID)
}

// RevokeAppPassword stops the live app password with this name from working,
// and revokes the sending key of that device.
//
// The app password is revoked also when the error is ErrKeyStillWorks.
func (s *Service) RevokeAppPassword(ctx context.Context, address, name string) error {
	userID, deviceID, err := s.device(ctx, address, name)
	if err != nil {
		return fmt.Errorf("revoke app password: %w", err)
	}
	_, err = s.RevokeDevice(ctx, userID, deviceID)
	return err
}

// RevokeDevice is RevokeAppPassword for the app password with this id, and
// returns its user.
func (s *Service) RevokeDevice(ctx context.Context, userID, appPasswordID int64) (User, error) {
	user, err := s.store.userByID(ctx, userID)
	if err != nil {
		return User{}, fmt.Errorf("revoke app password: %w", err)
	}
	if err := s.store.revokeAppPassword(ctx, userID, appPasswordID); err != nil {
		return User{}, fmt.Errorf("revoke app password: %w", err)
	}
	if err := s.revokeUnusedKeysNow(ctx); err != nil {
		return user, fmt.Errorf("revoke app password: %w", err)
	}
	return user, nil
}

// device finds the live app password an operator typed the name of.
func (s *Service) device(ctx context.Context, address, name string) (userID, appPasswordID int64, err error) {
	name, err = cleanName(name)
	if err != nil {
		return 0, 0, err
	}
	user, err := s.user(ctx, address)
	if err != nil {
		return 0, 0, err
	}
	appPasswordID, err = s.store.liveAppPassword(ctx, user.ID, name)
	return user.ID, appPasswordID, err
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
