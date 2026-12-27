package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// keysAPI is the part of BunMail that makes and revokes keys.
type keysAPI struct {
	mutex sync.Mutex
	// working holds the name and sender of each key that works, by its secret.
	working map[string]string
	count   int
	down    bool
}

func (k *keysAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mutex.Lock()
	defer k.mutex.Unlock()
	if k.down {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodPost:
		var body struct {
			Name           string   `json:"name"`
			AllowedSenders []string `json:"allowedSenders"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.AllowedSenders) != 1 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		k.count++
		k.working[fmt.Sprintf("bm_live_%d", k.count)] = body.Name + " " + body.AllowedSenders[0]
		fmt.Fprintf(w, `{"success":true,"data":{"id":"key_%d","isActive":true,"allowedSenders":[%q],"key":"bm_live_%d"}}`, k.count, body.AllowedSenders[0], k.count)
	case http.MethodDelete:
		delete(k.working, "bm_live_"+strings.TrimPrefix(r.URL.Path, "/api/v1/api-keys/key_"))
		io.WriteString(w, `{"success":true,"data":{"id":"key"}}`)
	}
}

func (k *keysAPI) setDown(down bool) {
	k.mutex.Lock()
	defer k.mutex.Unlock()
	k.down = down
}

// keys returns the secrets of the keys that work.
func (k *keysAPI) keys() []string {
	k.mutex.Lock()
	defer k.mutex.Unlock()
	return slices.Sorted(maps.Keys(k.working))
}

// startKeysAPI returns a BunMail and the settings to reach it.
func startKeysAPI(t *testing.T) (api *keysAPI, env map[string]string) {
	t.Helper()
	api = &keysAPI{working: map[string]string{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	return api, map[string]string{"BUNMAIL_URL": server.URL, "BUNMAIL_API_KEY": "test-bunmail-key-not-a-real-one-0000000"}
}

// The commands in the order an operator runs them, each through run.
func TestAdminCommands(t *testing.T) {
	t.Parallel()

	databaseURL := dbtest.NewDatabase(t)
	api, withBunMail := startKeysAPI(t)
	withBunMail["DATABASE_URL"] = databaseURL
	databaseOnly := map[string]string{"DATABASE_URL": databaseURL}
	command := func(line string) (code int, stdout, stderr string) {
		var out, errs bytes.Buffer
		// These work without BunMail's settings.
		lookup := lookupIn(withBunMail)
		for _, name := range []string{"user add", "user list", "user enable", "app-password list"} {
			if strings.HasPrefix(line, name) {
				lookup = lookupIn(databaseOnly)
			}
		}
		code = run(t.Context(), strings.Fields(line), lookup, &out, &errs)
		return code, out.String(), errs.String()
	}

	// The service has not been started yet, and a command does not migrate.
	if code, _, stderr := command("user list"); code != failureExit || !strings.Contains(stderr, "start the service") {
		t.Fatalf("on an empty database: exit %d, stderr %q", code, stderr)
	}
	pool, err := db.Open(t.Context(), databaseURL)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(t.Context(), pool, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}

	const minute = `\d{4}-\d\d-\d\d \d\d:\d\d`
	steps := []struct {
		line       string
		code       int
		wantStdout string
		wantStderr string
	}{
		{"user add Alice@Example.com", 0, `^Created alice@example\.com\.\n.*mailboxd app-password add alice@example\.com <device>\n$`, `^$`},
		{"user add alice@example.com", failureExit, `^$`, `^mailboxd: create user: .*user already exists\n$`},
		{"user add alice", failureExit, `^$`, `not a usable email address`},
		{"user add bob@example.com", 0, `^Created bob`, `^$`},
		{"app-password add alice@example.com phone", 0, `^Receiving \(IMAP, port 993, SSL/TLS\)\n  user name  alice@example\.com\n  password   ([0-9a-z]{4}-){4}[0-9a-z]{4}\nSending \(SMTP, port 465, SSL/TLS\)\n  user name  apikey\n  password   bm_live_1\nThis is the only time`, `^$`},
		{"sending-key renew alice@example.com phone", 0, `^Sending \(SMTP, port 465, SSL/TLS\)\n  user name  apikey\n  password   bm_live_2\nThis is the only time`, `^$`},
		{"sending-key renew alice@example.com laptop", failureExit, `^$`, `no such app password`},
		{"app-password add alice@example.com phone", failureExit, `^$`, `already exists`},
		{"app-password add carol@example.com phone", failureExit, `^$`, `no such user`},
		{"app-password list alice@example.com", 0, `^DEVICE +STARTS WITH +CREATED \(UTC\) +LAST USED +REVOKED +CAN SEND\nphone +[0-9a-z]{4} +` + minute + ` +- +- +yes\n$`, `^$`},
		{"app-password revoke alice@example.com laptop", failureExit, `^$`, `no such app password`},
		{"app-password revoke alice@example.com phone", 0, `^Revoked the app password "phone" of alice@example\.com\.\n$`, `^$`},
		{"app-password list alice@example.com", 0, `\nphone +[0-9a-z]{4} +` + minute + ` +- +` + minute + ` +no\n$`, `^$`},
		{"user disable alice@example.com", 0, `^Disabled alice`, `^$`},
		{"user list", 0, `^ADDRESS +STATUS +CREATED \(UTC\)\nalice@example\.com +disabled +` + minute + `\nbob@example\.com +active +` + minute + `\n$`, `^$`},
		{"user enable alice@example.com", 0, `^Enabled alice.*\n.*mailboxd sending-key renew alice@example\.com <device>\n$`, `^$`},
		{"user disable carol@example.com", failureExit, `^$`, `no such user`},
		{"user enable carol@example.com", failureExit, `^$`, `no such user`},
		{"user delete alice@example.com", usageExit, `^$`, `--confirm <address>`},
		{"user delete alice@example.com --confirm bob@example.com", failureExit, `^$`, `nothing was deleted`},
		{"user delete alice@example.com --force alice@example.com", failureExit, `^$`, `nothing was deleted`},
		{"user list", 0, `alice@example\.com +active`, `^$`},
		{"user delete alice@example.com --confirm Alice@example.com", 0, `^Deleted alice`, `^$`},
		{"user delete alice@example.com --confirm alice@example.com", failureExit, `^$`, `no such user`},
		{"user list", 0, `^ADDRESS.*\nbob@example\.com .*\n$`, `^$`},
	}
	for _, step := range steps {
		code, stdout, stderr := command(step.line)
		if code != step.code || !regexp.MustCompile(step.wantStdout).MatchString(stdout) || !regexp.MustCompile(step.wantStderr).MatchString(stderr) {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q", step.line, code, stdout, stderr)
		}
	}

	// The password it prints is one the login accepts.
	_, stdout, _ := command("app-password add bob@example.com phone")
	password := regexp.MustCompile(`([0-9a-z]{4}-){4}[0-9a-z]{4}`).FindString(stdout)
	service := users.NewService(users.NewStore(pool), mailboxes.NewService(mailboxes.NewStore(pool)), nil)
	if _, err := service.Authenticate(t.Context(), netip.Prefix{}, "bob@example.com", password); err != nil {
		t.Errorf("login with the printed password error = %v", err)
	}

	// With BunMail down a device is not added, and one that ends is not held up:
	// the command says what is left, and is a failure for a script.
	api.setDown(true)
	if code, stdout, stderr := command("app-password add bob@example.com tablet"); code != failureExit || stdout != "" || !strings.Contains(stderr, "bunmail answered 502") {
		t.Errorf("add while BunMail is down: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, stdout, stderr := command("app-password revoke bob@example.com phone"); code != failureExit || !strings.HasPrefix(stdout, "Revoked the app password") || !strings.Contains(stderr, "still works; the running service tries again") {
		t.Errorf("revoke while BunMail is down: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if _, err := service.Authenticate(t.Context(), netip.Prefix{}, "bob@example.com", password); !errors.Is(err, users.ErrBadLogin) {
		t.Errorf("login after the revoke error = %v", err)
	}
	if got := api.keys(); !slices.Equal(got, []string{"bm_live_3"}) {
		t.Errorf("keys that work = %v, want only bob's", got)
	}
	api.setDown(false)
	// The next command takes the rest with it.
	if code, _, stderr := command("user disable bob@example.com"); code != 0 || len(api.keys()) != 0 {
		t.Errorf("disable: exit %d, stderr %q, keys that work = %v", code, stderr, api.keys())
	}
	if code, _, stderr := command("user enable bob@example.com"); code != 0 {
		t.Fatalf("enable: exit %d, stderr %q", code, stderr)
	}

	// Without BunMail's settings such a command changes nothing.
	for _, line := range []string{"user disable bob@example.com", "user delete bob@example.com --confirm bob@example.com", "app-password add bob@example.com pc", "app-password revoke bob@example.com pc", "sending-key renew bob@example.com pc"} {
		var out, errs bytes.Buffer
		if code := run(t.Context(), strings.Fields(line), lookupIn(databaseOnly), &out, &errs); code != failureExit || !strings.Contains(errs.String(), "BUNMAIL_API_KEY: required but not set") || out.Len() != 0 {
			t.Errorf("%s without BunMail's settings: exit %d, stdout %q, stderr %q", line, code, &out, &errs)
		}
	}
	if _, stdout, _ := command("user list"); !strings.Contains(stdout, "active") {
		t.Errorf("users = %s", stdout)
	}

	// A new password that cannot be shown is a failure, never a silent success.
	var stderr bytes.Buffer
	for _, args := range [][]string{{"app-password", "add", "bob@example.com", "laptop"}, {"user", "list"}} {
		stderr.Reset()
		if code := run(t.Context(), args, lookupIn(withBunMail), brokenWriter{}, &stderr); code != failureExit || !strings.Contains(stderr.String(), "could not be printed") {
			t.Errorf("%v with a broken stdout: exit %d, stderr %q", args, code, &stderr)
		}
	}
}

// brokenWriter is an output that was closed.
type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAdminMistakes(t *testing.T) {
	t.Parallel()

	const secretURL = "postgres://mailbox:private-pw@127.0.0.1:1/mailbox?sslmode=disable"
	tests := []struct {
		name, line, databaseURL string
		code                    int
		wantStderr              string
	}{
		{"unknown command", "user rename a b", secretURL, usageExit, `unknown command "user rename"`},
		{"one word", "user", secretURL, usageExit, `unknown command "user"`},
		{"a typo never starts the service", "sevre", secretURL, usageExit, `mailboxd user add <address>`},
		{"argument missing", "user add", secretURL, usageExit, `usage: mailboxd user add <address>`},
		{"argument too many", "app-password add alice@example.com my phone", secretURL, usageExit, `usage: mailboxd app-password add <address> <device>`},
		{"sending-key, argument missing", "sending-key renew alice@example.com", secretURL, usageExit, `usage: mailboxd sending-key renew <address> <device>`},
		{"help", "-h", "", 0, `mailboxd app-password revoke <address> <device>`},
		{"no database set", "user list", "", failureExit, `DATABASE_URL: required but not set`},
		{"database down", "user list", secretURL, failureExit, `ping database`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), strings.Fields(tt.line), lookupIn(map[string]string{"DATABASE_URL": tt.databaseURL}), &stdout, &stderr)
			if code != tt.code || !strings.Contains(stderr.String(), tt.wantStderr) || stdout.Len() != 0 {
				t.Errorf("exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
			}
			if strings.Contains(stderr.String(), "private-pw") {
				t.Error("stderr holds the database password")
			}
		})
	}
}
