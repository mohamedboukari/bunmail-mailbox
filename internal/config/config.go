// Package config reads and validates the service configuration from the
// environment. The service refuses to boot on a missing or bad value, so
// every section loader returns an error instead of guessing.
package config

import (
	"fmt"
)

// Config is the full service configuration, one field per section.
type Config struct {
	// IMAP holds the IMAP listener settings.
	IMAP IMAP
}

// Load builds the Config from lookup (os.LookupEnv in production). Each
// section joins its own errors, so a single run lists everything to fix;
// errors.Is with ErrMissing or ErrInvalid still matches through the wrap.
func Load(lookup LookupFunc) (Config, error) {
	imap, err := loadIMAP(lookup)
	if err != nil {
		return Config{}, fmt.Errorf("load config: %w", err)
	}
	return Config{IMAP: imap}, nil
}
