package config

import (
	"errors"
	"fmt"
	"net"
)

// Environment variables read by loadIMAP.
const (
	envIMAPListenAddr  = "IMAP_LISTEN_ADDR"
	envIMAPTLSCertFile = "IMAP_TLS_CERT_FILE"
	envIMAPTLSKeyFile  = "IMAP_TLS_KEY_FILE"
)

// defaultIMAPListenAddr is the IMAPS port on every interface. IMAP is served
// with implicit TLS only (RFC 8314), so there is no plaintext 143 default.
const defaultIMAPListenAddr = ":993"

// IMAP holds the IMAP listener settings.
type IMAP struct {
	// ListenAddr is the host:port the IMAPS listener binds to.
	ListenAddr string
	// TLSCertFile is the path to the PEM certificate chain served to clients.
	TLSCertFile string
	// TLSKeyFile is the path to the PEM private key for TLSCertFile.
	TLSKeyFile string
}

// loadIMAP reads the IMAP section. The certificate and key are required
// because the service never offers a plaintext login. Every problem is
// reported at once so an operator can fix the environment in one pass.
func loadIMAP(lookup LookupFunc) (IMAP, error) {
	var errs []error

	addr := optionalEnv(lookup, envIMAPListenAddr, defaultIMAPListenAddr)
	if err := validateListenAddr(envIMAPListenAddr, addr); err != nil {
		errs = append(errs, err)
	}

	cert, err := requiredEnv(lookup, envIMAPTLSCertFile)
	if err != nil {
		errs = append(errs, err)
	}

	key, err := requiredEnv(lookup, envIMAPTLSKeyFile)
	if err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return IMAP{}, errors.Join(errs...)
	}
	return IMAP{ListenAddr: addr, TLSCertFile: cert, TLSKeyFile: key}, nil
}

// validateListenAddr checks that addr is host:port with a port from 1 to
// 65535. An empty host means every interface.
func validateListenAddr(key, addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s: not a host:port address: %w", key, ErrInvalid)
	}
	if _, err := parseInt(key, port, 1, 65535); err != nil {
		return err
	}
	return nil
}
