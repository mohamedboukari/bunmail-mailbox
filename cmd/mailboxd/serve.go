package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/config"
	"github.com/mohamedboukari/bunmail-mailbox/internal/imapserver"
	"github.com/mohamedboukari/bunmail-mailbox/internal/ingest"
	"github.com/mohamedboukari/bunmail-mailbox/internal/mailboxes"
	"github.com/mohamedboukari/bunmail-mailbox/internal/management"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
	"github.com/mohamedboukari/bunmail-mailbox/internal/spam"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

// webhookPath is where BunMail posts its events.
const webhookPath = "/webhooks/bunmail"

// ingestQueueSize is how many events may wait. One is only an id, so the
// memory is negligible; when it is full BunMail retries later.
const ingestQueueSize = 1000

// ingestRetryWaits are the pauses between the attempts at one message. They
// ride out a restart of BunMail or PostgreSQL without holding up the queue for
// long.
var ingestRetryWaits = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}

// spamRetryWait is the pause before a failed spam check is tried once more.
// rspamd needs a few seconds to start.
const spamRetryWait = 10 * time.Second

// revokeKeysInterval is how long a sending key may go on working after BunMail
// can be reached again. ErrKeyStillWorks tells it to the operator.
const revokeKeysInterval = time.Minute

// imapKeepAlive finds mail apps that went away without a word, which matters
// when they wait for mail for hours. Go would ask every 15 seconds, and each
// time wake up a phone.
var imapKeepAlive = net.KeepAliveConfig{Enable: true, Idle: 2 * time.Minute, Interval: 30 * time.Second, Count: 4}

// Limits of the webhook listener. BunMail sends a few hundred bytes and gives
// up after 10 seconds, so a slower caller is not BunMail. The management API is
// on the same listener and gives itself more time to answer.
const (
	webhookReadTimeout    = 10 * time.Second
	webhookWriteTimeout   = 10 * time.Second
	webhookIdleTimeout    = time.Minute
	webhookMaxHeaderBytes = 16 << 10
	// shutdownTimeout stays under the 10 seconds Docker waits before it kills
	// a container.
	shutdownTimeout = 5 * time.Second
)

// serve wires the packages, then receives and stores mail and answers mail apps
// until ctx is cancelled. It returns nil on a clean stop.
func serve(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) error {
	blobs, err := messages.NewDiskBlobs(cfg.Storage.BlobDir)
	if err != nil {
		return err
	}
	bunMail, err := bunmail.New(cfg.BunMail.URL, cfg.BunMail.APIKey)
	if err != nil {
		return err
	}
	mailboxService := mailboxes.NewService(mailboxes.NewStore(pool))
	userService := users.NewService(users.NewStore(pool), mailboxService, bunMail)
	messageService := messages.NewService(messages.NewStore(pool), blobs)
	imapServer, err := imapserver.NewServer(imapserver.Options{
		TLSCertFile:         cfg.IMAP.TLSCertFile,
		TLSKeyFile:          cfg.IMAP.TLSKeyFile,
		MaxConnectionsPerIP: cfg.IMAP.MaxConnectionsPerIP,
	}, imapserver.Services{
		Accounts: userService,
		Folders:  mailboxService,
		Messages: messageService,
	}, logger)
	if err != nil {
		return err
	}
	// Stays a nil interface when the check is off.
	var spamFilter ingest.SpamFilter
	if cfg.Spam.RspamdURL != "" {
		if spamFilter, err = spam.NewRspamd(cfg.Spam.RspamdURL); err != nil {
			return err
		}
	}
	ingestService := ingest.NewService(
		bunMail,
		userService,
		messageService,
		ingest.Options{
			QueueSize:     ingestQueueSize,
			CatchAll:      cfg.Ingest.CatchAllAddress,
			RetryWaits:    ingestRetryWaits,
			SpamFilter:    spamFilter,
			SpamRetryWait: spamRetryWait,
		},
		logger,
	)

	catchUp := ingest.NewCatchUp(ingestService, bunMail, ingest.NewStore(pool), cfg.Ingest.CatchUpInterval)

	// Stops the workers when a listener fails, as well as on shutdown.
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()

	verifier := ingest.NewVerifier(cfg.Ingest.WebhookSecret, cfg.Ingest.WebhookTolerance, time.Now)
	mux := http.NewServeMux()
	mux.Handle(webhookPath, ingest.NewHandler(verifier, ingestService, logger))
	// Without a secret its paths do not exist.
	if cfg.Management.Secret != "" {
		mux.Handle(management.PathPrefix, untilStopped(workCtx, management.NewHandler(cfg.Management.Secret, userService, logger)))
	}
	server := &http.Server{
		Handler:        mux,
		ReadTimeout:    webhookReadTimeout,
		WriteTimeout:   webhookWriteTimeout,
		IdleTimeout:    webhookIdleTimeout,
		MaxHeaderBytes: webhookMaxHeaderBytes,
		ErrorLog:       slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	// Listening here, and not in the goroutines below, makes a port that is
	// taken stop the start.
	var listen net.ListenConfig
	listener, err := listen.Listen(ctx, "tcp", cfg.Ingest.WebhookListenAddr)
	if err != nil {
		return fmt.Errorf("listen for webhooks: %w", err)
	}
	listen.KeepAliveConfig = imapKeepAlive
	imapListener, err := listen.Listen(ctx, "tcp", cfg.IMAP.ListenAddr)
	if err != nil {
		_ = listener.Close() // Nothing has connected yet.
		return fmt.Errorf("listen for IMAP: %w", err)
	}

	var work sync.WaitGroup
	work.Go(func() { ingestService.Run(workCtx) })
	work.Go(func() { catchUp.Run(workCtx) })
	work.Go(func() { userService.RevokeUnusedKeys(workCtx, revokeKeysInterval, logger) })
	imapServed := make(chan error, 1)
	work.Go(func() { imapServed <- imapServer.Serve(workCtx, imapListener) })
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()

	logger.InfoContext(ctx, "mailboxd started",
		"version", version,
		"webhook_addr", listener.Addr().String(),
		"webhook_path", webhookPath,
		"imap_addr", imapListener.Addr().String(),
		"catch_all", cfg.Ingest.CatchAllAddress != "",
		"spam_check", cfg.Spam.RspamdURL != "",
		"management_api", cfg.Management.Secret != "",
	)

	var failure error
	select {
	case err := <-served:
		failure = fmt.Errorf("serve webhooks: %w", err)
	case <-workCtx.Done():
		// Only ctx has cancelled it so far.
	case err := <-imapServed:
		// A stop may be seen here first, and is no failure.
		if err != nil {
			failure = fmt.Errorf("serve IMAP: %w", err)
		}
	}
	logger.InfoContext(ctx, "mailboxd stopping")
	stopWork()
	// ctx may be cancelled already, and the requests under way get to finish.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && failure == nil {
		failure = fmt.Errorf("stop the webhook listener: %w", err)
	}
	work.Wait()
	return failure
}

// untilStopped cancels the requests to next when stopped ends. They may wait for
// BunMail for longer than a shutdown lasts.
func untilStopped(stopped context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(stopped, cancel)()
		next.ServeHTTP(w, r.WithContext(ctx)) //nolint:contextcheck // ctx comes from the request, stopped only cancels it
	})
}
