// Command mailboxd serves personal IMAP mailboxes on top of BunMail.
//
// For now it loads and validates the configuration, connects to PostgreSQL,
// applies the pending migrations, logs a startup line and exits; the IMAP
// server and the ingest webhook are wired in later milestones (see
// docs/plan.md).
package main

import (
	"context"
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
	os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr))
}

// run holds the program so main stays a one-line exit and the logic can be
// driven with fake arguments and environment. It returns the process exit
// code.
func run(args []string, lookup config.LookupFunc, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("mailboxd", flag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	if *showVersion {
		// Plain CLI output, not a log line.
		if _, err := fmt.Fprintln(stdout, version); err != nil {
			return 1
		}
		return 0
	}

	logger := slog.New(slog.NewJSONHandler(stdout, nil))

	cfg, err := config.Load(lookup)
	if err != nil {
		// Config errors name the variable and the reason, never its value.
		logger.Error("invalid configuration", "error", err)
		return 1
	}

	// SIGINT and SIGTERM cancel the context, which also aborts a migration
	// that is waiting for the lock or still running.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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

	logger.InfoContext(ctx, "mailboxd starting",
		"version", version,
		"imap_listen_addr", cfg.IMAP.ListenAddr,
	)
	return 0
}
