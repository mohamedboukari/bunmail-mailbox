// Package messages stores the messages of every user: the raw bytes in a blob
// store, everything else in PostgreSQL. It takes in what BunMail received, and
// reads messages back for the IMAP server.
package messages

import (
	"crypto/sha256"
	"errors"
	"io"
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
	// ErrDamaged reports a message whose raw bytes are gone or have another
	// length than when they were stored. Trying again does not help.
	ErrDamaged = errors.New("raw message is damaged")
	// ErrBadFlag reports a flag that IMAP does not allow, and ErrFlagLimit too
	// many keywords or one that is too long.
	ErrBadFlag   = errors.New("flag is not allowed")
	ErrFlagLimit = errors.New("too many or too long keywords")
)

// Incoming is one message received by BunMail, for all of its users.
type Incoming struct {
	// InboundID is BunMail's id of the message.
	InboundID string
	// ReceivedAt is when BunMail received it (INTERNALDATE).
	ReceivedAt time.Time
	// Raw is the message exactly as it was received.
	Raw []byte
	// UserIDs are the users who get it.
	UserIDs []int64
	// Junk puts it in Junk and not in the INBOX.
	Junk bool
	// SpamScore is what the spam check said, or nil when there was none.
	SpamScore *float64
}

// Delivery is one message received by BunMail, for one user.
type Delivery struct {
	// UserID owns the folder the message goes to.
	UserID int64
	// InboundID is BunMail's id of the message. Together with UserID it is
	// what keeps a message from being stored twice.
	InboundID string
	// Blob is the sha256 of the raw message, already in the blob store.
	Blob [sha256.Size]byte
	// ReceivedAt is when BunMail received the message (INTERNALDATE).
	ReceivedAt time.Time
	// Junk asks for the Junk folder. A user without one gets it in the INBOX.
	Junk bool
	// SpamScore is what the spam check said, or nil when there was none.
	SpamScore *float64
}

// Blob names the raw bytes of a message in the blob store.
type Blob struct {
	Digest [sha256.Size]byte
	Key    string
	Size   int64
}

// Upload is a message that a mail app stores itself, like a sent one.
type Upload struct {
	Blob Blob
	// Flags can hold anything. The ones that cannot be stored are left out.
	Flags []string
	// Date is the arrival date to show (INTERNALDATE), or zero for now.
	Date time.Time
}

// Message is a stored message without its bytes.
type Message struct {
	UID uint32
	// Size is the length of the raw message.
	Size int64
	// InternalDate is when the message arrived.
	InternalDate time.Time
	// Flags holds system flags with their backslash (`\Seen`) and keywords.
	Flags []string
	// blobKey is where the blob store has the bytes.
	blobKey string
}

// Raw gives access to the bytes of a message without loading them all.
type Raw interface {
	io.ReaderAt
	io.Closer
}
