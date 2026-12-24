package mailboxes

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Store is the only place with SQL for mailboxes.
type Store struct{}

// NewStore returns a Store.
func NewStore() *Store {
	return &Store{}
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
