// Package messages stores the messages of every user: the raw bytes in a blob
// store, everything else in PostgreSQL. For now it only takes in messages
// received by BunMail; the reads arrive with the IMAP milestone (docs/plan.md).
package messages

import (
	"crypto/sha256"
	"errors"
	"time"
)

// Errors a caller can check for.
var (
	// ErrNoInbox reports a user without an INBOX, or no such user. Nothing is
	// stored and nothing is remembered, so a later attempt can still succeed.
	ErrNoInbox = errors.New("user has no INBOX")
	// ErrNoBlob reports a message whose raw bytes were never recorded. The
	// blob always comes first.
	ErrNoBlob = errors.New("message blob is unknown")
	// ErrBadDelivery reports a Delivery that is missing its inbound id or its
	// received time.
	ErrBadDelivery = errors.New("delivery is incomplete")
)

// Delivery is one message received by BunMail, for one user.
type Delivery struct {
	// UserID owns the INBOX the message goes to.
	UserID int64
	// InboundID is BunMail's id of the message. Together with UserID it is
	// what keeps a message from being stored twice.
	InboundID string
	// Blob is the sha256 of the raw message, already in the blob store.
	Blob [sha256.Size]byte
	// ReceivedAt is when BunMail received the message (INTERNALDATE).
	ReceivedAt time.Time
}
