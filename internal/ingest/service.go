package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/logx"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// BunMail is what ingest needs from the BunMail client.
type BunMail interface {
	Message(ctx context.Context, messageID string) (bunmail.Message, error)
	RawMessage(ctx context.Context, messageID string) ([]byte, error)
}

// Users is what ingest needs from the users service.
type Users interface {
	IDsByAddress(ctx context.Context, addresses []string) (map[string]int64, error)
}

// Messages is what ingest needs from the messages service.
type Messages interface {
	NotIngested(ctx context.Context, inboundID string, userIDs []int64) ([]int64, error)
	Receive(ctx context.Context, inboundID string, receivedAt time.Time, raw []byte, userIDs []int64) (int, error)
}

// maxRetryWait caps the wait before another attempt, whatever BunMail asks
// for. Its rate limit window is 60 seconds.
const maxRetryWait = time.Minute

// Options are the settings of a Service.
type Options struct {
	// QueueSize is how many verified events may wait for the worker.
	QueueSize int
	// CatchAll is the address of the user who gets mail for addresses without
	// a mailbox. Empty means such mail is ignored.
	CatchAll string
	// RetryWaits are the pauses between the attempts at one message, so there
	// is one attempt more than there are waits.
	RetryWaits []time.Duration
}

// Service stores each message BunMail received in the INBOX of its envelope
// recipients. The webhook handler queues inbound email ids with Enqueue, and
// Run works them off one at a time: the handler must answer BunMail within
// its 10 second limit, so it never waits for the work.
//
// The queue lives in memory. An event that is still queued when the process
// stops, or whose attempts all failed, is not lost for good: BunMail keeps the
// message, and CatchUp finds it.
type Service struct {
	bunMail  BunMail
	users    Users
	messages Messages
	logger   *slog.Logger
	options  Options
	queue    chan string
}

// NewService returns a Service. Nothing is stored until Run is called.
func NewService(bunMail BunMail, users Users, store Messages, options Options, logger *slog.Logger) *Service {
	return &Service{
		bunMail:  bunMail,
		users:    users,
		messages: store,
		logger:   logger,
		options:  options,
		queue:    make(chan string, options.QueueSize),
	}
}

// Enqueue hands one inbound email id to the worker. It never blocks: when the
// queue is full it returns ErrQueueFull, the handler answers 503 and BunMail
// retries later.
func (s *Service) Enqueue(ctx context.Context, inboundEmailID string) error {
	select {
	case s.queue <- inboundEmailID:
		return nil
	default:
		s.logger.WarnContext(ctx, "ingest queue full", "inbound_email_id", inboundEmailID, "queue_size", cap(s.queue))
		return ErrQueueFull
	}
}

// Run stores the queued messages, one at a time and in order, until ctx is
// cancelled. Stopping in the middle of a message is safe: it is stored for a
// user completely or not at all.
func (s *Service) Run(ctx context.Context) {
	// Checked on its own as well: with both ready, select may pick the queue.
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case id := <-s.queue:
			s.ingestWithRetries(ctx, id)
		}
	}
	if waiting := len(s.queue); waiting > 0 {
		s.logger.WarnContext(ctx, "ingest stopped with messages waiting", "waiting", waiting)
	}
}

// ingestWithRetries tries one message until it is stored, the failure is
// final or the attempts are used up. Every way out logs once.
func (s *Service) ingestWithRetries(ctx context.Context, id string) {
	attempts, err := s.withRetries(ctx, s.logger.With("inbound_email_id", id), func() error {
		return s.Ingest(ctx, id)
	})
	if err != nil {
		s.logFailure(ctx, id, attempts, err)
	}
}

// withRetries calls work until it succeeds, its failure is final or the
// attempts are used up. It returns the last error and how many attempts there
// were. Only the failures it tries again are logged here.
func (s *Service) withRetries(ctx context.Context, logger *slog.Logger, work func() error) (attempts int, err error) {
	for attempts = 1; ; attempts++ {
		err = work()
		if err == nil || ctx.Err() != nil || isFinal(err) || attempts > len(s.options.RetryWaits) {
			return attempts, err
		}

		wait := retryWait(err, s.options.RetryWaits[attempts-1])
		logger.WarnContext(ctx, "ingest failed, will retry",
			"attempt", attempts, "retry_in_ms", wait.Milliseconds(), "error", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// logFailure says why a message was not stored.
func (s *Service) logFailure(ctx context.Context, id string, attempts int, err error) {
	switch {
	case ctx.Err() != nil:
		s.logger.WarnContext(ctx, "ingest interrupted by shutdown", "inbound_email_id", id)
	case errors.Is(err, bunmail.ErrNotFound):
		// Trashed or deleted in BunMail since it was announced or listed.
		s.logger.WarnContext(ctx, "message is no longer in bunmail", "inbound_email_id", id)
	default:
		s.logger.ErrorContext(ctx, "message not ingested",
			"inbound_email_id", id, "attempts", attempts, "error", err)
	}
}

// isFinal reports an error that another attempt cannot fix. An error for
// several users is final only when each of them is: one user without an INBOX
// must not cost the others their next attempt.
func isFinal(err error) bool {
	if joined, ok := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); ok {
		return !slices.ContainsFunc(joined.Unwrap(), func(err error) bool { return !isFinal(err) })
	}
	for _, final := range []error{
		bunmail.ErrNotFound, bunmail.ErrTooLarge, bunmail.ErrInvalidID, bunmail.ErrRefused, messages.ErrNoInbox,
	} {
		if errors.Is(err, final) {
			return true
		}
	}
	return false
}

// retryWait is the planned wait, or longer when BunMail asks for it.
func retryWait(err error, planned time.Duration) time.Duration {
	if status, ok := errors.AsType[*bunmail.StatusError](err); ok {
		return max(planned, min(status.RetryAfter, maxRetryWait))
	}
	return planned
}

// Ingest stores one message for every envelope recipient that has a mailbox,
// and logs the outcome. It is safe to call again for the same message, at any
// time and at the same moment: a user never gets it twice, and one who deleted
// it does not get it back.
func (s *Service) Ingest(ctx context.Context, id string) error {
	started := time.Now()

	message, err := s.bunMail.Message(ctx, id)
	if err != nil {
		return err
	}
	result, err := s.deliver(ctx, &message)
	if err != nil {
		return err
	}
	s.logDelivery(ctx, id, &result, started)
	return nil
}

// delivery is what became of one message.
type delivery struct {
	// stored is how many users got a new copy.
	stored int
	// alreadyStored is how many users had received it before.
	alreadyStored int
	// ignored holds the redacted recipients without a mailbox.
	ignored []string
	// size is the size of the message, or 0 when it was not downloaded.
	size int
}

// deliver stores a message for the recipients who never received it.
func (s *Service) deliver(ctx context.Context, message *bunmail.Message) (delivery, error) {
	userIDs, ignored, err := s.route(ctx, message.EnvelopeRecipients)
	if err != nil {
		return delivery{}, err
	}
	missing, err := s.messages.NotIngested(ctx, message.ID, userIDs)
	if err != nil {
		return delivery{}, err
	}

	// The message itself is only fetched when someone still needs it.
	result := delivery{ignored: ignored}
	if len(missing) > 0 {
		raw, err := s.bunMail.RawMessage(ctx, message.ID)
		if err != nil {
			return delivery{}, err
		}
		result.size = len(raw)
		if result.stored, err = s.messages.Receive(ctx, message.ID, message.ReceivedAt, raw, missing); err != nil {
			return delivery{}, fmt.Errorf("stored for %d of %d users: %w", result.stored, len(missing), err)
		}
	}
	result.alreadyStored = len(userIDs) - result.stored
	return result, nil
}

// logDelivery logs the outcome of a message that needs no other attempt.
func (s *Service) logDelivery(ctx context.Context, id string, result *delivery, started time.Time) {
	s.logger.InfoContext(ctx, "message ingested",
		"inbound_email_id", id,
		"stored", result.stored,
		"already_stored", result.alreadyStored,
		"without_mailbox", result.ignored,
		"size", result.size,
		"duration_ms", time.Since(started).Milliseconds(),
	)
}

// route turns the envelope recipients into the users who get the message, each
// of them once. The To and Cc headers are never looked at: the sender writes
// them. ignored holds the redacted addresses without a mailbox; BunMail has
// already accepted the mail, so it is too late to refuse it.
func (s *Service) route(ctx context.Context, recipients []string) (userIDs []int64, ignored []string, err error) {
	addresses := slices.Clone(recipients)
	if s.options.CatchAll != "" {
		addresses = append(addresses, s.options.CatchAll)
	}
	known, err := s.users.IDsByAddress(ctx, addresses)
	if err != nil {
		return nil, nil, fmt.Errorf("find recipients: %w", err)
	}

	for _, recipient := range recipients {
		if id, ok := known[recipient]; ok {
			userIDs = append(userIDs, id)
		} else {
			ignored = append(ignored, logx.RedactEmail(recipient))
		}
	}
	// Also when BunMail names no recipient at all, for mail it received before
	// it kept them.
	if s.options.CatchAll != "" && (len(ignored) > 0 || len(recipients) == 0) {
		if id, ok := known[s.options.CatchAll]; ok {
			userIDs = append(userIDs, id)
		} else {
			s.logger.WarnContext(ctx, "the catch-all address has no mailbox", "catch_all", logx.RedactEmail(s.options.CatchAll))
		}
	}
	slices.Sort(userIDs)
	return slices.Compact(userIDs), ignored, nil
}
