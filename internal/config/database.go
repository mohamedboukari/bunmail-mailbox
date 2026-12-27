package config

import (
	"fmt"
	"net/url"
)

// Environment variables read by LoadDatabase.
const envDatabaseURL = "DATABASE_URL"

// Database holds the PostgreSQL settings.
type Database struct {
	// URL is the PostgreSQL connection URL. It carries the password, so it is
	// a secret: never log it and never put it in an error.
	URL string
}

// LoadDatabase reads the database section. It is exported for the commands that
// manage accounts, which do not need every section. Only the URL form is
// accepted (postgres://user:password@host:5432/name), not the keyword=value
// form, so the check below can tell a real connection URL from a stray value.
func LoadDatabase(lookup LookupFunc) (Database, error) {
	raw, err := requiredEnv(lookup, envDatabaseURL)
	if err != nil {
		return Database{}, err
	}

	// url.Parse quotes its input in the error, which would leak the password,
	// so the cause is dropped on purpose and only the variable is named.
	parsed, err := url.Parse(raw)
	if err != nil {
		return Database{}, fmt.Errorf("%s: not a URL: %w", envDatabaseURL, ErrInvalid)
	}
	if parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		return Database{}, fmt.Errorf("%s: scheme must be postgres or postgresql: %w", envDatabaseURL, ErrInvalid)
	}
	return Database{URL: raw}, nil
}
