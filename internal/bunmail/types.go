// Package bunmail is the client for the part of BunMail's REST API this
// service uses: reading a received message, and managing the sending key of
// each user. It is its own package, and not part of internal/ingest, because
// internal/users needs it too.
package bunmail

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// Errors a caller can check for with errors.Is.
var (
	// ErrNotFound reports a message or a key BunMail does not have, or that
	// belongs to another workspace. A trashed message is not found either.
	ErrNotFound = errors.New("not found in bunmail")
	// ErrRefused reports that BunMail did not accept the API key: it is wrong,
	// revoked, or not an admin key.
	ErrRefused = errors.New("bunmail refused the api key")
	// ErrTooLarge reports a response over the size limit. Nothing of it is
	// returned.
	ErrTooLarge = errors.New("bunmail response is too large")
	// ErrBadResponse reports an answer that is not what BunMail sends, such as
	// the login page of a proxy in between.
	ErrBadResponse = errors.New("unexpected bunmail response")
	// ErrInvalidID reports an id that cannot be a BunMail id. No request is
	// made with it.
	ErrInvalidID = errors.New("malformed bunmail id")
	// ErrInvalidSender reports a sending key asked for without a usable
	// address. BunMail would read an empty list of senders as "any address".
	ErrInvalidSender = errors.New("sending key needs one email address")
)

// StatusError is an answer from BunMail with an error status. It never holds
// the response body, which may repeat what was sent.
type StatusError struct {
	// StatusCode is the HTTP status.
	StatusCode int
	// Code is BunMail's error code, such as VALIDATION_ERROR, or empty.
	Code string
	// RetryAfter is how long BunMail asks to wait, or zero. BunMail sends it
	// when the key made too many requests (100 per minute by default).
	RetryAfter time.Duration
}

// Error names the status and the code.
func (e *StatusError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("bunmail answered %d", e.StatusCode)
	}
	return fmt.Sprintf("bunmail answered %d (%s)", e.StatusCode, e.Code)
}

// Is lets errors.Is match the status against the errors above.
func (e *StatusError) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.StatusCode == http.StatusNotFound
	case ErrRefused:
		return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
	default:
		return false
	}
}

// Message is what this service reads of a received message. The API also
// returns the subject, the sender and the parsed body; they are left out on
// purpose, so they can never reach a log line from here.
type Message struct {
	// ID is BunMail's id of the message.
	ID string `json:"id"`
	// EnvelopeRecipients are the addresses BunMail accepted the message for
	// (RCPT TO), lowercase. They decide who gets it, never the To header. The
	// list is empty for a message received before BunMail kept it (0.15.0).
	EnvelopeRecipients []string `json:"envelopeRecipients"`
	// RemoteIP, Helo and EnvelopeFrom say who delivered the message to BunMail:
	// the address of the server, the name it gave, and MAIL FROM. RemoteIP is
	// empty for a message received before BunMail kept them. EnvelopeFrom is also
	// empty for a bounce.
	RemoteIP     string `json:"remoteIp"`
	Helo         string `json:"helo"`
	EnvelopeFrom string `json:"envelopeFrom"`
	// ReceivedAt is when BunMail received the message.
	ReceivedAt time.Time `json:"receivedAt"`
}

// Page is one part of the list of received messages, oldest first.
type Page struct {
	Messages []Message
	// Next is the id to continue after, or empty on the last page.
	Next string
}

// SendingKey is an API key that lets one user send mail through BunMail.
type SendingKey struct {
	// ID identifies the key, for example to revoke it.
	ID string
	// Name is the label shown in BunMail's dashboard.
	Name string
	// Prefix is the start of the key, enough to recognise it.
	Prefix string
	// Senders are the only addresses the key may send from.
	Senders []string
	// Active is false once the key is revoked.
	Active bool
}

// Secret is a value that must not reach a log line or an error. Printing or
// logging it shows a placeholder; Reveal returns the value.
type Secret string

// redacted is what a Secret looks like when it is printed.
const redacted = "[redacted]"

// Reveal returns the value itself, for the one place that needs it.
func (s Secret) Reveal() string { return string(s) }

// String hides the value from fmt.
func (Secret) String() string { return redacted }

// GoString hides the value from fmt's %#v.
func (Secret) GoString() string { return redacted }

// LogValue hides the value from log/slog.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText hides the value from encoding/json, which log/slog uses for a
// struct that holds a Secret.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }
