// Package config reads and validates the service configuration from the
// environment. The service refuses to boot on a missing or bad value, so
// every section loader returns an error instead of guessing.
package config

import (
	"errors"
	"fmt"
)

// Config is the full service configuration, one field per section.
type Config struct {
	// IMAP holds the IMAP listener settings.
	IMAP IMAP
	// Database holds the PostgreSQL settings.
	Database Database
	// Ingest holds the settings of the BunMail webhook receiver.
	Ingest Ingest
	// BunMail holds the settings of the BunMail API client.
	BunMail BunMail
	// Storage holds the settings of the message store.
	Storage Storage
}

// Load builds the Config from lookup (os.LookupEnv in production). Every
// section is loaded and the errors are joined, so a single run lists
// everything to fix; errors.Is with ErrMissing or ErrInvalid still matches
// through the wrap.
func Load(lookup LookupFunc) (Config, error) {
	imap, imapErr := loadIMAP(lookup)
	database, databaseErr := LoadDatabase(lookup)
	ingest, ingestErr := loadIngest(lookup)
	bunMail, bunMailErr := loadBunMail(lookup)
	storage, storageErr := loadStorage(lookup)

	if err := errors.Join(imapErr, databaseErr, ingestErr, bunMailErr, storageErr); err != nil {
		return Config{}, fmt.Errorf("load config: %w", err)
	}
	return Config{IMAP: imap, Database: database, Ingest: ingest, BunMail: bunMail, Storage: storage}, nil
}
