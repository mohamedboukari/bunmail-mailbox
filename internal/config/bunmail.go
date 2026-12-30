package config

import "errors"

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
		urlErr = validateBaseURL(envBunMailURL, baseURL)
	}

	apiKey, keyErr := requiredEnv(lookup, envBunMailAdminKey)
	if keyErr == nil {
		keyErr = validateHeaderSecret(envBunMailAdminKey, apiKey, minBunMailAPIKeyLength)
	}

	if err := errors.Join(urlErr, keyErr); err != nil {
		return BunMail{}, err
	}
	return BunMail{URL: baseURL, APIKey: apiKey}, nil
}
