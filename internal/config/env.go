package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrMissing reports a required environment variable that is unset or empty.
var ErrMissing = errors.New("required but not set")

// ErrInvalid reports an environment variable whose value cannot be used.
var ErrInvalid = errors.New("invalid value")

// LookupFunc reads one environment variable and reports whether it is set.
// main passes os.LookupEnv; tests pass a map so they never touch the real
// environment and can run in parallel.
type LookupFunc func(key string) (string, bool)

// requiredEnv returns the trimmed value of key, or an error wrapping
// ErrMissing when it is unset or blank. Errors name the key, never the value,
// so a secret can never leak into a log line through a config error.
func requiredEnv(lookup LookupFunc, key string) (string, error) {
	value, ok := lookup(key)
	value = strings.TrimSpace(value)
	if !ok || value == "" {
		return "", fmt.Errorf("%s: %w", key, ErrMissing)
	}
	return value, nil
}

// optionalEnv returns the trimmed value of key, or fallback when it is unset
// or blank.
func optionalEnv(lookup LookupFunc, key, fallback string) string {
	value, ok := lookup(key)
	value = strings.TrimSpace(value)
	if !ok || value == "" {
		return fallback
	}
	return value
}

// parseInt parses raw as a base 10 integer within [lowest, highest]. key only
// labels the error; the raw value is left out of it on purpose (see
// requiredEnv).
func parseInt(key, raw string, lowest, highest int) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s: not an integer: %w", key, ErrInvalid)
	}
	if n < lowest || n > highest {
		return 0, fmt.Errorf("%s: must be between %d and %d: %w", key, lowest, highest, ErrInvalid)
	}
	return n, nil
}

// validateHeaderSecret checks that a secret is long enough and can be sent in a
// header.
func validateHeaderSecret(key, secret string, minLength int) error {
	if len(secret) < minLength {
		return fmt.Errorf("%s: must be at least %d characters: %w", key, minLength, ErrInvalid)
	}
	notPrintable := func(r rune) bool { return r <= ' ' || r > '~' }
	if strings.ContainsFunc(secret, notPrintable) {
		return fmt.Errorf("%s: holds a space or a character that is not ASCII: %w", key, ErrInvalid)
	}
	return nil
}
