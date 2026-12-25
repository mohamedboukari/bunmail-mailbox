// Package users holds the accounts people log in with: who has a mailbox, and
// the app passwords of their devices.
package users

import (
	"errors"
	"fmt"
	"time"
)

// Errors a caller can check for with errors.Is.
var (
	// ErrBadLogin reports a login that is not accepted. It is the same for an
	// unknown address, a wrong or revoked password and a disabled user, so an
	// answer never tells which addresses exist.
	ErrBadLogin = errors.New("address or password is not accepted")
	// ErrRepeatedLogin is the ErrBadLogin of a login that was refused a moment
	// ago and is not checked again.
	ErrRepeatedLogin = fmt.Errorf("%w, like a moment ago", ErrBadLogin)
	// ErrBadAddress reports something that cannot be the address of a user.
	ErrBadAddress = errors.New("not a usable email address")
	// ErrUserExists reports an address that already belongs to a user.
	ErrUserExists = errors.New("user already exists")
	// ErrNoUser reports an address without a user.
	ErrNoUser = errors.New("no such user")
	// ErrBadName reports an unusable name for an app password.
	ErrBadName = errors.New("name must be 1 to 64 printable characters")
	// ErrNameTaken reports a name that another live app password of the user
	// already has.
	ErrNameTaken = errors.New("an app password with this name already exists")
	// ErrNoAppPassword reports a name without a live app password.
	ErrNoAppPassword = errors.New("no such app password")
)

// LockedError reports a login that was refused, right or wrong, because of too
// many wrong ones from the same client.
type LockedError struct {
	// Until is when the client may log in again.
	Until time.Time
	// Started is set for the wrong login that locked the client.
	Started bool
}

func (*LockedError) Error() string { return "too many wrong logins from this client" }

// User is one account.
type User struct {
	ID int64
	// Address is the lowercase email address, and the user name of the login.
	Address string
	// Disabled users cannot log in. They still receive mail.
	Disabled  bool
	CreatedAt time.Time
}

// AppPassword describes the password of one device. The password itself is
// only known at the moment it is created.
type AppPassword struct {
	// Name is what the user calls the device.
	Name string
	// Label is the first group of the password. It is not secret, and helps to
	// tell which password a device uses.
	Label     string
	CreatedAt time.Time
	// LastUsedAt is nil until the first login, and precise to a minute.
	LastUsedAt *time.Time
	// RevokedAt is nil while the password works.
	RevokedAt *time.Time
}

// Login is a successful login.
type Login struct {
	UserID int64
	// AppPasswordID tells which device it was, so that revoking its password
	// can end its sessions.
	AppPasswordID int64
}
