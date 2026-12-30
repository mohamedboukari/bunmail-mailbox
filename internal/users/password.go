package users

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// An app password is 20 characters in groups of 4, such as
// "k7qm-2xvd-9hfa-tr3w-c5ne". The first group is its label, the other 16
// characters are the secret: 80 random bits.
const (
	// alphabet has 32 characters, so each one is exactly 5 random bits. It
	// leaves out the letters that look like a digit (i, l and o), and u.
	alphabet     = "0123456789abcdefghjkmnpqrstvwxyz"
	groupLength  = 4
	labelLength  = groupLength
	secretLength = 4 * groupLength
	// maxTypedLength is generous for the separators a mail app or a person
	// may add. Anything longer is not one of these passwords.
	maxTypedLength = 64
)

// newAppPassword returns a random label and secret.
func newAppPassword() (label, secret string) {
	random := make([]byte, labelLength+secretLength)
	// Never fails: it stops the program when the system has no randomness.
	_, _ = rand.Read(random)
	for i, b := range random {
		random[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(random[:labelLength]), string(random[labelLength:])
}

// formatAppPassword returns the password as the user sees it.
func formatAppPassword(label, secret string) string {
	groups := []string{label}
	for start := 0; start < len(secret); start += groupLength {
		groups = append(groups, secret[start:start+groupLength])
	}
	return strings.Join(groups, "-")
}

// parseAppPassword reads a password as people type it: with or without the
// dashes, in capitals, and with the letters o, i and l for 0 and 1. ok is false
// for anything that cannot be an app password.
func parseAppPassword(typed string) (label, secret string, ok bool) {
	if len(typed) > maxTypedLength {
		return "", "", false
	}
	clean := make([]byte, 0, len(typed))
	for _, b := range []byte(strings.ToLower(typed)) {
		switch b {
		case ' ', '-':
			continue
		case 'o':
			b = '0'
		case 'i', 'l':
			b = '1'
		}
		if strings.IndexByte(alphabet, b) < 0 {
			return "", "", false
		}
		clean = append(clean, b)
	}
	if len(clean) != labelLength+secretLength {
		return "", "", false
	}
	return string(clean[:labelLength]), string(clean[labelLength:]), true
}

// hashParams are the costs of one argon2id hash.
type hashParams struct {
	memoryKiB, passes uint32
	threads           uint8
}

// currentParams are the OWASP minimum for argon2id. It is meant for passwords
// people choose; 80 random bits cannot be guessed at any speed, so a higher
// cost would only slow down logins.
var currentParams = hashParams{memoryKiB: 19 * 1024, passes: 2, threads: 1}

const (
	saltLength = 16
	hashLength = 32
	// maxHashes is how many hashes run at once. Each takes 19 MiB, and
	// anybody who can reach the login can ask for one. Two leave room
	// for everything else in a small container.
	maxHashes = 2
)

// errBadHash reports a stored hash that cannot be read.
var errBadHash = errors.New("stored password hash is malformed")

// deriveFunc has the shape of argon2.IDKey.
type deriveFunc func(password, salt []byte, passes, memoryKiB uint32, threads uint8, length uint32) []byte

// hasher hashes secrets, a limited number at a time.
type hasher struct {
	derive deriveFunc
	slots  chan struct{}
}

func newHasher(derive deriveFunc) *hasher {
	return &hasher{derive: derive, slots: make(chan struct{}, maxHashes)}
}

// run waits for a free slot and hashes.
func (h *hasher) run(ctx context.Context, secret string, salt []byte, params hashParams) ([]byte, error) {
	select {
	case h.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("wait to hash password: %w", ctx.Err())
	}
	defer func() { <-h.slots }()
	return h.derive([]byte(secret), salt, params.passes, params.memoryKiB, params.threads, hashLength), nil
}

// hash returns the hash of secret in the usual text form, which carries the
// salt and the costs:
//
//	$argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>
func (h *hasher) hash(ctx context.Context, secret string) (string, error) {
	salt := make([]byte, saltLength)
	// Never fails, see newAppPassword.
	_, _ = rand.Read(salt)
	key, err := h.run(ctx, secret, salt, currentParams)
	if err != nil {
		return "", err
	}
	encoding := base64.RawStdEncoding
	return fmt.Sprintf(hashFormat, argon2.Version, currentParams.memoryKiB, currentParams.passes, currentParams.threads) +
		encoding.EncodeToString(salt) + "$" + encoding.EncodeToString(key), nil
}

// hashFormat is everything before the salt.
const hashFormat = "$argon2id$v=%d$m=%d,t=%d,p=%d$"

// matches reports whether secret has the given hash. An empty hash stands for
// a login that has none: it never matches and takes as long as one that does.
func (h *hasher) matches(ctx context.Context, secret, encoded string) (bool, error) {
	if encoded == "" {
		_, err := h.run(ctx, secret, make([]byte, saltLength), currentParams)
		return false, err
	}
	params, salt, want, err := decodeHash(encoded)
	if err != nil {
		return false, err
	}
	got, err := h.run(ctx, secret, salt, params)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// decodeHash reads what hash wrote. The costs come from the text, so hashes
// made before a change of currentParams keep working.
func decodeHash(encoded string) (params hashParams, salt, key []byte, err error) {
	end := strings.LastIndexByte(encoded, '$')
	if end < 0 {
		return hashParams{}, nil, nil, errBadHash
	}
	start := strings.LastIndexByte(encoded[:end], '$')
	if start < 0 {
		return hashParams{}, nil, nil, errBadHash
	}
	var version int
	if _, err := fmt.Sscanf(encoded[:start+1], hashFormat, &version, &params.memoryKiB, &params.passes, &params.threads); err != nil {
		return hashParams{}, nil, nil, errBadHash
	}
	salt, saltErr := base64.RawStdEncoding.DecodeString(encoded[start+1 : end])
	key, keyErr := base64.RawStdEncoding.DecodeString(encoded[end+1:])
	// argon2 panics on zero passes or threads.
	if saltErr != nil || keyErr != nil || version != argon2.Version || len(key) != hashLength ||
		params.passes == 0 || params.threads == 0 {
		return hashParams{}, nil, nil, errBadHash
	}
	return params, salt, key, nil
}
