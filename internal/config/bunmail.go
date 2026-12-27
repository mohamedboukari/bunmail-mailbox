package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Environment variables read by LoadBunMail.
const (
	envBunMailURL      = "BUNMAIL_URL"
	envBunMailAdminKey = "BUNMAIL_API_KEY"
)

// minBunMailAPIKeyLength refuses a placeholder or a truncated paste, such as
// the short key prefix BunMail's dashboard shows. A real key is much longer.
const minBunMailAPIKeyLength = 32

// BunMail holds the settings of the BunMail API client.
type BunMail struct {
	// URL is the base URL of BunMail, without /api/v1.
	URL string
	// APIKey is a BunMail admin key. It reads every message of its workspace
	// and creates keys: it is a secret, never log it.
	APIKey string
}

// LoadBunMail reads the BunMail section and reports every problem at once. It
// is exported for the commands that manage accounts.
func LoadBunMail(lookup LookupFunc) (BunMail, error) {
	baseURL, urlErr := requiredEnv(lookup, envBunMailURL)
	if urlErr == nil {
		urlErr = validateBunMailURL(baseURL)
	}

	apiKey, keyErr := requiredEnv(lookup, envBunMailAdminKey)
	if keyErr == nil {
		keyErr = validateBunMailAPIKey(apiKey)
	}

	if err := errors.Join(urlErr, keyErr); err != nil {
		return BunMail{}, err
	}
	return BunMail{URL: baseURL, APIKey: apiKey}, nil
}

// validateBunMailURL accepts http as well as https, because BunMail is
// usually the next container on a private network. Credentials, a query or a
// fragment have no use in it and point to a mistake. The cause of a parse
// error is dropped because it repeats the value.
func validateBunMailURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: not a URL: %w", envBunMailURL, ErrInvalid)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s: scheme must be http or https: %w", envBunMailURL, ErrInvalid)
	}
	if parsed.Hostname() == "" {
		return fmt.Errorf("%s: host is missing: %w", envBunMailURL, ErrInvalid)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return fmt.Errorf("%s: must not hold credentials, a query or a fragment: %w", envBunMailURL, ErrInvalid)
	}
	return nil
}

// validateBunMailAPIKey checks that the key can be sent in a header.
func validateBunMailAPIKey(key string) error {
	if len(key) < minBunMailAPIKeyLength {
		return fmt.Errorf("%s: must be at least %d characters: %w", envBunMailAdminKey, minBunMailAPIKeyLength, ErrInvalid)
	}
	notPrintable := func(r rune) bool { return r <= ' ' || r > '~' }
	if strings.ContainsFunc(key, notPrintable) {
		return fmt.Errorf("%s: holds a space or a character that is not ASCII: %w", envBunMailAdminKey, ErrInvalid)
	}
	return nil
}
