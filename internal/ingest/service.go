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
// message, and the catch-up poll (#24) finds it.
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
	for attempt := 1; ; attempt++ {
		err := s.Ingest(ctx, id)
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			s.logger.WarnContext(ctx, "ingest interrupted by shutdown", "inbound_email_id", id)
			return
		}
		if errors.Is(err, bunmail.ErrNotFound) {
			// Trashed or deleted in BunMail since the event.
			s.logger.WarnContext(ctx, "message is no longer in bunmail", "inbound_email_id", id)
			return
		}
		if isFinal(err) || attempt > len(s.options.RetryWaits) {
			s.logger.ErrorContext(ctx, "message not ingested",
				"inbound_email_id", id, "attempts", attempt, "error", err)
			return
		}

		wait := retryWait(err, s.options.RetryWaits[attempt-1])
		s.logger.WarnContext(ctx, "ingest failed, will retry",
			"inbound_email_id", id, "attempt", attempt, "retry_in_ms", wait.Milliseconds(), "error", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// isFinal reports an error that another attempt cannot fix.
func isFinal(err error) bool {
	for _, final := range []error{bunmail.ErrTooLarge, bunmail.ErrInvalidID, bunmail.ErrRefused, messages.ErrNoInbox} {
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
	userIDs, ignored, err := s.route(ctx, message.EnvelopeRecipients)
	if err != nil {
		return err
	}
	missing, err := s.messages.NotIngested(ctx, id, userIDs)
	if err != nil {
		return err
	}

	// The message itself is only fetched when someone still needs it.
	var stored, size int
	if len(missing) > 0 {
		raw, err := s.bunMail.RawMessage(ctx, id)
		if err != nil {
			return err
		}
		size = len(raw)
		if stored, err = s.messages.Receive(ctx, id, message.ReceivedAt, raw, missing); err != nil {
			return fmt.Errorf("stored for %d of %d users: %w", stored, len(missing), err)
		}
	}

	s.logger.InfoContext(ctx, "message ingested",
		"inbound_email_id", id,
		"stored", stored,
		"already_stored", len(userIDs)-stored,
		"without_mailbox", ignored,
		"size", size,
		"duration_ms", time.Since(started).Milliseconds(),
	)
	return nil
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
