package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
)

// SendingKeys is what users needs from the BunMail client.
type SendingKeys interface {
	CreateSendingKey(ctx context.Context, name, address string) (bunmail.SendingKey, bunmail.Secret, error)
	RevokeSendingKey(ctx context.Context, keyID string) error
}

const (
	// sendingKeyName comes before the name of the device in BunMail's list of
	// keys. The address is left out because BunMail logs the name of a key, and
	// its list shows the address anyway.
	sendingKeyName = "Mailbox: "
	// revokeTimeout bounds one attempt to revoke a key, so a command does not
	// hang when BunMail does not answer.
	revokeTimeout = 10 * time.Second
)

// createSendingKey creates a key for a device in BunMail and calls keep with
// its id. When the id cannot be kept the key is revoked again. If that fails
// too, or the process ends in between, a key is left that nobody has ever seen.
func (s *Service) createSendingKey(ctx context.Context, device, address string, keep func(keyID string) error) (bunmail.Secret, error) {
	key, secret, err := s.keys.CreateSendingKey(ctx, sendingKeyName+device, address)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNoSendingKey, err)
	}
	if err := keep(key.ID); err != nil {
		// The key exists by now, so this is done even when the caller is gone.
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
		defer cancel()
		return "", errors.Join(err, s.keys.RevokeSendingKey(revokeCtx, key.ID))
	}
	return secret, nil
}

// RenewSendingKey gives a device a new key to send with and revokes the one it
// had, if any. The app password stays as it is.
//
// The new key is also returned with ErrKeyStillWorks, which is about the old
// one.
func (s *Service) RenewSendingKey(ctx context.Context, address, device string) (bunmail.Secret, error) {
	userID, deviceID, err := s.device(ctx, address, device)
	if err != nil {
		return "", fmt.Errorf("renew sending key: %w", err)
	}
	credentials, err := s.RenewDevice(ctx, userID, deviceID)
	return credentials.SendingKey, err
}

// RenewDevice is RenewSendingKey for the app password with this id. The
// credentials hold no app password, because that one stays.
func (s *Service) RenewDevice(ctx context.Context, userID, appPasswordID int64) (Credentials, error) {
	user, err := s.activeUser(ctx, userID)
	if err != nil {
		return Credentials{}, fmt.Errorf("renew sending key: %w", err)
	}
	device, err := s.store.liveDevice(ctx, userID, appPasswordID)
	if err != nil {
		return Credentials{}, fmt.Errorf("renew sending key: %w", err)
	}
	credentials := Credentials{Device: device, Address: user.Address}
	credentials.SendingKey, err = s.createSendingKey(ctx, device.Name, user.Address, func(keyID string) error {
		return s.store.replaceSendingKey(ctx, appPasswordID, keyID)
	})
	if err != nil {
		return Credentials{}, fmt.Errorf("renew sending key: %w", err)
	}
	credentials.Device.CanSend = true
	if err := s.revokeUnusedKeysNow(ctx); err != nil {
		return credentials, fmt.Errorf("renew sending key: %w", err)
	}
	return credentials, nil
}

// revokeUnusedKeysNow is the attempt that follows a change at once. What it
// does not manage is left to RevokeUnusedKeys.
func (s *Service) revokeUnusedKeysNow(ctx context.Context) error {
	if _, err := s.revokeUnusedKeys(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrKeyStillWorks, err)
	}
	return nil
}

// revokeUnusedKeys revokes every key whose device may not send any more: its
// app password is revoked or replaced, or its user is disabled or deleted. It
// returns the ids of the revoked keys and the first failure.
func (s *Service) revokeUnusedKeys(ctx context.Context) (revoked []string, failure error) {
	unused, err := s.store.unusedSendingKeys(ctx)
	if err != nil {
		return nil, err
	}
	for _, keyID := range unused {
		err := s.revokeSendingKey(ctx, keyID)
		if err == nil {
			revoked = append(revoked, keyID)
			continue
		}
		if failure == nil {
			failure = fmt.Errorf("key %s: %w", keyID, err)
		}
		// BunMail may fail on this one key only, which must not keep the others
		// working. After anything else the next key would meet the same failure.
		if answer, ok := errors.AsType[*bunmail.StatusError](err); !ok || answer.StatusCode < http.StatusInternalServerError {
			break
		}
	}
	return revoked, failure
}

// revokeSendingKey revokes one key and forgets it once BunMail has confirmed.
func (s *Service) revokeSendingKey(ctx context.Context, keyID string) error {
	revokeCtx, cancel := context.WithTimeout(ctx, revokeTimeout)
	defer cancel()
	// A key BunMail does not have cannot be used either.
	if err := s.keys.RevokeSendingKey(revokeCtx, keyID); err != nil && !errors.Is(err, bunmail.ErrNotFound) {
		return err
	}
	return s.store.forgetSendingKey(ctx, keyID)
}

// RevokeUnusedKeys finishes what a command could not, because BunMail was down
// or the command was interrupted. It looks at once and then on every interval,
// until ctx is cancelled.
func (s *Service) RevokeUnusedKeys(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		revoked, err := s.revokeUnusedKeys(ctx)
		if len(revoked) > 0 {
			logger.InfoContext(ctx, "sending keys revoked", "bunmail_key_ids", revoked)
		}
		if err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "a sending key that must stop still works, trying again", "retry_in_seconds", interval.Seconds(), "error", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}
