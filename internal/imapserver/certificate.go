package imapserver

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// certificateCheckInterval is how often the certificate files are looked at,
// at most.
const certificateCheckInterval = time.Minute

// certificate serves a certificate from two files, and notices when they are
// renewed. A new connection triggers the check, so there is nothing to stop.
type certificate struct {
	certFile, keyFile string
	logger            *slog.Logger

	mutex     sync.Mutex
	current   *tls.Certificate
	version   fileVersions
	checkedAt time.Time
}

// fileVersions tells whether one of the two files has changed.
type fileVersions struct {
	certTime, keyTime time.Time
	certSize, keySize int64
}

// loadCertificate reads the files, and fails when they cannot be used.
func loadCertificate(certFile, keyFile string, logger *slog.Logger) (*certificate, error) {
	c := &certificate{certFile: certFile, keyFile: keyFile, logger: logger}
	if err := c.reload(); err != nil {
		return nil, fmt.Errorf("load the IMAP certificate: %w", err)
	}
	return c, nil
}

// get returns the certificate for a new connection. It is a
// tls.Config.GetCertificate.
func (c *certificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if time.Since(c.checkedAt) >= certificateCheckInterval {
		if err := c.reload(); err != nil {
			// The old certificate goes on working, often for weeks. A renewal
			// that is half written is complete at the next check.
			c.logger.Error("imap certificate not reloaded, still using the previous one", "error", err)
		}
	}
	return c.current, nil
}

// reload reads the files if they have changed since they were last read.
func (c *certificate) reload() error {
	c.checkedAt = time.Now()
	// Looking before reading means that a change in between is seen next time.
	version, err := c.stat()
	if err != nil {
		return err
	}
	if version == c.version {
		return nil
	}
	pair, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return err
	}
	c.current, c.version = &pair, version
	c.logger.Info("imap certificate loaded", "expires_at", pair.Leaf.NotAfter)
	return nil
}

// stat follows links, which is how certificates are often swapped.
func (c *certificate) stat() (fileVersions, error) {
	cert, err := os.Stat(c.certFile)
	if err != nil {
		return fileVersions{}, err
	}
	key, err := os.Stat(c.keyFile)
	if err != nil {
		return fileVersions{}, err
	}
	return fileVersions{
		certTime: cert.ModTime(), certSize: cert.Size(),
		keyTime: key.ModTime(), keySize: key.Size(),
	}, nil
}
