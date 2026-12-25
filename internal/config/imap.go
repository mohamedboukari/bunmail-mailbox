package config

import (
	"errors"
	"fmt"
	"net"
)

// Environment variables read by loadIMAP.
const (
	envIMAPListenAddr          = "IMAP_LISTEN_ADDR"
	envIMAPTLSCertFile         = "IMAP_TLS_CERT_FILE"
	envIMAPTLSKeyFile          = "IMAP_TLS_KEY_FILE"
	envIMAPMaxConnectionsPerIP = "IMAP_MAX_CONNECTIONS_PER_IP"
)

// defaultIMAPListenAddr is the IMAPS port on every interface. IMAP is served
// with implicit TLS only (RFC 8314), so there is no plaintext 143 default.
const defaultIMAPListenAddr = ":993"

// defaultIMAPMaxConnectionsPerIP is enough for about ten mail apps behind one
// address: each opens about five connections. More than the server accepts in
// total makes no sense.
const (
	defaultIMAPMaxConnectionsPerIP = "50"
	highestIMAPMaxConnectionsPerIP = 1000
)

// IMAP holds the IMAP listener settings.
type IMAP struct {
	// ListenAddr is the host:port the IMAPS listener binds to.
	ListenAddr string
	// TLSCertFile is the path to the PEM certificate chain served to clients.
	TLSCertFile string
	// TLSKeyFile is the path to the PEM private key for TLSCertFile.
	TLSKeyFile string
	// MaxConnectionsPerIP is how many connections one IPv4 address, or one IPv6
	// /64 network, may have open at once.
	MaxConnectionsPerIP int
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

	perIP, err := parseInt(envIMAPMaxConnectionsPerIP,
		optionalEnv(lookup, envIMAPMaxConnectionsPerIP, defaultIMAPMaxConnectionsPerIP), 1, highestIMAPMaxConnectionsPerIP)
	if err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return IMAP{}, errors.Join(errs...)
	}
	return IMAP{ListenAddr: addr, TLSCertFile: cert, TLSKeyFile: key, MaxConnectionsPerIP: perIP}, nil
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
