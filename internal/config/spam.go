package config

// envRspamdURL is read by loadSpam.
const envRspamdURL = "RSPAMD_URL"

// Spam holds the settings of the spam check.
type Spam struct {
	// RspamdURL is the base URL of rspamd's scan worker. Empty means the check
	// is off.
	RspamdURL string
}

// loadSpam reads the spam section.
func loadSpam(lookup LookupFunc) (Spam, error) {
	rspamdURL := optionalEnv(lookup, envRspamdURL, "")
	if rspamdURL == "" {
		return Spam{}, nil
	}
	if err := validateBaseURL(envRspamdURL, rspamdURL); err != nil {
		return Spam{}, err
	}
	return Spam{RspamdURL: rspamdURL}, nil
}
