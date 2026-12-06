// Command mailboxd serves personal IMAP mailboxes on top of BunMail.
//
// For now it only loads and validates the configuration, logs a startup line
// and exits; the IMAP server and the ingest webhook are wired in later
// milestones (see docs/plan.md).
package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/mohamedboukari/bunmail-mailbox/internal/config"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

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

	logger.Info("mailboxd starting",
		"version", version,
		"imap_listen_addr", cfg.IMAP.ListenAddr,
	)
	return 0
}
