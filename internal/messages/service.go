package messages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// BlobStore keeps the raw bytes of messages. DiskBlobs is the first one; S3
// can follow behind the same interface.
type BlobStore interface {
	// Put stores raw byte for byte. The bytes are durable when it returns, and
	// nothing is kept when raw ends with an error.
	Put(ctx context.Context, raw io.Reader) (Blob, error)
	// Open returns the bytes stored at key and their length, or ErrDamaged when
	// there are none.
	Open(ctx context.Context, key string) (raw Raw, size int64, err error)
}

// Service stores messages and reads them back.
type Service struct {
	store    *Store
	blobs    BlobStore
	watchers *watchers
}

// NewService returns a Service on the given stores.
func NewService(store *Store, blobs BlobStore) *Service {
	return &Service{store: store, blobs: blobs, watchers: newWatchers()}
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

// Receive stores one message from BunMail in the INBOX of each user, or in
// their Junk. The raw bytes are stored once and exactly as given. It returns how many users got a
// new message; one who already received it is not counted.
//
// The bytes come first and the rows after, so a crash in between leaves an
// unused file and never a message without its bytes. A failure for one user
// does not keep the others from their mail.
func (s *Service) Receive(ctx context.Context, incoming *Incoming) (stored int, err error) {
	blob, err := s.blobs.Put(ctx, bytes.NewReader(incoming.Raw))
	if err != nil {
		return 0, fmt.Errorf("receive message: %w", err)
	}
	if err := s.store.addBlob(ctx, blob); err != nil {
		return 0, fmt.Errorf("receive message: %w", err)
	}

	var errs []error
	for _, userID := range incoming.UserIDs {
		added, err := s.store.Deliver(ctx, &Delivery{
			UserID:     userID,
			InboundID:  incoming.InboundID,
			Blob:       blob.Digest,
			ReceivedAt: incoming.ReceivedAt,
			Junk:       incoming.Junk,
			SpamScore:  incoming.SpamScore,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("user %d: %w", userID, err))
			continue
		}
		if added {
			stored++
			s.watchers.changed(userID)
		}
	}
	return stored, errors.Join(errs...)
}

// Save stores the bytes of a message that is still arriving, for Append.
func (s *Service) Save(ctx context.Context, raw io.Reader) (Blob, error) {
	blob, err := s.blobs.Put(ctx, raw)
	if err != nil {
		return Blob{}, fmt.Errorf("save message: %w", err)
	}
	return blob, nil
}

// Append adds a message that Save stored to a folder of the user, and returns
// its UID. The same message can be added any number of times.
func (s *Service) Append(ctx context.Context, userID, mailboxID int64, upload *Upload) (uid uint32, err error) {
	date := upload.Date
	if date.IsZero() {
		date = time.Now()
	}
	if err := s.store.addBlob(ctx, upload.Blob); err != nil {
		return 0, fmt.Errorf("append message: %w", err)
	}
	uid, err = s.store.append(ctx, userID, mailboxID, upload.Blob.Digest, storable(upload.Flags), date)
	if err == nil {
		s.watchers.changed(userID)
	}
	return uid, err
}

// UIDs returns the UIDs in a folder of the user, in ascending order.
func (s *Service) UIDs(ctx context.Context, userID, mailboxID int64) ([]uint32, error) {
	return s.store.uids(ctx, userID, mailboxID)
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
