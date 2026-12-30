// Package spam asks rspamd whether a received message is spam. It only gives
// an opinion: internal/ingest decides what happens to the message.
package spam

import (
	"errors"
	"fmt"
)

// ErrBadResponse reports an answer that is not what rspamd sends.
var ErrBadResponse = errors.New("unexpected rspamd response")

// StatusError is an answer from rspamd with an error status. It never holds the
// response body.
type StatusError struct {
	StatusCode int
}

// Error names the status.
func (e *StatusError) Error() string { return fmt.Sprintf("rspamd answered %d", e.StatusCode) }

// Message is what rspamd needs to know about a message. Everything but Raw
// comes from BunMail, which has it from the connection of the sending server.
type Message struct {
	// ID is BunMail's id. rspamd shows it in its log.
	ID string
	// Raw is the message as it was received.
	Raw []byte
	// RemoteIP is the address of the sending server. Empty means unknown, and
	// then only the content is checked.
	RemoteIP string
	// Helo is the name that server gave.
	Helo string
	// EnvelopeFrom is the MAIL FROM address, empty for a bounce.
	EnvelopeFrom string
	// Recipients are the envelope recipients.
	Recipients []string
}

// Verdict is rspamd's opinion of a message.
type Verdict struct {
	// Spam reports that the message belongs in Junk.
	Spam bool
	// Score is the sum of all rules: the higher, the more likely spam.
	Score float64
	// Rules are the names of the rules that changed the score, the strongest
	// first. They come from rspamd's configuration, never from the message.
	Rules []string
}
