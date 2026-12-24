package config

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
)

// Environment variables read by loadIngest.
const (
	envWebhookListenAddr       = "WEBHOOK_LISTEN_ADDR"
	envWebhookSigningKey       = "BUNMAIL_WEBHOOK_SECRET"
	envWebhookToleranceSeconds = "WEBHOOK_TOLERANCE_SECONDS"
	envIngestCatchAll          = "INGEST_CATCHALL_ADDRESS"
	envCatchUpIntervalSeconds  = "INGEST_CATCHUP_INTERVAL_SECONDS"
)

// Defaults and bounds of the ingest section.
const (
	// defaultWebhookListenAddr is every interface, because BunMail reaches
	// the receiver from another container. The port is never published.
	defaultWebhookListenAddr = ":8080"
	// BunMail generates 64 hex characters. A shorter value is almost surely a
	// placeholder or a truncated paste.
	minWebhookSecretLength = 32
	// The window BunMail's own documentation recommends.
	defaultWebhookToleranceSeconds = 300
	minWebhookToleranceSeconds     = 30
	maxWebhookToleranceSeconds     = 900
	// A run with nothing to do costs BunMail one request.
	defaultCatchUpIntervalSeconds = 300
	minCatchUpIntervalSeconds     = 60
	maxCatchUpIntervalSeconds     = 3600
)

// Ingest holds the settings of the BunMail webhook receiver and of what
// happens to the mail it announces.
type Ingest struct {
	// WebhookListenAddr is the host:port the webhook receiver binds to.
	WebhookListenAddr string
	// WebhookSecret is the signing secret BunMail showed once when the
	// webhook was created. It is a secret: never log it.
	WebhookSecret string
	// WebhookTolerance is how far a delivery's timestamp may be from the
	// local clock, in either direction.
	WebhookTolerance time.Duration
	// CatchAllAddress is the user, in lowercase, who gets mail for addresses
	// without a mailbox. Empty means such mail is ignored.
	CatchAllAddress string
	// CatchUpInterval is the time between two looks at BunMail's list for mail
	// the webhook did not bring.
	CatchUpInterval time.Duration
}

// loadIngest reads the ingest section and reports every problem at once.
func loadIngest(lookup LookupFunc) (Ingest, error) {
	var errs []error

	addr := optionalEnv(lookup, envWebhookListenAddr, defaultWebhookListenAddr)
	if err := validateListenAddr(envWebhookListenAddr, addr); err != nil {
		errs = append(errs, err)
	}

	secret, err := requiredEnv(lookup, envWebhookSigningKey)
	if err != nil {
		errs = append(errs, err)
	} else if len(secret) < minWebhookSecretLength {
		errs = append(errs, fmt.Errorf("%s: must be at least %d characters: %w", envWebhookSigningKey, minWebhookSecretLength, ErrInvalid))
	}

	tolerance := defaultWebhookToleranceSeconds
	if raw := optionalEnv(lookup, envWebhookToleranceSeconds, ""); raw != "" {
		tolerance, err = parseInt(envWebhookToleranceSeconds, raw, minWebhookToleranceSeconds, maxWebhookToleranceSeconds)
		if err != nil {
			errs = append(errs, err)
		}
	}

	catchUpInterval := defaultCatchUpIntervalSeconds
	if raw := optionalEnv(lookup, envCatchUpIntervalSeconds, ""); raw != "" {
		catchUpInterval, err = parseInt(envCatchUpIntervalSeconds, raw, minCatchUpIntervalSeconds, maxCatchUpIntervalSeconds)
		if err != nil {
			errs = append(errs, err)
		}
	}

	catchAll := strings.ToLower(optionalEnv(lookup, envIngestCatchAll, ""))
	if catchAll != "" {
		// ParseAddress also reads "Name <address>", which is refused here.
		if parsed, err := mail.ParseAddress(catchAll); err != nil || parsed.Address != catchAll {
			errs = append(errs, fmt.Errorf("%s: not an email address: %w", envIngestCatchAll, ErrInvalid))
		}
	}

	if len(errs) > 0 {
		return Ingest{}, errors.Join(errs...)
	}
	return Ingest{
		WebhookListenAddr: addr,
		WebhookSecret:     secret,
		WebhookTolerance:  time.Duration(tolerance) * time.Second,
		CatchAllAddress:   catchAll,
		CatchUpInterval:   time.Duration(catchUpInterval) * time.Second,
	}, nil
}
