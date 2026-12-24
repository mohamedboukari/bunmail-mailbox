package mailboxes

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is the only place with SQL for mailboxes.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store on pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// create adds folders to a user.
//
// UIDVALIDITY is the time of creation, as RFC 9051 suggests: a mail app that
// remembers a deleted folder of the same name sees a new number, and drops the
// old messages it had cached.
func (*Store) create(ctx context.Context, tx pgx.Tx, userID int64, folders []folder) error {
	const insert = `
		INSERT INTO mailboxes (user_id, name, special_use, uid_validity)
		SELECT $1, name, nullif(special_use, ''), extract(epoch FROM now())::bigint
		FROM unnest($2::text[], $3::text[]) AS f (name, special_use)`
	names, uses := make([]string, len(folders)), make([]string, len(folders))
	for i, f := range folders {
		names[i], uses[i] = f.name, f.specialUse
	}
	if _, err := tx.Exec(ctx, insert, userID, names, uses); err != nil {
		return fmt.Errorf("insert mailboxes: %w", err)
	}
	return nil
}

// list returns the folders of a user, INBOX first.
func (s *Store) list(ctx context.Context, userID int64) ([]Mailbox, error) {
	// The byte order of "C" does not depend on how the database was made.
	const query = `
		SELECT id, name, coalesce(special_use, '')
		FROM mailboxes WHERE user_id = $1
		ORDER BY name <> 'INBOX', name COLLATE "C"`
	rows, err := s.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("list mailboxes: %w", err)
	}
	folders, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Mailbox])
	if err != nil {
		return nil, fmt.Errorf("list mailboxes: %w", err)
	}
	return folders, nil
}

// status counts the messages of one folder. A single statement sees a single
// moment, so a message that arrives meanwhile is either in all of the numbers
// or in none.
func (s *Store) status(ctx context.Context, userID int64, name string) (Status, error) {
	const query = `
		SELECT b.id, b.name, coalesce(b.special_use, ''), b.uid_validity, b.next_uid, b.highest_modseq,
			count(m.id),
			count(m.id) FILTER (WHERE NOT '\Seen' = ANY (m.flags)),
			count(m.id) FILTER (WHERE '\Deleted' = ANY (m.flags)),
			coalesce(sum(m.size), 0)::bigint,
			coalesce(sum(m.size) FILTER (WHERE '\Deleted' = ANY (m.flags)), 0)::bigint
		FROM mailboxes b LEFT JOIN messages m ON m.mailbox_id = b.id AND m.user_id = b.user_id
		WHERE b.user_id = $1 AND b.name = $2
		GROUP BY b.id`
	var status Status
	err := s.pool.QueryRow(ctx, query, userID, name).Scan(
		&status.ID, &status.Name, &status.SpecialUse, &status.UIDValidity, &status.UIDNext, &status.ModSeq,
		&status.Messages, &status.Unseen, &status.Deleted, &status.Size, &status.DeletedSize)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrNoMailbox
	}
	if err != nil {
		return Status{}, fmt.Errorf("count messages: %w", err)
	}
	return status, nil
}
