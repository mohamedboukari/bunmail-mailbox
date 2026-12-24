package config

import (
	"fmt"
	"path/filepath"
)

// Environment variables read by loadStorage.
const envBlobDir = "BLOB_DIR"

// Storage holds the settings of the message store.
type Storage struct {
	// BlobDir is the directory that holds the raw messages.
	BlobDir string
}

// loadStorage reads the storage section. The directory has no default on
// purpose: in a container a forgotten volume would let the mail disappear with
// the next update, so the operator has to name the place.
func loadStorage(lookup LookupFunc) (Storage, error) {
	dir, err := requiredEnv(lookup, envBlobDir)
	if err != nil {
		return Storage{}, err
	}
	if !filepath.IsAbs(dir) {
		return Storage{}, fmt.Errorf("%s: must be an absolute path: %w", envBlobDir, ErrInvalid)
	}
	return Storage{BlobDir: filepath.Clean(dir)}, nil
}
