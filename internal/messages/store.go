package messages

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is the only place with SQL for messages.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store on pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// markIngested remembers the message for the user. It changes no row when the
// user already received it, even if they deleted it since. Two attempts at
// the same moment are safe too: the second waits here for the first one's
// transaction, then changes no row.
const markIngested = `
	INSERT INTO ingested_messages (user_id, bunmail_inbound_id)
	SELECT id, $2 FROM users WHERE id = $1
	ON CONFLICT (user_id, bunmail_inbound_id) DO NOTHING`

// wasIngested tells the two reasons apart for which markIngested changes no
// row: the message was already ingested, or there is no such user.
const wasIngested = `
	SELECT EXISTS (
		SELECT 1 FROM ingested_messages WHERE user_id = $1 AND bunmail_inbound_id = $2
	)`

// takeUID hands out the next UID and MODSEQ of the user's INBOX. The row lock
// it takes lasts until the commit, so UIDs become visible in order: a mail app
// that has seen UID 8 never misses a UID 7 that commits later.
const takeUID = `
	UPDATE mailboxes
	SET next_uid = next_uid + 1, highest_modseq = highest_modseq + 1
	WHERE user_id = $1 AND name = 'INBOX'
	RETURNING id, next_uid - 1, highest_modseq`

// insertMessage copies the size from the blob, so the two cannot disagree. It
// changes no row when the blob is unknown.
const insertMessage = `
	INSERT INTO messages (user_id, mailbox_id, uid, blob_id, bunmail_inbound_id, size, internal_date, modseq)
	SELECT $1, $2, $3, sha256, $5, size, $6, $7 FROM message_blobs WHERE sha256 = $4`

// AddToInbox stores one received message in the user's INBOX, once. It
// reports false when the user already received this message before, whether or
// not they still have it. Everything happens in one transaction: a message is
// remembered as ingested exactly when it is stored.
func (s *Store) AddToInbox(ctx context.Context, d *Delivery) (stored bool, err error) {
	if d.InboundID == "" || d.ReceivedAt.IsZero() {
		return false, ErrBadDelivery
	}

	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		marked, err := tx.Exec(ctx, markIngested, d.UserID, d.InboundID)
		if err != nil {
			return fmt.Errorf("mark as ingested: %w", err)
		}
		if marked.RowsAffected() == 0 {
			var known bool
			if err := tx.QueryRow(ctx, wasIngested, d.UserID, d.InboundID).Scan(&known); err != nil {
				return fmt.Errorf("check if ingested: %w", err)
			}
			if !known {
				return ErrNoInbox
			}
			return nil
		}

		var mailboxID, uid, modseq int64
		err = tx.QueryRow(ctx, takeUID, d.UserID).Scan(&mailboxID, &uid, &modseq)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoInbox
		}
		if err != nil {
			return fmt.Errorf("take uid: %w", err)
		}

		inserted, err := tx.Exec(ctx, insertMessage,
			d.UserID, mailboxID, uid, d.Blob[:], d.InboundID, d.ReceivedAt, modseq)
		if err != nil {
			return fmt.Errorf("insert message: %w", err)
		}
		if inserted.RowsAffected() == 0 {
			return ErrNoBlob
		}
		stored = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("add to inbox: %w", err)
	}
	return stored, nil
}
