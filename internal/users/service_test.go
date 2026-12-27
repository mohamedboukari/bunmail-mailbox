package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/argon2"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// newTestService returns a Service on a fresh database.
func newTestService(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	pool, err := db.Open(t.Context(), dbtest.NewDatabase(t))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return NewService(NewStore(pool), mailboxes.NewService(mailboxes.NewStore(pool)), &fakeKeys{names: map[string]string{}}), pool
}

const (
	alice = "alice@example.com"
	bob   = "bob@example.com"
)

// addUser creates a user with one app password and returns that password.
func addUser(t *testing.T, service *Service, address string) string {
	t.Helper()
	if _, err := service.Create(t.Context(), address); err != nil {
		t.Fatalf("Create(%s) error = %v", address, err)
	}
	return addPassword(t, service, address, "phone")
}

func addPassword(t *testing.T, service *Service, address, name string) string {
	t.Helper()
	credentials, err := service.AddAppPassword(t.Context(), address, name)
	if err != nil {
		t.Fatalf("AddAppPassword(%s, %s) error = %v", address, name, err)
	}
	return credentials.AppPassword.Reveal()
}

func count(t *testing.T, pool *pgxpool.Pool, table string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestCreate(t *testing.T) {
	t.Parallel()

	service, pool := newTestService(t)
	user, err := service.Create(t.Context(), "Alice@Example.com")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if user.ID == 0 || user.Address != alice || user.Disabled || time.Since(user.CreatedAt) > time.Minute {
		t.Errorf("Create() = %+v", user)
	}

	rows, err := pool.Query(t.Context(), `
		SELECT name || ' ' || coalesce(special_use, '-') FROM mailboxes
		WHERE user_id = $1 AND uid_validity BETWEEN extract(epoch FROM now()) - 60 AND extract(epoch FROM now()) + 1 ORDER BY id`, user.ID)
	if err != nil {
		t.Fatalf("query folders: %v", err)
	}
	folders, err := pgx.CollectRows(rows, pgx.RowTo[string])
	want := []string{"INBOX -", `Sent \Sent`, `Drafts \Drafts`, `Trash \Trash`, `Junk \Junk`, `Archive \Archive`}
	if err != nil || !slices.Equal(folders, want) {
		t.Errorf("folders = %v, %v, want %v", folders, err, want)
	}

	if _, err := service.Create(t.Context(), "ALICE@example.com"); !errors.Is(err, ErrUserExists) {
		t.Errorf("Create() twice error = %v, want ErrUserExists", err)
	}
	for _, address := range []string{
		"", "alice", "@example.com", "alice@", "Alice <a@example.com>", "a@example.com, b@example.com",
		" a@example.com", "a@example.com\n", `"a b"@example.com`,
		"<a@example.com>", "Alice<a@example.com>", "a@example.com(home)", `"a"@example.com`, "élise@example.com", "a\x00@example.com",
		strings.Repeat("a", 243) + "@example.com",
	} {
		if _, err := service.Create(t.Context(), address); !errors.Is(err, ErrBadAddress) {
			t.Errorf("Create(%q) error = %v, want ErrBadAddress", address, err)
		}
	}
	if n := count(t, pool, "users"); n != 1 {
		t.Errorf("users = %d, want 1", n)
	}
}

// brokenFolders fails after the user row is written.
type brokenFolders struct{}

func (brokenFolders) CreateStandard(context.Context, pgx.Tx, int64) error {
	return errors.New("disk full")
}

func TestCreateLeavesNoUserWithoutFolders(t *testing.T) {
	t.Parallel()

	service, pool := newTestService(t)
	service.folders = brokenFolders{}
	if _, err := service.Create(t.Context(), alice); err == nil {
		t.Error("Create() error = nil, want the one of the folders")
	}
	if n := count(t, pool, "users"); n != 0 {
		t.Errorf("users = %d, want none", n)
	}
}

func TestListDisableEnableDelete(t *testing.T) {
	t.Parallel()

	service, pool := newTestService(t)
	bobsPassword := addUser(t, service, bob)
	addUser(t, service, alice)

	states := func() (list []string) {
		users, err := service.List(t.Context())
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		for _, u := range users {
			list = append(list, fmt.Sprintf("%s %t", u.Address, u.Disabled))
		}
		return list
	}
	step := func(what string, err error, want ...string) {
		t.Helper()
		if got := states(); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v, users = %v, want %v", what, err, got, want)
		}
	}
	step("disable", service.Disable(t.Context(), "Alice@Example.com"), alice+" true", bob+" false")
	step("disable twice", service.Disable(t.Context(), alice), alice+" true", bob+" false")
	step("enable", service.Enable(t.Context(), "Alice@Example.com"), alice+" false", bob+" false")
	step("delete", service.Delete(t.Context(), "Alice@Example.com"), bob+" false")
	if passwords, folders := count(t, pool, "app_passwords"), count(t, pool, "mailboxes"); passwords != 1 || folders != 6 {
		t.Errorf("%d app passwords and %d folders left, want only bob's", passwords, folders)
	}
	if _, err := service.Authenticate(t.Context(), office, bob, bobsPassword); err != nil {
		t.Errorf("bob's login error = %v", err)
	}

	for name, call := range map[string]func(ctx context.Context, address string) error{
		"Disable": service.Disable, "Enable": service.Enable, "Delete": service.Delete,
		"AddAppPassword": func(ctx context.Context, address string) error {
			_, err := service.AddAppPassword(ctx, address, "phone")
			return err
		},
		"AppPasswords": func(ctx context.Context, address string) error {
			_, err := service.AppPasswords(ctx, address)
			return err
		},
		"RevokeAppPassword": func(ctx context.Context, address string) error {
			return service.RevokeAppPassword(ctx, address, "phone")
		},
	} {
		if err := call(t.Context(), alice); !errors.Is(err, ErrNoUser) {
			t.Errorf("%s() of an unknown user error = %v, want ErrNoUser", name, err)
		}
		if err := call(t.Context(), "alice"); !errors.Is(err, ErrBadAddress) {
			t.Errorf("%s() of a bad address error = %v, want ErrBadAddress", name, err)
		}
	}
}

func TestAppPasswords(t *testing.T) {
	t.Parallel()

	service, pool := newTestService(t)
	first := addUser(t, service, alice)
	second := addPassword(t, service, alice, " Alice's iPad é ")

	if _, err := service.AddAppPassword(t.Context(), alice, "phone"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("AddAppPassword() with a used name error = %v, want ErrNameTaken", err)
	}
	for _, name := range []string{"", "  ", "a\nb", "a\x1b[31m", "\xff", strings.Repeat("a", 65)} {
		if _, err := service.AddAppPassword(t.Context(), alice, name); !errors.Is(err, ErrBadName) {
			t.Errorf("AddAppPassword(%q) error = %v, want ErrBadName", name, err)
		}
	}

	if err := service.RevokeAppPassword(t.Context(), alice, "phone"); err != nil {
		t.Fatalf("RevokeAppPassword() error = %v", err)
	}
	if err := service.RevokeAppPassword(t.Context(), alice, "phone"); !errors.Is(err, ErrNoAppPassword) {
		t.Errorf("RevokeAppPassword() twice error = %v, want ErrNoAppPassword", err)
	}
	if _, err := service.Authenticate(t.Context(), office, alice, first); !errors.Is(err, ErrBadLogin) {
		t.Errorf("login with a revoked password error = %v, want ErrBadLogin", err)
	}
	if _, err := service.Authenticate(t.Context(), office, alice, second); err != nil {
		t.Errorf("login with the other password error = %v", err)
	}
	// The name is free again.
	third := addPassword(t, service, alice, "phone")

	list, err := service.AppPasswords(t.Context(), alice)
	if err != nil || len(list) != 3 {
		t.Fatalf("AppPasswords() = %v, %v, want 3", list, err)
	}
	for i, want := range []struct {
		name, password string
		used, revoked  bool
	}{{"phone", first, false, true}, {"Alice's iPad é", second, true, false}, {"phone", third, false, false}} {
		if got := list[i]; got.Name != want.name || got.Label != want.password[:4] ||
			(got.LastUsedAt != nil) != want.used || (got.RevokedAt != nil) != want.revoked {
			t.Errorf("AppPasswords()[%d] = %+v, want %+v", i, got, want)
		}
	}

	// The secret is nowhere in the database.
	rows, err := pool.Query(t.Context(), "SELECT p::text FROM app_passwords p")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	stored, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	for _, password := range []string{first, second, third} {
		_, secret, _ := parseAppPassword(password)
		if text := strings.Join(stored, "\n"); strings.Contains(text, secret) || strings.Contains(text, password) {
			t.Error("the database holds an app password in plain text")
		}
	}
}

func TestAddAppPasswordPicksAnotherLabel(t *testing.T) {
	t.Parallel()

	service, _ := newTestService(t)
	taken := addUser(t, service, alice)[:labelLength]
	labels := []string{taken, taken, "zzzz"}
	if taken == "zzzz" {
		labels[2] = "yyyy"
	}
	want := labels[2]
	service.generate = func() (label, secret string) {
		label, labels = labels[0], labels[1:]
		return label, strings.Repeat("a", secretLength)
	}
	if got := addPassword(t, service, alice, "laptop"); got != formatAppPassword(want, strings.Repeat("a", secretLength)) {
		t.Errorf("AddAppPassword() = %s, want the label %s", got, want)
	}
}

func TestAuthenticate(t *testing.T) {
	t.Parallel()

	service, _ := newTestService(t)
	password := addUser(t, service, alice)
	bobs := addUser(t, service, bob)
	const carol = "carol@example.com"
	carols := addUser(t, service, carol)
	if err := service.Disable(t.Context(), carol); err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	wrongSecret := password[:5] + strings.Repeat("0", 4) + password[9:]
	wrongLabel := "0000" + password[4:]

	tests := []struct {
		name, address, password string
		want                    bool
	}{
		{"right", alice, password, true},
		{"address in capitals", "ALICE@Example.com", password, true},
		{"typed without dashes, in capitals", alice, strings.ToUpper(strings.ReplaceAll(password, "-", " ")), true},
		{"unknown address", "nobody@example.com", password, false},
		{"password of another user", alice, bobs, false},
		{"wrong secret", alice, wrongSecret, false},
		{"wrong label", alice, wrongLabel, false},
		{"only the label", alice, password[:4], false},
		{"empty password", alice, "", false},
		{"huge password", alice, strings.Repeat(password, 10000), false},
		{"disabled user", carol, carols, false},
		{"no address", "", password, false},
		{"address that breaks the query", "a\x00' OR 1=1 --", password, false},
		{"password that is not text", alice, "\xff\x00", false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}), 32)
			// Every login does the same work, or its time tells what was wrong.
			var hashes int
			counting := *service
			counting.hasher = newHasher(func(password, salt []byte, passes, memoryKiB uint32, threads uint8, length uint32) []byte {
				hashes++
				if (hashParams{memoryKiB, passes, threads}) != currentParams || len(salt) != saltLength {
					t.Errorf("hash with %d KiB, %d passes, %d threads", memoryKiB, passes, threads)
				}
				return argon2.IDKey(password, salt, passes, memoryKiB, threads, length)
			})
			login, err := counting.Authenticate(t.Context(), client, tt.address, tt.password)
			if hashes != 1 {
				t.Errorf("%d hashes, want 1", hashes)
			}
			if tt.want {
				if err != nil || login.UserID == 0 || login.AppPasswordID == 0 {
					t.Errorf("Authenticate() = %+v, %v, want a login", login, err)
				}
			} else if err != ErrBadLogin || login != (Login{}) { //nolint:errorlint // nothing may be added to it
				t.Errorf("Authenticate() = %+v, %v, want exactly ErrBadLogin", login, err)
			}
		})
	}

	// The same password works again once the user is enabled.
	if err := service.Enable(t.Context(), carol); err != nil {
		t.Fatalf("Enable() error = %v", err)
	}
	if _, err := service.Authenticate(t.Context(), office, carol, carols); err != nil {
		t.Errorf("login after Enable() error = %v", err)
	}
}

func TestAuthenticateLocksAClient(t *testing.T) {
	t.Parallel()

	service, _ := newTestService(t)
	password := addUser(t, service, alice)
	var hashes atomic.Int32
	derive := service.hasher.derive
	service.hasher = newHasher(func(password, salt []byte, passes, memoryKiB uint32, threads uint8, length uint32) []byte {
		hashes.Add(1)
		return derive(password, salt, passes, memoryKiB, threads, length)
	})

	// The same wrong login needs one hash, however often it comes.
	for i := range 20 {
		if _, err := service.Authenticate(t.Context(), office, alice, "revoked"); !errors.Is(err, ErrBadLogin) || errors.Is(err, ErrRepeatedLogin) != (i > 0) {
			t.Fatalf("login %d error = %v", i+1, err)
		}
	}
	if got := hashes.Load(); got != 1 {
		t.Errorf("%d hashes for the same login, want 1", got)
	}

	// Many at the same moment, for different users, lock the client once.
	var guesses sync.WaitGroup
	var wrong, started atomic.Int32
	for i := range 40 {
		guesses.Go(func() {
			_, err := service.Authenticate(t.Context(), office, fmt.Sprintf("user%d@example.com", i), password)
			if locked, ok := errors.AsType[*LockedError](err); ok {
				if locked.Started {
					started.Add(1)
				}
			} else if errors.Is(err, ErrBadLogin) {
				wrong.Add(1)
			} else {
				t.Errorf("Authenticate() error = %v", err)
			}
		})
	}
	guesses.Wait()
	if wrong.Load() != maxWrongLogins-2 || started.Load() != 1 {
		t.Errorf("%d wrong logins and %d locks, want %d and 1", wrong.Load(), started.Load(), maxWrongLogins-2)
	}

	before := hashes.Load()
	if login, err := service.Authenticate(t.Context(), office, alice, password); login != (Login{}) {
		t.Errorf("Authenticate() while locked = %+v, %v", login, err)
	} else if _, ok := errors.AsType[*LockedError](err); !ok {
		t.Errorf("Authenticate() while locked error = %v", err)
	}
	if hashes.Load() != before {
		t.Error("a locked client made the service hash")
	}
	// The account is not locked, only the client.
	if _, err := service.Authenticate(t.Context(), hotel, alice, password); err != nil {
		t.Errorf("Authenticate() from another client error = %v", err)
	}
}

// A database that is down is not a wrong password: a mail app that is told so
// asks the user for a new one.
func TestLoginActive(t *testing.T) {
	t.Parallel()

	service, _ := newTestService(t)
	logIn := func(address, password string) Login {
		t.Helper()
		login, err := service.Authenticate(t.Context(), office, address, password)
		if err != nil {
			t.Fatalf("Authenticate(%s) error = %v", address, err)
		}
		return login
	}
	phone := logIn(alice, addUser(t, service, alice))
	laptop := logIn(alice, addPassword(t, service, alice, "laptop"))
	other := logIn(bob, addUser(t, service, bob))
	want := func(step string, want map[Login]bool) {
		t.Helper()
		for login, active := range want {
			if got, err := service.LoginActive(t.Context(), login); err != nil || got != active {
				t.Errorf("%s: LoginActive(%+v) = %v, %v, want %v", step, login, got, err, active)
			}
		}
	}

	want("start", map[Login]bool{
		phone: true, laptop: true, other: true,
		{}: false,
		{UserID: phone.UserID, AppPasswordID: other.AppPasswordID}: false,
	})
	if err := service.RevokeAppPassword(t.Context(), alice, "phone"); err != nil {
		t.Fatalf("RevokeAppPassword() error = %v", err)
	}
	want("revoked", map[Login]bool{phone: false, laptop: true, other: true})
	if err := service.Disable(t.Context(), alice); err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	want("disabled", map[Login]bool{phone: false, laptop: false, other: true})
	if err := service.Enable(t.Context(), alice); err != nil {
		t.Fatalf("Enable() error = %v", err)
	}
	want("enabled", map[Login]bool{phone: false, laptop: true, other: true})
	if err := service.Delete(t.Context(), alice); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	want("deleted", map[Login]bool{phone: false, laptop: false, other: true})
}

func TestAuthenticateWithoutADatabase(t *testing.T) {
	t.Parallel()

	service, pool := newTestService(t)
	password := addUser(t, service, alice)
	pool.Close()
	// It does not count as a wrong login either.
	for range maxWrongLogins + 1 {
		_, err := service.Authenticate(t.Context(), office, alice, password)
		if _, locked := errors.AsType[*LockedError](err); err == nil || locked || errors.Is(err, ErrBadLogin) {
			t.Errorf("Authenticate() error = %v, want that it was not checked", err)
		}
	}
	if len(service.throttle.clients) != 0 {
		t.Error("a login that was not checked was counted")
	}
}

func TestLastUsedIsPreciseToAMinute(t *testing.T) {
	t.Parallel()

	service, pool := newTestService(t)
	password := addUser(t, service, alice)
	for _, tt := range []struct {
		before  string
		changed bool
	}{{"30 seconds", false}, {"2 minutes", true}} {
		if _, err := pool.Exec(t.Context(), "UPDATE app_passwords SET last_used_at = now() - $1::text::interval", tt.before); err != nil {
			t.Fatalf("set last use: %v", err)
		}
		if _, err := service.Authenticate(t.Context(), office, alice, password); err != nil {
			t.Fatalf("Authenticate() error = %v", err)
		}
		list, err := service.AppPasswords(t.Context(), alice)
		if err != nil {
			t.Fatalf("AppPasswords() error = %v", err)
		}
		if changed := time.Since(*list[0].LastUsedAt) < 20*time.Second; changed != tt.changed {
			t.Errorf("last use %s ago: recorded = %t, want %t", tt.before, changed, tt.changed)
		}
	}
}

func TestIDsByAddress(t *testing.T) {
	t.Parallel()

	service, pool := newTestService(t)
	const insert = `INSERT INTO users (id, address, status) OVERRIDING SYSTEM VALUE
		VALUES (1, 'alice@example.com', 'active'), (2, 'bob@example.com', 'disabled')`
	if _, err := pool.Exec(t.Context(), insert); err != nil {
		t.Fatalf("insert users: %v", err)
	}

	tests := []struct {
		name      string
		addresses []string
		want      map[string]int64
	}{
		{"known, disabled and unknown", []string{"alice@example.com", "bob@example.com", "carol@example.com"}, map[string]int64{"alice@example.com": 1, "bob@example.com": 2}},
		{"another case keeps its key", []string{"Alice@Example.COM"}, map[string]int64{"Alice@Example.COM": 1}},
		{"no pattern matching", []string{"%", "alice%", "", "alice@example.com "}, map[string]int64{}},
		{"none", nil, map[string]int64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := service.IDsByAddress(t.Context(), tt.addresses)
			if err != nil {
				t.Fatalf("IDsByAddress() error = %v", err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("IDsByAddress() = %v, want %v", got, tt.want)
			}
		})
	}
}
