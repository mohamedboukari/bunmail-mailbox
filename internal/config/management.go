package config

import "fmt"

// envManagementKey is read by loadManagement.
const envManagementKey = "MANAGEMENT_API_SECRET"

// minManagementKeyLength is far beyond guessing when the value is random.
const minManagementKeyLength = 32

// Management holds the settings of the API that manages users and devices.
type Management struct {
	// Secret is what a caller has to send. Empty means the API is off. Whoever
	// has it can read the mail of every user: never log it.
	Secret string
}

// loadManagement reads the management section.
func loadManagement(lookup LookupFunc) (Management, error) {
	secret := optionalEnv(lookup, envManagementKey, "")
	if secret == "" {
		return Management{}, nil
	}
	if err := validateHeaderSecret(envManagementKey, secret, minManagementKeyLength); err != nil {
		return Management{}, err
	}
	return Management{Secret: secret}, nil
}

// checkOwnSecret refuses a management secret that is also used for something
// else: whoever learns one of the two must not get the other.
func checkOwnSecret(cfg *Config) error {
	if cfg.Management.Secret == "" {
		return nil
	}
	for name, other := range map[string]string{
		envWebhookSigningKey: cfg.Ingest.WebhookSecret,
		envBunMailAdminKey:   cfg.BunMail.APIKey,
	} {
		if cfg.Management.Secret == other {
			return fmt.Errorf("%s: must not be the same as %s: %w", envManagementKey, name, ErrInvalid)
		}
	}
	return nil
}
