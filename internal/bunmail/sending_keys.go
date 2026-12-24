package bunmail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

// revokeTimeout bounds the clean-up of a key that must not stay.
const revokeTimeout = 10 * time.Second

// apiKey is a key as the API returns it. Key is only there right after the
// key was created.
type apiKey struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	KeyPrefix      string   `json:"keyPrefix"`
	IsActive       bool     `json:"isActive"`
	IsAdmin        bool     `json:"isAdmin"`
	AllowedSenders []string `json:"allowedSenders"`
	Key            string   `json:"key"`
}

// sendingKey drops what a caller has no use for, the secret included.
func (k *apiKey) sendingKey() SendingKey {
	return SendingKey{
		ID:      k.ID,
		Name:    k.Name,
		Prefix:  k.KeyPrefix,
		Senders: k.AllowedSenders,
		Active:  k.IsActive,
	}
}

// CreateSendingKey creates a key that may send from address only, and returns
// it with its secret. BunMail shows the secret this one time. name is the
// label in BunMail's dashboard, 1 to 100 characters.
//
// A key without a list of senders may send as anyone, so an unusable address
// is refused before the call, and a key that comes back with more rights than
// asked for is revoked and never returned.
func (c *Client) CreateSendingKey(ctx context.Context, name, address string) (SendingKey, Secret, error) {
	address = strings.ToLower(address)
	// ParseAddress also reads "Name <address>", which is not wanted here.
	parsed, err := mail.ParseAddress(address)
	if err != nil || parsed.Address != address {
		return SendingKey{}, "", fmt.Errorf("create sending key: %w", ErrInvalidSender)
	}

	created, err := callJSON[apiKey](ctx, c, &request{
		method: http.MethodPost,
		path:   []string{"api-keys"},
		body: struct {
			Name           string   `json:"name"`
			AllowedSenders []string `json:"allowedSenders"`
		}{name, []string{address}},
	})
	if err != nil {
		return SendingKey{}, "", fmt.Errorf("create sending key: %w", err)
	}

	restricted := !created.IsAdmin && len(created.AllowedSenders) == 1 && created.AllowedSenders[0] == address
	if !restricted || created.Key == "" || !id.MatchString(created.ID) {
		err := fmt.Errorf("create sending key: the key is not the one asked for: %w", ErrBadResponse)
		// The key exists by now, so it is revoked even when the caller is gone.
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
		defer cancel()
		return SendingKey{}, "", errors.Join(err, c.RevokeSendingKey(revokeCtx, created.ID))
	}
	return created.sendingKey(), Secret(created.Key), nil
}

// SendingKeys lists the keys of the workspace that are limited to some
// senders, revoked ones included. Admin keys and keys that may send as anyone
// are not this service's and are left out.
func (c *Client) SendingKeys(ctx context.Context) ([]SendingKey, error) {
	keys, err := callJSON[[]apiKey](ctx, c, &request{
		method: http.MethodGet,
		path:   []string{"api-keys"},
	})
	if err != nil {
		return nil, fmt.Errorf("list sending keys: %w", err)
	}

	list := make([]SendingKey, 0, len(keys))
	for i := range keys {
		if keys[i].IsAdmin || len(keys[i].AllowedSenders) == 0 {
			continue
		}
		list = append(list, keys[i].sendingKey())
	}
	return list, nil
}

// RevokeSendingKey stops a key from working, everywhere and at once. It
// returns ErrNotFound for a key BunMail does not have.
func (c *Client) RevokeSendingKey(ctx context.Context, keyID string) error {
	if !id.MatchString(keyID) {
		return fmt.Errorf("revoke sending key: %w", ErrInvalidID)
	}

	if _, err := callJSON[apiKey](ctx, c, &request{
		method: http.MethodDelete,
		path:   []string{"api-keys", keyID},
	}); err != nil {
		return fmt.Errorf("revoke sending key: %w", err)
	}
	return nil
}
