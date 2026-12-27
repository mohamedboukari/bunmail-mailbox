package management

import (
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

// userJSON is a user as the API shows them.
type userJSON struct {
	ID        int64     `json:"id"`
	Address   string    `json:"address"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

func toUserJSON(user *users.User) userJSON {
	status := "active"
	if user.Disabled {
		status = "disabled"
	}
	return userJSON{ID: user.ID, Address: user.Address, Status: status, CreatedAt: user.CreatedAt.UTC()}
}

// deviceJSON is a device as the API shows it. It never holds a password.
type deviceJSON struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RevokedAt  *time.Time `json:"revokedAt"`
	CanSend    bool       `json:"canSend"`
}

func toDeviceJSON(device *users.AppPassword) deviceJSON {
	return deviceJSON{
		ID:         device.ID,
		Name:       device.Name,
		Label:      device.Label,
		CreatedAt:  device.CreatedAt.UTC(),
		LastUsedAt: toUTC(device.LastUsedAt),
		RevokedAt:  toUTC(device.RevokedAt),
		CanSend:    device.CanSend,
	}
}

func toUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

// loginJSON is what somebody types into a mail app, for one direction.
type loginJSON struct {
	UserName string `json:"userName"`
	Password string `json:"password"`
}

// toLoginJSON is the one place where a secret leaves the service.
func toLoginJSON(userName string, secret bunmail.Secret) loginJSON {
	return loginJSON{UserName: userName, Password: secret.Reveal()}
}

// newDeviceJSON answers the request that created a device.
type newDeviceJSON struct {
	Device deviceJSON `json:"device"`
	IMAP   loginJSON  `json:"imap"`
	SMTP   loginJSON  `json:"smtp"`
}

// newKeyJSON answers the request for another sending key.
type newKeyJSON struct {
	SMTP loginJSON `json:"smtp"`
	changeJSON
}

// changeJSON answers a change that was made.
type changeJSON struct {
	// SendingKeyPending is set while a sending key the change should have
	// stopped still works. The service goes on trying to revoke it.
	SendingKeyPending bool `json:"sendingKeyPending"`
}
