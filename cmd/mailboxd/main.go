// Command mailboxd serves personal IMAP mailboxes on top of BunMail.
//
// Without a command it runs the service. For now that takes in mail: it
// receives BunMail's webhook and stores each message for its recipients. The IMAP server that lets people read it is
// wired in the next milestone (see docs/plan.md).
//
// The commands "user", "app-password" and "sending-key" manage the accounts.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/config"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// dbConnectTimeout bounds the first connection and ping, so a wrong host
// fails the boot instead of hanging it. Migrations are not bounded by it:
// they may wait for another instance that holds the migration lock.
const dbConnectTimeout = 30 * time.Second

func main() {
	// SIGINT and SIGTERM cancel the context. That stops the service cleanly,
	// and also aborts a migration that waits for the lock or still runs.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run holds the program so main stays a one-line exit and the logic can be
// driven with fake arguments and environment. It returns the process exit code:
// at once for a command, and otherwise after serving until ctx is cancelled.
func run(ctx context.Context, args []string, lookup config.LookupFunc, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("mailboxd", flag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.Usage = func() { usage(stderr) }
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return usageExit
	}

	if *showVersion {
		// Plain CLI output, not a log line.
		if _, err := fmt.Fprintln(stdout, version); err != nil {
			return 1
		}
		return 0
	}

	if flags.NArg() > 0 {
		return admin(ctx, flags.Args(), lookup, stdout, stderr)
	}

	logger := slog.New(slog.NewJSONHandler(stdout, nil))

	cfg, err := config.Load(lookup)
	if err != nil {
		// Config errors name the variable and the reason, never its value.
		logger.Error("invalid configuration", "error", err)
		return 1
	}

	connectCtx, cancel := context.WithTimeout(ctx, dbConnectTimeout)
	pool, err := db.Open(connectCtx, cfg.Database.URL)
	cancel()
	if err != nil {
		logger.ErrorContext(ctx, "database unavailable", "error", err)
		return 1
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool, migrations.Files, logger); err != nil {
		logger.ErrorContext(ctx, "migrations failed", "error", err)
		return 1
	}

	if err := serve(ctx, &cfg, pool, logger); err != nil {
		logger.ErrorContext(ctx, "mailboxd failed", "error", err)
		return 1
	}
	logger.InfoContext(ctx, "mailboxd stopped")
	return 0
}
