package messages

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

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

// takeUID hands out the next UID and MODSEQ of the user's INBOX, or of their
// Junk when $2 is true and they have one. False sorts first. The row lock
// it takes lasts until the commit, so UIDs become visible in order: a mail app
// that has seen UID 8 never misses a UID 7 that commits later.
const takeUID = `
	UPDATE mailboxes
	SET next_uid = next_uid + 1, highest_modseq = highest_modseq + 1
	WHERE user_id = $1 AND id = (
		SELECT id FROM mailboxes
		WHERE user_id = $1 AND (name = 'INBOX' OR ($2 AND special_use = '\Junk'))
		ORDER BY name = 'INBOX' LIMIT 1
	)
	RETURNING id, next_uid - 1, highest_modseq`

// takeUIDIn does the same in any folder.
const takeUIDIn = `
	UPDATE mailboxes
	SET next_uid = next_uid + 1, highest_modseq = highest_modseq + 1
	WHERE user_id = $1 AND id = $2
	RETURNING next_uid - 1, highest_modseq`

// insertMessage copies the size from the blob, so the two cannot disagree. It
// changes no row when the blob is unknown.
const insertMessage = `
	INSERT INTO messages (user_id, mailbox_id, uid, blob_id, bunmail_inbound_id, size, internal_date, modseq, flags, spam_score)
	SELECT $1, $2, $3, sha256, $5, size, $6, $7, $8, $9 FROM message_blobs WHERE sha256 = $4`

// Deliver stores one received message in the user's INBOX or Junk, once. It
// reports false when the user already received this message before, whether or
// not they still have it. Everything happens in one transaction: a message is
// remembered as ingested exactly when it is stored.
func (s *Store) Deliver(ctx context.Context, d *Delivery) (stored bool, err error) {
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
		err = tx.QueryRow(ctx, takeUID, d.UserID, d.Junk).Scan(&mailboxID, &uid, &modseq)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoInbox
		}
		if err != nil {
			return fmt.Errorf("take uid: %w", err)
		}

		inserted, err := tx.Exec(ctx, insertMessage,
			d.UserID, mailboxID, uid, d.Blob[:], d.InboundID, d.ReceivedAt, modseq, []string{}, d.SpamScore)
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
		return false, fmt.Errorf("deliver: %w", err)
	}
	return stored, nil
}

// append adds a message to a folder and returns its UID.
func (s *Store) append(ctx context.Context, userID, mailboxID int64, blob [sha256.Size]byte, flags []string, date time.Time) (uid uint32, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var modseq int64
		if err := tx.QueryRow(ctx, takeUIDIn, userID, mailboxID).Scan(&uid, &modseq); err != nil {
			return fmt.Errorf("take uid: %w", err)
		}
		// It did not come from BunMail, so it has no inbound id.
		inserted, err := tx.Exec(ctx, insertMessage, userID, mailboxID, uid, blob[:], nil, date, modseq, flags, nil)
		if err != nil {
			return fmt.Errorf("insert message: %w", err)
		}
		if inserted.RowsAffected() == 0 {
			return ErrNoBlob
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("append message: %w", err)
	}
	return uid, nil
}

// notIngested returns the given users without a record of the message, in the
// order of their ids.
func (s *Store) notIngested(ctx context.Context, inboundID string, userIDs []int64) ([]int64, error) {
	const query = `
		SELECT wanted.id FROM unnest($1::bigint[]) AS wanted (id)
		WHERE NOT EXISTS (
			SELECT 1 FROM ingested_messages i
			WHERE i.user_id = wanted.id AND i.bunmail_inbound_id = $2
		)
		ORDER BY wanted.id`
	rows, err := s.pool.Query(ctx, query, userIDs, inboundID)
	if err != nil {
		return nil, fmt.Errorf("query ingested messages: %w", err)
	}
	missing, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("read ingested messages: %w", err)
	}
	return missing, nil
}

// addBlob records a blob that is already in the blob store. The digest names
// the content, so a blob that is already known needs no change.
func (s *Store) addBlob(ctx context.Context, blob Blob) error {
	const insert = `
		INSERT INTO message_blobs (sha256, size, storage_key) VALUES ($1, $2, $3)
		ON CONFLICT (sha256) DO NOTHING`
	if _, err := s.pool.Exec(ctx, insert, blob.Digest[:], blob.Size, blob.Key); err != nil {
		return fmt.Errorf("record blob: %w", err)
	}
	return nil
}

// uids returns the UIDs of a folder.
func (s *Store) uids(ctx context.Context, userID, mailboxID int64) ([]uint32, error) {
	const query = "SELECT uid FROM messages WHERE user_id = $1 AND mailbox_id = $2 ORDER BY uid"
	rows, err := s.pool.Query(ctx, query, userID, mailboxID)
	if err != nil {
		return nil, fmt.Errorf("list uids: %w", err)
	}
	uids, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
	if err != nil {
		return nil, fmt.Errorf("list uids: %w", err)
	}
	return uids, nil
}

// get returns messages of a folder, by ascending UID.
func (s *Store) get(ctx context.Context, userID, mailboxID int64, uids []uint32) ([]Message, error) {
	const query = `
		SELECT m.uid, m.size, m.internal_date, m.flags, b.storage_key
		FROM messages m JOIN message_blobs b ON b.sha256 = m.blob_id
		WHERE m.user_id = $1 AND m.mailbox_id = $2 AND m.uid = ANY ($3::bigint[])
		ORDER BY m.uid`
	rows, err := s.pool.Query(ctx, query, userID, mailboxID, uids)
	if err != nil {
		return nil, fmt.Errorf("get messages: %w", err)
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m Message, err error) {
		err = row.Scan(&m.UID, &m.Size, &m.InternalDate, &m.Flags, &m.blobKey)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("get messages: %w", err)
	}
	return found, nil
}

// lockMailbox and advanceModSeq frame every change to the messages of a folder.
// The row lock lasts until the commit, as in Deliver. So changes become
// visible in the order of their MODSEQ: a session that has seen 8 never misses
// a 7 that commits later.
const (
	lockMailbox   = "SELECT highest_modseq FROM mailboxes WHERE user_id = $1 AND id = $2 FOR NO KEY UPDATE"
	advanceModSeq = "UPDATE mailboxes SET highest_modseq = $3 WHERE user_id = $1 AND id = $2"
)

// changeFlags changes the flags of messages in one transaction.
func (s *Store) changeFlags(ctx context.Context, userID, mailboxID int64, uids []uint32, change FlagChange) (result FlagResult, err error) {
	const (
		current = `
			SELECT uid, flags FROM messages
			WHERE user_id = $1 AND mailbox_id = $2 AND uid = ANY ($3::bigint[]) ORDER BY uid`
		// An array cannot hold arrays of different lengths, so the flags of each
		// message come as one text. No flag has a space.
		update = `
			UPDATE messages m SET flags = string_to_array(changed.flags, ' '), modseq = $3
			FROM unnest($4::bigint[], $5::text[]) AS changed (uid, flags)
			WHERE m.user_id = $1 AND m.mailbox_id = $2 AND m.uid = changed.uid`
	)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, lockMailbox, userID, mailboxID).Scan(&result.Before); err != nil {
			return fmt.Errorf("lock mailbox: %w", err)
		}
		result.After = result.Before
		rows, err := tx.Query(ctx, current, userID, mailboxID, uids)
		if err != nil {
			return fmt.Errorf("read flags: %w", err)
		}
		if result.Messages, err = pgx.CollectRows(rows, pgx.RowToStructByPos[MessageFlags]); err != nil {
			return fmt.Errorf("read flags: %w", err)
		}

		var changedUIDs []uint32
		var changedFlags []string
		for i := range result.Messages {
			message := &result.Messages[i]
			flags, changed, err := change.apply(message.Flags)
			if err != nil {
				return err
			}
			if changed {
				message.Flags = flags
				changedUIDs = append(changedUIDs, message.UID)
				changedFlags = append(changedFlags, strings.Join(flags, " "))
			}
		}
		if len(changedUIDs) == 0 {
			return nil
		}
		result.After++
		if _, err := tx.Exec(ctx, update, userID, mailboxID, result.After, changedUIDs, changedFlags); err != nil {
			return fmt.Errorf("write flags: %w", err)
		}
		if _, err := tx.Exec(ctx, advanceModSeq, userID, mailboxID, result.After); err != nil {
			return fmt.Errorf("advance modseq: %w", err)
		}
		return nil
	})
	if err != nil {
		return FlagResult{}, fmt.Errorf("change flags: %w", err)
	}
	return result, nil
}

// changes returns what is newer than the MODSEQ since. It is one statement, so
// that all of it is from the same moment. Most of the time nothing changed, and
// only the mailbox is read.
func (s *Store) changes(ctx context.Context, userID, mailboxID, since int64) (Changes, error) {
	const query = `
		SELECT b.highest_modseq, (SELECT count(*) FROM messages WHERE user_id = $1 AND mailbox_id = $2), m.uid, m.flags
		FROM mailboxes b LEFT JOIN messages m ON m.mailbox_id = b.id AND m.user_id = b.user_id AND m.modseq > $3
		WHERE b.user_id = $1 AND b.id = $2 AND b.highest_modseq > $3
		ORDER BY m.uid`
	rows, err := s.pool.Query(ctx, query, userID, mailboxID, since)
	if err != nil {
		return Changes{}, fmt.Errorf("list changes: %w", err)
	}
	result := Changes{ModSeq: since}
	var uid *uint32
	var flags []string
	_, err = pgx.ForEachRow(rows, []any{&result.ModSeq, &result.Count, &uid, &flags}, func() error {
		// There is no message when the changed ones are gone since.
		if uid != nil {
			result.Messages = append(result.Messages, MessageFlags{UID: *uid, Flags: flags})
		}
		return nil
	})
	if err != nil {
		return Changes{}, fmt.Errorf("list changes: %w", err)
	}
	return result, nil
}

// deleted returns the UIDs with the flag \Deleted in a folder.
func (s *Store) deleted(ctx context.Context, userID, mailboxID int64) ([]uint32, error) {
	const query = `
		SELECT uid FROM messages
		WHERE user_id = $1 AND mailbox_id = $2 AND '\Deleted' = ANY (flags) ORDER BY uid`
	rows, err := s.pool.Query(ctx, query, userID, mailboxID)
	if err != nil {
		return nil, fmt.Errorf("list deleted messages: %w", err)
	}
	uids, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
	if err != nil {
		return nil, fmt.Errorf("list deleted messages: %w", err)
	}
	return uids, nil
}

// expunge removes messages with the flag \Deleted in one transaction, under the
// same row lock as changeFlags. So the flag cannot go away in between, and
// whoever sees the new MODSEQ also sees that the messages are gone.
func (s *Store) expunge(ctx context.Context, userID, mailboxID int64, uids []uint32) (removed []uint32, err error) {
	const remove = `
		WITH removed AS (
			DELETE FROM messages
			WHERE user_id = $1 AND mailbox_id = $2 AND uid = ANY ($3::bigint[]) AND '\Deleted' = ANY (flags)
			RETURNING uid
		)
		SELECT uid FROM removed ORDER BY uid`
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var modseq int64
		if err := tx.QueryRow(ctx, lockMailbox, userID, mailboxID).Scan(&modseq); err != nil {
			return fmt.Errorf("lock mailbox: %w", err)
		}
		rows, err := tx.Query(ctx, remove, userID, mailboxID, uids)
		if err != nil {
			return fmt.Errorf("delete messages: %w", err)
		}
		if removed, err = pgx.CollectRows(rows, pgx.RowTo[uint32]); err != nil {
			return fmt.Errorf("delete messages: %w", err)
		}
		if len(removed) == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, advanceModSeq, userID, mailboxID, modseq+1); err != nil {
			return fmt.Errorf("advance modseq: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("expunge: %w", err)
	}
	return removed, nil
}

// copy adds messages of one folder to another. A copy has no inbound id: that
// one says which message BunMail delivered, and a user has it only once.
func (s *Store) copy(ctx context.Context, userID, source, target int64, uids []uint32) (Copied, error) {
	const insert = `
		INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, flags, modseq, spam_score)
		SELECT m.user_id, $3, copied.target, m.blob_id, m.size, m.internal_date, m.flags, $4, m.spam_score
		FROM messages m JOIN unnest($5::bigint[], $6::bigint[]) AS copied (source, target) ON copied.source = m.uid
		WHERE m.user_id = $1 AND m.mailbox_id = $2`
	return s.transfer(ctx, insert, userID, source, target, uids)
}

// move puts messages in another folder. It changes their rows, so they stay
// what they were for everything else.
func (s *Store) move(ctx context.Context, userID, source, target int64, uids []uint32) (Copied, error) {
	const update = `
		UPDATE messages m SET mailbox_id = $3, uid = moved.target, modseq = $4
		FROM unnest($5::bigint[], $6::bigint[]) AS moved (source, target)
		WHERE m.user_id = $1 AND m.mailbox_id = $2 AND m.uid = moved.source`
	return s.transfer(ctx, update, userID, source, target, uids)
}

// transfer runs the statement of copy or move in one transaction, under the
// row locks of both folders. They are always taken in the same order, so two
// moves in opposite directions do not wait for each other forever.
func (s *Store) transfer(ctx context.Context, statement string, userID, source, target int64, uids []uint32) (copied Copied, err error) {
	const (
		lock = `
			SELECT id, next_uid, highest_modseq FROM mailboxes
			WHERE user_id = $1 AND id IN ($2, $3) ORDER BY id FOR NO KEY UPDATE`
		existing = `
			SELECT uid FROM messages
			WHERE user_id = $1 AND mailbox_id = $2 AND uid = ANY ($3::bigint[]) ORDER BY uid`
		// A copy changes nothing in the source folder. Its MODSEQ goes up all
		// the same, which costs the sessions there one look.
		advance = `
			UPDATE mailboxes
			SET next_uid = next_uid + CASE WHEN id = $3 THEN $4::bigint ELSE 0 END, highest_modseq = highest_modseq + 1
			WHERE user_id = $1 AND id IN ($2, $3)`
	)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, lock, userID, source, target)
		if err != nil {
			return fmt.Errorf("lock mailboxes: %w", err)
		}
		var id, modseq, targetModSeq int64
		var uid, nextUID uint32
		found := map[int64]bool{}
		_, err = pgx.ForEachRow(rows, []any{&id, &uid, &modseq}, func() error {
			found[id] = true
			if id == target {
				nextUID, targetModSeq = uid, modseq
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("lock mailboxes: %w", err)
		}
		if !found[source] || !found[target] {
			return errors.New("a mailbox is gone")
		}

		rows, err = tx.Query(ctx, existing, userID, source, uids)
		if err != nil {
			return fmt.Errorf("read uids: %w", err)
		}
		if copied.Source, err = pgx.CollectRows(rows, pgx.RowTo[uint32]); err != nil {
			return fmt.Errorf("read uids: %w", err)
		}
		if len(copied.Source) == 0 {
			return nil
		}
		copied.Target = make([]uint32, len(copied.Source))
		for i := range copied.Target {
			// After the highest UID comes 0, which the table does not accept.
			copied.Target[i] = nextUID + uint32(i)
		}
		if _, err := tx.Exec(ctx, statement, userID, source, target, targetModSeq+1, copied.Source, copied.Target); err != nil {
			return fmt.Errorf("write messages: %w", err)
		}
		if _, err := tx.Exec(ctx, advance, userID, source, target, len(copied.Source)); err != nil {
			return fmt.Errorf("advance uid and modseq: %w", err)
		}
		return nil
	})
	if err != nil {
		return Copied{}, fmt.Errorf("copy or move: %w", err)
	}
	return copied, nil
}
