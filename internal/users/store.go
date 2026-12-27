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

// user returns the user with this address.
func (s *Store) user(ctx context.Context, address string) (User, error) {
	return s.oneUser(ctx, "SELECT "+userColumns+" FROM users WHERE address = $1", address)
}

// userByID returns the user with this id.
func (s *Store) userByID(ctx context.Context, userID int64) (User, error) {
	return s.oneUser(ctx, "SELECT "+userColumns+" FROM users WHERE id = $1", userID)
}

// setStatus changes the status of a user and returns them as they are now.
func (s *Store) setStatus(ctx context.Context, userID int64, status string) (User, error) {
	return s.oneUser(ctx, "UPDATE users SET status = $2 WHERE id = $1 RETURNING "+userColumns, userID, status)
}

// oneUser returns the user a statement is about.
func (s *Store) oneUser(ctx context.Context, statement string, args ...any) (User, error) {
	rows, err := s.pool.Query(ctx, statement, args...)
	if err != nil {
		return User{}, fmt.Errorf("query user: %w", err)
	}
	user, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User])
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNoUser
	}
	if err != nil {
		return User{}, fmt.Errorf("read user: %w", err)
	}
	return user, nil
}

// delete removes a user. The schema removes everything that belongs to them.
func (s *Store) delete(ctx context.Context, userID int64) error {
	deleted, err := s.pool.Exec(ctx, "DELETE FROM users WHERE id = $1", userID)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if deleted.RowsAffected() == 0 {
		return ErrNoUser
	}
	return nil
}

// addAppPassword stores the hash of a new app password and the id of the key the
// same device sends with, for a user who is still active.
func (s *Store) addAppPassword(ctx context.Context, userID int64, name, label, hash, keyID string) (AppPassword, error) {
	const insert = `
		WITH device AS (
			INSERT INTO app_passwords (user_id, name, label, password_hash)
			SELECT id, $2, $3, $4 FROM users WHERE id = $1 AND status = 'active'
			RETURNING id, created_at),
		key AS (
			INSERT INTO sending_keys (bunmail_key_id, app_password_id) SELECT $5, id FROM device)
		SELECT id, created_at FROM device`
	device := AppPassword{Name: name, Label: label, CanSend: true}
	err := s.pool.QueryRow(ctx, insert, userID, name, label, hash, keyID).Scan(&device.ID, &device.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return AppPassword{}, ErrUserDisabled
	}
	if err != nil {
		return AppPassword{}, fmt.Errorf("insert app password: %w", known(err))
	}
	return device, nil
}

// liveAppPassword returns the id of the app password with this name that is not
// revoked.
func (s *Store) liveAppPassword(ctx context.Context, userID int64, name string) (int64, error) {
	const query = "SELECT id FROM app_passwords WHERE user_id = $1 AND name = $2 AND revoked_at IS NULL"
	var id int64
	err := s.pool.QueryRow(ctx, query, userID, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNoAppPassword
	}
	if err != nil {
		return 0, fmt.Errorf("find app password: %w", err)
	}
	return id, nil
}

// replaceSendingKey gives a device another key. The row of the old one stays
// without a device, which makes it one of unusedSendingKeys.
func (s *Store) replaceSendingKey(ctx context.Context, appPasswordID int64, keyID string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE sending_keys SET app_password_id = NULL WHERE app_password_id = $1", appPasswordID); err != nil {
			return fmt.Errorf("release sending key: %w", err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO sending_keys (bunmail_key_id, app_password_id) VALUES ($1, $2)", keyID, appPasswordID); err != nil {
			return fmt.Errorf("insert sending key: %w", err)
		}
		return nil
	})
}

// unusedSendingKeys returns the ids of the keys that must stop, oldest first.
// This is worked out from the devices and users and stored nowhere, so nothing
// that ends a device can forget its key.
func (s *Store) unusedSendingKeys(ctx context.Context) ([]string, error) {
	const query = `
		SELECT bunmail_key_id FROM sending_keys k
		WHERE NOT EXISTS (
			SELECT FROM app_passwords p JOIN users u ON u.id = p.user_id
			WHERE p.id = k.app_password_id AND p.revoked_at IS NULL AND u.status = 'active')
		ORDER BY created_at`
	rows, err := s.pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list unused sending keys: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list unused sending keys: %w", err)
	}
	return ids, nil
}

// forgetSendingKey removes the row of a revoked key.
func (s *Store) forgetSendingKey(ctx context.Context, keyID string) error {
	if _, err := s.pool.Exec(ctx, "DELETE FROM sending_keys WHERE bunmail_key_id = $1", keyID); err != nil {
		return fmt.Errorf("delete sending key: %w", err)
	}
	return nil
}

// selectDevices reads the fields of AppPassword, in order.
const selectDevices = `
	SELECT id, name, label, created_at, last_used_at, revoked_at,
		EXISTS (SELECT FROM sending_keys k WHERE k.app_password_id = p.id)
	FROM app_passwords p`

// liveDevice returns an app password of this user that is not revoked.
func (s *Store) liveDevice(ctx context.Context, userID, appPasswordID int64) (AppPassword, error) {
	rows, err := s.pool.Query(ctx, selectDevices+" WHERE user_id = $1 AND id = $2 AND revoked_at IS NULL", userID, appPasswordID)
	if err != nil {
		return AppPassword{}, fmt.Errorf("find app password: %w", err)
	}
	device, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[AppPassword])
	if errors.Is(err, pgx.ErrNoRows) {
		return AppPassword{}, ErrNoAppPassword
	}
	if err != nil {
		return AppPassword{}, fmt.Errorf("find app password: %w", err)
	}
	return device, nil
}

// appPasswords returns the app passwords of a user, oldest first.
func (s *Store) appPasswords(ctx context.Context, userID int64) ([]AppPassword, error) {
	rows, err := s.pool.Query(ctx, selectDevices+" WHERE user_id = $1 ORDER BY id", userID)
	if err != nil {
		return nil, fmt.Errorf("list app passwords: %w", err)
	}
	passwords, err := pgx.CollectRows(rows, pgx.RowToStructByPos[AppPassword])
	if err != nil {
		return nil, fmt.Errorf("list app passwords: %w", err)
	}
	return passwords, nil
}

// revokeAppPassword revokes a live app password of this user.
func (s *Store) revokeAppPassword(ctx context.Context, userID, appPasswordID int64) error {
	const update = "UPDATE app_passwords SET revoked_at = now() WHERE user_id = $1 AND id = $2 AND revoked_at IS NULL"
	revoked, err := s.pool.Exec(ctx, update, userID, appPasswordID)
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
