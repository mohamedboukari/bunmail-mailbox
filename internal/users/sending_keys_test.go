package users

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
)

// errDown is what the client returns when BunMail cannot be reached.
var errDown = errors.New("connection refused")

// fakeKeys is a BunMail that only has keys.
type fakeKeys struct {
	mutex sync.Mutex
	// names holds the name and address of every key that works, by id.
	names map[string]string
	// created and asked count the calls that made a key and that wanted to
	// revoke one.
	created, asked int
	// createError and revokeError decide about a call, when they are set.
	createError func() error
	revokeError func(keyID string) error
}

func (f *fakeKeys) CreateSendingKey(_ context.Context, name, address string) (bunmail.SendingKey, bunmail.Secret, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	if f.createError != nil {
		if err := f.createError(); err != nil {
			return bunmail.SendingKey{}, "", err
		}
	}
	f.created++
	id := fmt.Sprintf("key_%d", f.created)
	f.names[id] = name + " " + address
	return bunmail.SendingKey{ID: id}, bunmail.Secret("private-" + id), nil
}

func (f *fakeKeys) RevokeSendingKey(ctx context.Context, keyID string) error {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.asked++
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.revokeError != nil {
		if err := f.revokeError(keyID); err != nil {
			return err
		}
	}
	delete(f.names, keyID)
	return nil
}

// set changes how the fake answers.
func (f *fakeKeys) set(createError func() error, revokeError func(string) error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.createError, f.revokeError = createError, revokeError
}

// working returns the ids of the keys that still work.
func (f *fakeKeys) working() []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	ids := make([]string, 0, len(f.names))
	for id := range f.names {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (f *fakeKeys) wantWorking(t *testing.T, step string, want ...string) {
	t.Helper()
	if got := f.working(); !slices.Equal(got, want) {
		t.Errorf("%s: keys that work = %v, want %v", step, got, want)
	}
}

func down() error             { return errDown }
func downForAll(string) error { return errDown }

// newKeysService returns a Service with its fake BunMail.
func newKeysService(t *testing.T) (*Service, *pgxpool.Pool, *fakeKeys) {
	t.Helper()
	service, pool := newTestService(t)
	keys, ok := service.keys.(*fakeKeys)
	if !ok {
		t.Fatalf("keys = %T", service.keys)
	}
	return service, pool, keys
}

// canSend returns the devices of alice as "name yes" or "name no".
func canSend(t *testing.T, service *Service) (list []string) {
	t.Helper()
	passwords, err := service.AppPasswords(t.Context(), alice)
	if err != nil {
		t.Fatalf("AppPasswords() error = %v", err)
	}
	for i := range passwords {
		list = append(list, fmt.Sprintf("%s %t", passwords[i].Name, passwords[i].CanSend))
	}
	return list
}

func TestAddAppPasswordCreatesASendingKey(t *testing.T) {
	t.Parallel()

	service, pool, keys := newKeysService(t)
	if _, err := service.Create(t.Context(), alice); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if keys.created != 0 {
		t.Error("a user without a device has a key")
	}
	got, err := service.AddAppPassword(t.Context(), "Alice@Example.com", " phone ")
	if err != nil {
		t.Fatalf("AddAppPassword() error = %v", err)
	}
	if got.Address != alice || got.SendingKey.Reveal() != "private-key_1" {
		t.Errorf("AddAppPassword() = %q, %q", got.Address, got.SendingKey.Reveal())
	}
	if _, err := service.Authenticate(t.Context(), office, alice, got.AppPassword.Reveal()); err != nil {
		t.Errorf("login error = %v", err)
	}
	if name := keys.names["key_1"]; name != "Mailbox: phone "+alice {
		t.Errorf("key = %q", name)
	}
	addPassword(t, service, alice, "laptop")
	keys.wantWorking(t, "two devices", "key_1", "key_2")
	if got := canSend(t, service); !slices.Equal(got, []string{"phone true", "laptop true"}) {
		t.Errorf("devices = %v", got)
	}

	// Neither printing the credentials nor the database shows a secret.
	if text := fmt.Sprintf("%v %+v", got, got); strings.Contains(text, "private") || strings.Contains(text, got.AppPassword.Reveal()) {
		t.Errorf("printed as %s", text)
	}
	rows, err := pool.Query(t.Context(), "SELECT k::text FROM sending_keys k UNION ALL SELECT p::text FROM app_passwords p")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	stored, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(stored) != 4 {
		t.Fatalf("rows = %v, %v, want 4", stored, err)
	}
	if strings.Contains(strings.Join(stored, "\n"), "private") {
		t.Error("the database holds a sending key")
	}
}

// Both passwords or none, and never a key that nobody uses.
func TestAddAppPasswordFails(t *testing.T) {
	t.Parallel()

	service, pool, keys := newKeysService(t)
	addUser(t, service, alice)
	addUser(t, service, bob)
	if err := service.Disable(t.Context(), bob); err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	keys.wantWorking(t, "start", "key_1")

	want := func(step, address, device string, want error, created int) {
		t.Helper()
		before := keys.created
		if got, err := service.AddAppPassword(t.Context(), address, device); !errors.Is(err, want) || got != (Credentials{}) {
			t.Errorf("%s: AddAppPassword() error = %v, want %v", step, err, want)
		}
		if made := keys.created - before; made != created {
			t.Errorf("%s: %d keys made, want %d", step, made, created)
		}
		keys.wantWorking(t, step, "key_1")
	}
	want("name taken", alice, "phone", ErrNameTaken, 0)
	want("disabled user", bob, "laptop", ErrUserDisabled, 0)
	keys.set(down, nil)
	want("BunMail is down", alice, "laptop", errDown, 0)
	if got := canSend(t, service); !slices.Equal(got, []string{"phone true"}) {
		t.Errorf("devices = %v", got)
	}

	// The user is disabled and the operator gives up while BunMail makes the key.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	keys.set(func() error {
		_, err := pool.Exec(t.Context(), "UPDATE users SET status = 'disabled' WHERE address = $1", alice)
		return err
	}, nil)
	want("disabled meanwhile", alice, "laptop", ErrUserDisabled, 1)
	if _, err := pool.Exec(t.Context(), "UPDATE users SET status = 'active' WHERE address = $1", alice); err != nil {
		t.Fatalf("enable: %v", err)
	}
	keys.set(func() error { cancel(); return nil }, nil)
	if _, err := service.AddAppPassword(ctx, alice, "laptop"); !errors.Is(err, context.Canceled) {
		t.Errorf("interrupted: error = %v", err)
	}
	keys.wantWorking(t, "interrupted", "key_1")

	// When the key cannot be revoked either, the error says both.
	keys.set(func() error {
		_, err := pool.Exec(t.Context(), "UPDATE users SET status = 'disabled' WHERE address = $1", alice)
		return err
	}, downForAll)
	if _, err := service.AddAppPassword(t.Context(), alice, "laptop"); !errors.Is(err, ErrUserDisabled) || !errors.Is(err, errDown) {
		t.Errorf("both fail: error = %v", err)
	}
}

// Whatever ends a device also ends its key: at once when BunMail answers, and
// otherwise as soon as it does.
func TestWhatRevokesASendingKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		change func(ctx context.Context, s *Service) error
		// working are the keys that remain. Alice has key_1 (phone) and key_2
		// (laptop), Bob has key_3.
		working []string
		// devices are Alice's devices afterwards, nil when she is gone.
		devices []string
	}{
		{"revoke", func(ctx context.Context, s *Service) error { return s.RevokeAppPassword(ctx, alice, "phone") }, []string{"key_2", "key_3"}, []string{"phone false", "laptop true"}},
		{"disable", func(ctx context.Context, s *Service) error { return s.Disable(ctx, alice) }, []string{"key_3"}, []string{"phone false", "laptop false"}},
		{"delete", func(ctx context.Context, s *Service) error { return s.Delete(ctx, alice) }, []string{"key_3"}, nil},
		{"renew", func(ctx context.Context, s *Service) error {
			key, err := s.RenewSendingKey(ctx, alice, "phone")
			if key.Reveal() != "private-key_4" {
				return fmt.Errorf("new key = %q, error = %v", key.Reveal(), err) //nolint:errorlint // must not pass for the error that is expected
			}
			return err
		}, []string{"key_2", "key_3", "key_4"}, []string{"phone true", "laptop true"}},
	}
	for _, tt := range tests {
		for _, isDown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, down %t", tt.name, isDown), func(t *testing.T) {
				t.Parallel()

				service, pool, keys := newKeysService(t)
				addUser(t, service, alice)
				addPassword(t, service, alice, "laptop")
				addUser(t, service, bob)

				if isDown {
					keys.set(nil, downForAll)
					if err := tt.change(t.Context(), service); !errors.Is(err, ErrKeyStillWorks) || !errors.Is(err, errDown) {
						t.Errorf("error = %v, want ErrKeyStillWorks", err)
					}
					if len(keys.working()) <= len(tt.working) {
						t.Errorf("keys that work = %v", keys.working())
					}
					keys.set(nil, nil)
					if _, err := service.revokeUnusedKeys(t.Context()); err != nil {
						t.Errorf("revokeUnusedKeys() error = %v", err)
					}
				} else if err := tt.change(t.Context(), service); err != nil {
					t.Errorf("error = %v", err)
				}

				keys.wantWorking(t, "afterwards", tt.working...)
				if n := count(t, pool, "sending_keys"); n != len(tt.working) {
					t.Errorf("%d rows, want %d", n, len(tt.working))
				}
				if tt.devices != nil {
					if got := canSend(t, service); !slices.Equal(got, tt.devices) {
						t.Errorf("devices = %v, want %v", got, tt.devices)
					}
				}
				// Nothing is left to do.
				before := keys.asked
				if revoked, err := service.revokeUnusedKeys(t.Context()); err != nil || revoked != nil || keys.asked != before {
					t.Errorf("revokeUnusedKeys() again = %v, %v, %d calls", revoked, err, keys.asked-before)
				}
			})
		}
	}
}

func TestRenewSendingKey(t *testing.T) {
	t.Parallel()

	service, pool, keys := newKeysService(t)
	password := addUser(t, service, alice)
	for _, tt := range []struct {
		address, device string
		want            error
	}{{alice, "laptop", ErrNoAppPassword}, {bob, "phone", ErrNoUser}, {"bob", "phone", ErrBadAddress}, {alice, "", ErrBadName}} {
		if key, err := service.RenewSendingKey(t.Context(), tt.address, tt.device); !errors.Is(err, tt.want) || key != "" {
			t.Errorf("RenewSendingKey(%q, %q) error = %v, want %v", tt.address, tt.device, err, tt.want)
		}
	}
	keys.set(down, nil)
	if key, err := service.RenewSendingKey(t.Context(), alice, "phone"); !errors.Is(err, errDown) || errors.Is(err, ErrKeyStillWorks) || key != "" {
		t.Errorf("RenewSendingKey() while BunMail is down error = %v", err)
	}
	keys.wantWorking(t, "BunMail is down", "key_1")
	keys.set(nil, nil)

	if err := service.Disable(t.Context(), alice); err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	if _, err := service.RenewSendingKey(t.Context(), alice, "phone"); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("RenewSendingKey() of a disabled user error = %v", err)
	}
	keys.wantWorking(t, "disabled")
	if err := service.Enable(t.Context(), alice); err != nil {
		t.Fatalf("Enable() error = %v", err)
	}
	if got := canSend(t, service); !slices.Equal(got, []string{"phone false"}) {
		t.Errorf("devices after Enable() = %v", got)
	}
	if _, err := service.RenewSendingKey(t.Context(), "Alice@Example.com", " phone "); err != nil {
		t.Errorf("RenewSendingKey() error = %v", err)
	}
	keys.wantWorking(t, "renewed", "key_2")
	if name := keys.names["key_2"]; name != "Mailbox: phone "+alice {
		t.Errorf("new key = %q", name)
	}
	if _, err := service.Authenticate(t.Context(), office, alice, password); err != nil {
		t.Errorf("login with the same app password error = %v", err)
	}

	// Several at once leave one key, whoever wins.
	var renewals sync.WaitGroup
	for range 8 {
		renewals.Go(func() { _, _ = service.RenewSendingKey(t.Context(), alice, "phone") })
	}
	renewals.Wait()
	if _, err := service.revokeUnusedKeys(t.Context()); err != nil {
		t.Errorf("revokeUnusedKeys() error = %v", err)
	}
	if n := count(t, pool, "sending_keys"); n != 1 || len(keys.working()) != 1 {
		t.Errorf("%d rows and the keys %v, want one", n, keys.working())
	}
}

func TestRevokeUnusedKeysAfterAFailure(t *testing.T) {
	t.Parallel()

	status := func(code int) error { return fmt.Errorf("revoke: %w", &bunmail.StatusError{StatusCode: code}) }
	tests := []struct {
		name string
		// answer is what BunMail says to key_1, the first of three.
		answer        error
		asked         int
		working, rows []string
		fails         bool
	}{
		{"BunMail does not have it", status(404), 3, []string{"key_1"}, nil, false},
		{"BunMail fails on this one", status(500), 3, []string{"key_1"}, []string{"key_1"}, true},
		{"too many requests", status(429), 1, []string{"key_1", "key_2", "key_3"}, []string{"key_1", "key_2", "key_3"}, true},
		{"admin key refused", status(401), 1, []string{"key_1", "key_2", "key_3"}, []string{"key_1", "key_2", "key_3"}, true},
		{"not reachable", errDown, 1, []string{"key_1", "key_2", "key_3"}, []string{"key_1", "key_2", "key_3"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			service, pool, keys := newKeysService(t)
			addUser(t, service, alice)
			addPassword(t, service, alice, "laptop")
			addPassword(t, service, alice, "tablet")
			if _, err := pool.Exec(t.Context(), "UPDATE users SET status = 'disabled'"); err != nil {
				t.Fatalf("disable: %v", err)
			}
			keys.set(nil, func(keyID string) error {
				if keyID == "key_1" {
					return tt.answer
				}
				return nil
			})
			_, err := service.revokeUnusedKeys(t.Context())
			if (err != nil) != tt.fails || (tt.fails && (!errors.Is(err, tt.answer) || !strings.Contains(err.Error(), "key_1"))) {
				t.Errorf("revokeUnusedKeys() error = %v", err)
			}
			if keys.asked != tt.asked {
				t.Errorf("%d calls, want %d", keys.asked, tt.asked)
			}
			keys.wantWorking(t, "afterwards", tt.working...)
			rows, err := service.store.unusedSendingKeys(t.Context())
			if err != nil || !slices.Equal(rows, tt.rows) {
				t.Errorf("still to do = %v, %v, want %v", rows, err, tt.rows)
			}
		})
	}
}

func TestRevokeUnusedKeysKeepsTrying(t *testing.T) {
	t.Parallel()

	service, pool, keys := newKeysService(t)
	addUser(t, service, alice)
	keys.set(nil, downForAll)
	if err := service.Disable(t.Context(), alice); !errors.Is(err, ErrKeyStillWorks) {
		t.Fatalf("Disable() error = %v", err)
	}
	if _, err := service.Authenticate(t.Context(), office, alice, "x"); !errors.Is(err, ErrBadLogin) {
		t.Errorf("login error = %v", err)
	}

	var attempts int
	keys.set(nil, func(string) error {
		if attempts++; attempts < 3 {
			return errDown
		}
		return nil
	})
	var log bytes.Buffer
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	stopped := make(chan struct{})
	go func() {
		service.RevokeUnusedKeys(ctx, 5*time.Millisecond, slog.New(slog.NewJSONHandler(&log, nil)))
		close(stopped)
	}()
	for deadline := time.Now().Add(10 * time.Second); count(t, pool, "sending_keys") != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the key was never revoked")
		}
	}
	// A few more rounds with nothing to do, which say nothing.
	time.Sleep(50 * time.Millisecond)
	stop()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("RevokeUnusedKeys() did not stop")
	}
	keys.wantWorking(t, "afterwards")
	text := log.String()
	if strings.Count(text, "\n") != 3 || strings.Count(text, "trying again") != 2 || !strings.Contains(text, `"bunmail_key_ids":["key_1"]`) {
		t.Errorf("log = %s", text)
	}
	if strings.Contains(text, "private") || strings.Contains(text, "alice") {
		t.Error("the log names a secret or an address")
	}
}

func TestRevokeUnusedKeysWithoutADatabase(t *testing.T) {
	t.Parallel()

	service, pool, keys := newKeysService(t)
	addUser(t, service, alice)
	pool.Close()
	if _, err := service.revokeUnusedKeys(t.Context()); err == nil {
		t.Error("revokeUnusedKeys() error = nil")
	}
	keys.wantWorking(t, "afterwards", "key_1")
}
