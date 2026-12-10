// Package ingest receives BunMail's email.received webhook and, from the
// ingest milestone on, fetches each new message and stores it per envelope
// recipient. For now it holds the receiver: the HTTP handler, the signature
// check and the queue the handler hands verified events to.
package ingest

import "errors"

// Reasons a webhook request is refused. The HTTP response never says which
// one it was; the reason only goes to the log.
var (
	// ErrMissingHeader reports a request without the signature or the
	// timestamp header.
	ErrMissingHeader = errors.New("signature or timestamp header missing")
	// ErrBadTimestamp reports a timestamp header that is not Unix seconds.
	ErrBadTimestamp = errors.New("timestamp is not a unix time")
	// ErrStaleTimestamp reports a timestamp outside the tolerance window.
	ErrStaleTimestamp = errors.New("timestamp outside the tolerance window")
	// ErrBadSignature reports a signature that is not the HMAC of the request.
	ErrBadSignature = errors.New("signature does not match")
	// ErrReplay reports a correctly signed request that was already accepted.
	ErrReplay = errors.New("request was already received")
	// ErrBadInboundID reports an event whose inbound email id is missing or
	// not in the expected shape.
	ErrBadInboundID = errors.New("inbound email id missing or malformed")
	// ErrQueueFull reports that the service cannot take more work right now.
	// BunMail retries the delivery later.
	ErrQueueFull = errors.New("ingest queue is full")
)

// eventEmailReceived is the only BunMail event this service acts on.
const eventEmailReceived = "email.received"

// webhookEvent is the part of BunMail's webhook body that ingest reads. The
// body also carries the sender, the recipients and the subject; they are
// left out on purpose, so they can never reach a log line from here, and
// routing uses the envelope recipients fetched from BunMail, never these.
type webhookEvent struct {
	Event string `json:"event"`
	Data  struct {
		InboundEmailID string `json:"inboundEmailId"`
	} `json:"data"`
}
