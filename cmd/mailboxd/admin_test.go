package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// The commands in the order an operator runs them, each through run and with
// nothing but the database set.
func TestAdminCommands(t *testing.T) {
	t.Parallel()

	databaseURL := dbtest.NewDatabase(t)
	lookup := lookupIn(map[string]string{"DATABASE_URL": databaseURL})
	command := func(line string) (code int, stdout, stderr string) {
		var out, errs bytes.Buffer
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
		{"app-password add alice@example.com phone", 0, `^([0-9a-z]{4}-){4}[0-9a-z]{4}\nThis is the only time`, `^$`},
		{"app-password add alice@example.com phone", failureExit, `^$`, `already exists`},
		{"app-password add carol@example.com phone", failureExit, `^$`, `no such user`},
		{"app-password list alice@example.com", 0, `^DEVICE +STARTS WITH +CREATED \(UTC\) +LAST USED +REVOKED\nphone +[0-9a-z]{4} +` + minute + ` +- +-\n$`, `^$`},
		{"app-password revoke alice@example.com laptop", failureExit, `^$`, `no such app password`},
		{"app-password revoke alice@example.com phone", 0, `^Revoked the app password "phone" of alice@example\.com\.\n$`, `^$`},
		{"app-password list alice@example.com", 0, `\nphone +[0-9a-z]{4} +` + minute + ` +- +` + minute + `\n$`, `^$`},
		{"user disable alice@example.com", 0, `^Disabled alice`, `^$`},
		{"user list", 0, `^ADDRESS +STATUS +CREATED \(UTC\)\nalice@example\.com +disabled +` + minute + `\nbob@example\.com +active +` + minute + `\n$`, `^$`},
		{"user enable alice@example.com", 0, `^Enabled alice`, `^$`},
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
	password, _, _ := strings.Cut(stdout, "\n")
	service := users.NewService(users.NewStore(pool), mailboxes.NewService(mailboxes.NewStore(pool)))
	if _, err := service.Authenticate(t.Context(), netip.Prefix{}, "bob@example.com", password); err != nil {
		t.Errorf("login with the printed password error = %v", err)
	}

	// A new password that cannot be shown is a failure, never a silent success.
	var stderr bytes.Buffer
	for _, args := range [][]string{{"app-password", "add", "bob@example.com", "laptop"}, {"user", "list"}} {
		stderr.Reset()
		if code := run(t.Context(), args, lookup, brokenWriter{}, &stderr); code != failureExit || !strings.Contains(stderr.String(), "could not be printed") {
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
