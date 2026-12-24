package users

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is the only place with SQL for users.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store on pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// idsByAddress returns the id of each address that belongs to a user. The
// addresses must be lowercase, as they are stored.
func (s *Store) idsByAddress(ctx context.Context, addresses []string) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, "SELECT address, id FROM users WHERE address = ANY ($1)", addresses)
	if err != nil {
		return nil, fmt.Errorf("query users: %w", err)
	}
	var (
		address string
		id      int64
		ids     = make(map[string]int64, len(addresses))
	)
	if _, err := pgx.ForEachRow(rows, []any{&address, &id}, func() error {
		ids[address] = id
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read users: %w", err)
	}
	return ids, nil
}

// errLabelTaken reports that the user already has an app password with the
// same label, revoked or not.
var errLabelTaken = errors.New("label already in use")

// Unique constraints of the schema that stand for something the caller did.
var uniqueErrors = map[string]error{
	"users_address_key":               ErrUserExists,
	"app_passwords_user_label_unique": errLabelTaken,
	"app_passwords_live_name_unique":  ErrNameTaken,
}

// known returns the error that a violated unique constraint stands for, or err
// itself.
func known(err error) error {
	const uniqueViolation = "23505"
	if violation, ok := errors.AsType[*pgconn.PgError](err); ok && violation.Code == uniqueViolation {
		if meaning, ok := uniqueErrors[violation.ConstraintName]; ok {
			return meaning
		}
	}
	return err
}

// userColumns are the fields of User, in order.
const userColumns = "id, address, status = 'disabled', created_at"

// create inserts a user and calls complete in the same transaction.
func (s *Store) create(ctx context.Context, address string, complete func(ctx context.Context, tx pgx.Tx, userID int64) error) (User, error) {
	var user User
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "INSERT INTO users (address) VALUES ($1) RETURNING "+userColumns, address)
		if err != nil {
			return fmt.Errorf("insert user: %w", err)
		}
		if user, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User]); err != nil {
			return fmt.Errorf("insert user: %w", known(err))
		}
		return complete(ctx, tx, user.ID)
	})
	if err != nil {
		return User{}, err
	}
	return user, nil
}

// list returns every user, sorted by address.
func (s *Store) list(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+userColumns+" FROM users ORDER BY address")
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	users, err := pgx.CollectRows(rows, pgx.RowToStructByPos[User])
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	return users, nil
}

// userID returns the id of the user with this address.
func (s *Store) userID(ctx context.Context, address string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, "SELECT id FROM users WHERE address = $1", address).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNoUser
	}
	if err != nil {
		return 0, fmt.Errorf("find user: %w", err)
	}
	return id, nil
}

// setStatus changes the status of a user.
func (s *Store) setStatus(ctx context.Context, address, status string) error {
	changed, err := s.pool.Exec(ctx, "UPDATE users SET status = $2 WHERE address = $1", address, status)
	if err != nil {
		return fmt.Errorf("update user: %w", err)
	}
	if changed.RowsAffected() == 0 {
		return ErrNoUser
	}
	return nil
}

// delete removes a user. The schema removes everything that belongs to them.
func (s *Store) delete(ctx context.Context, address string) error {
	deleted, err := s.pool.Exec(ctx, "DELETE FROM users WHERE address = $1", address)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if deleted.RowsAffected() == 0 {
		return ErrNoUser
	}
	return nil
}

// addAppPassword stores the hash of a new app password.
func (s *Store) addAppPassword(ctx context.Context, userID int64, name, label, hash string) error {
	const insert = "INSERT INTO app_passwords (user_id, name, label, password_hash) VALUES ($1, $2, $3, $4)"
	if _, err := s.pool.Exec(ctx, insert, userID, name, label, hash); err != nil {
		return fmt.Errorf("insert app password: %w", known(err))
	}
	return nil
}

// appPasswords returns the app passwords of a user, oldest first.
func (s *Store) appPasswords(ctx context.Context, userID int64) ([]AppPassword, error) {
	const query = `
		SELECT name, label, created_at, last_used_at, revoked_at
		FROM app_passwords WHERE user_id = $1 ORDER BY id`
	rows, err := s.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("list app passwords: %w", err)
	}
	passwords, err := pgx.CollectRows(rows, pgx.RowToStructByPos[AppPassword])
	if err != nil {
		return nil, fmt.Errorf("list app passwords: %w", err)
	}
	return passwords, nil
}

// revokeAppPassword revokes the live app password with this name.
func (s *Store) revokeAppPassword(ctx context.Context, userID int64, name string) error {
	const update = "UPDATE app_passwords SET revoked_at = now() WHERE user_id = $1 AND name = $2 AND revoked_at IS NULL"
	revoked, err := s.pool.Exec(ctx, update, userID, name)
	if err != nil {
		return fmt.Errorf("update app password: %w", err)
	}
	if revoked.RowsAffected() == 0 {
		return ErrNoAppPassword
	}
	return nil
}

// findLogin returns the hash to check a login against, or an empty one when
// there is none: the address or the label is unknown, the password is revoked
// or the user is disabled. The caller cannot tell these apart, and must not.
func (s *Store) findLogin(ctx context.Context, address, label string) (login Login, hash string, err error) {
	const query = `
		SELECT u.id, p.id, p.password_hash
		FROM users u JOIN app_passwords p ON p.user_id = u.id
		WHERE u.address = $1 AND u.status = 'active' AND p.label = $2 AND p.revoked_at IS NULL`
	err = s.pool.QueryRow(ctx, query, address, label).Scan(&login.UserID, &login.AppPasswordID, &hash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Login{}, "", fmt.Errorf("find login: %w", err)
	}
	return login, hash, nil
}

// loginActive reports whether the user is active and the app password live.
func (s *Store) loginActive(ctx context.Context, login Login) (bool, error) {
	const query = `
		SELECT EXISTS (
			SELECT FROM users u JOIN app_passwords p ON p.user_id = u.id
			WHERE u.id = $1 AND u.status = 'active' AND p.id = $2 AND p.revoked_at IS NULL)`
	var active bool
	if err := s.pool.QueryRow(ctx, query, login.UserID, login.AppPasswordID).Scan(&active); err != nil {
		return false, fmt.Errorf("check login again: %w", err)
	}
	return active, nil
}

// markUsed records a login, at most once a minute: mail apps open several
// connections at once.
func (s *Store) markUsed(ctx context.Context, appPasswordID int64) error {
	const update = `
		UPDATE app_passwords SET last_used_at = now()
		WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`
	if _, err := s.pool.Exec(ctx, update, appPasswordID); err != nil {
		return fmt.Errorf("record login: %w", err)
	}
	return nil
}
