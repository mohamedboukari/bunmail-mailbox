package messages

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"
)

// BlobStore keeps the raw bytes of messages. DiskBlobs is the first one; S3
// can follow behind the same interface.
type BlobStore interface {
	// Put stores raw byte for byte and returns its sha256 and its place in the
	// store. The bytes are durable when it returns.
	Put(ctx context.Context, raw []byte) (digest [sha256.Size]byte, key string, err error)
	// Open returns the bytes stored at key and their length, or ErrDamaged when
	// there are none.
	Open(ctx context.Context, key string) (raw Raw, size int64, err error)
}

// Service stores messages and reads them back.
type Service struct {
	store *Store
	blobs BlobStore
}

// NewService returns a Service on the given stores.
func NewService(store *Store, blobs BlobStore) *Service {
	return &Service{store: store, blobs: blobs}
}

// NotIngested returns which of the users never received this BunMail message.
// A user who received it and deleted it since is not among them.
func (s *Service) NotIngested(ctx context.Context, inboundID string, userIDs []int64) ([]int64, error) {
	missing, err := s.store.notIngested(ctx, inboundID, userIDs)
	if err != nil {
		return nil, fmt.Errorf("find users without the message: %w", err)
	}
	return missing, nil
}

// Receive stores one message from BunMail in the INBOX of each user. The raw
// bytes are stored once and exactly as given. It returns how many users got a
// new message; one who already received it is not counted.
//
// The bytes come first and the rows after, so a crash in between leaves an
// unused file and never a message without its bytes. A failure for one user
// does not keep the others from their mail.
func (s *Service) Receive(ctx context.Context, inboundID string, receivedAt time.Time, raw []byte, userIDs []int64) (stored int, err error) {
	digest, key, err := s.blobs.Put(ctx, raw)
	if err != nil {
		return 0, fmt.Errorf("receive message: %w", err)
	}
	if err := s.store.addBlob(ctx, digest, key, int64(len(raw))); err != nil {
		return 0, fmt.Errorf("receive message: %w", err)
	}

	var errs []error
	for _, userID := range userIDs {
		added, err := s.store.AddToInbox(ctx, &Delivery{
			UserID:     userID,
			InboundID:  inboundID,
			Blob:       digest,
			ReceivedAt: receivedAt,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("user %d: %w", userID, err))
			continue
		}
		if added {
			stored++
		}
	}
	return stored, errors.Join(errs...)
}

// UIDs returns the UIDs in a folder of the user that are higher than after, in
// ascending order.
func (s *Service) UIDs(ctx context.Context, userID, mailboxID int64, after uint32) ([]uint32, error) {
	return s.store.uids(ctx, userID, mailboxID, after)
}

// Get returns the messages with these UIDs in a folder of the user, by
// ascending UID. One that does not exist is left out.
func (s *Service) Get(ctx context.Context, userID, mailboxID int64, uids []uint32) ([]Message, error) {
	return s.store.get(ctx, userID, mailboxID, uids)
}

// Open returns the raw bytes of a message that Get returned, exactly as they
// were received. The caller closes them.
func (s *Service) Open(ctx context.Context, message *Message) (Raw, error) {
	raw, size, err := s.blobs.Open(ctx, message.blobKey)
	if err != nil {
		return nil, fmt.Errorf("open message: %w", err)
	}
	if size != message.Size {
		return nil, errors.Join(fmt.Errorf("open message: %d bytes instead of %d: %w", size, message.Size, ErrDamaged), raw.Close())
	}
	return raw, nil
}
