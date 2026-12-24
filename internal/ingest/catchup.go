package ingest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
)

// Received is what the catch-up needs from the BunMail client.
type Received interface {
	ReceivedSince(ctx context.Context, since time.Time, limit int) (bunmail.Page, error)
	ReceivedAfter(ctx context.Context, messageID string, limit int) (bunmail.Page, error)
}

// Position is where the catch-up remembers how far it has read.
type Position interface {
	CatchUpPosition(ctx context.Context) (installed, reached time.Time, err error)
	SaveCatchUpPosition(ctx context.Context, reached time.Time) error
}

const (
	// catchUpOverlap is how far before the last position a run starts. A
	// message gets its time when BunMail begins to store it, so one with an
	// earlier time can become visible after one with a later time.
	catchUpOverlap = time.Hour
	// catchUpPageSize is small because BunMail puts the parsed body of every
	// message into the page.
	catchUpPageSize = 10
)

// CatchUp finds the mail whose webhook never arrived, or whose attempts all
// failed: it reads BunMail's list of received messages and hands the ones
// that are missing to the same path as the webhook.
type CatchUp struct {
	service  *Service
	received Received
	position Position
	interval time.Duration
	// settled holds the messages that need no other look, with their received
	// time. Without it every run would go through the last hour again, and log
	// the same failure each time.
	settled map[string]time.Time
}

// NewCatchUp returns a CatchUp that stores mail through service.
func NewCatchUp(service *Service, received Received, position Position, interval time.Duration) *CatchUp {
	return &CatchUp{
		service:  service,
		received: received,
		position: position,
		interval: interval,
		settled:  map[string]time.Time{},
	}
}

// Run catches up at once and then on every interval, until ctx is cancelled.
// Runs never overlap: one that takes longer than the interval delays the next.
func (c *CatchUp) Run(ctx context.Context) {
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		c.runOnce(ctx)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// tally counts what one run did.
type tally struct {
	seen, ingested, skipped, failed int
}

// runOnce does one catch-up and logs one line about it.
func (c *CatchUp) runOnce(ctx context.Context) {
	started := time.Now()
	var count tally
	err := c.catchUp(ctx, &count)

	logger := c.service.logger.With(
		"seen", count.seen,
		"ingested", count.ingested,
		"skipped", count.skipped,
		"failed", count.failed,
		"duration_ms", time.Since(started).Milliseconds(),
	)
	switch {
	case err == nil:
		logger.InfoContext(ctx, "catch-up finished")
	case ctx.Err() != nil:
		logger.InfoContext(ctx, "catch-up interrupted by shutdown")
	default:
		logger.ErrorContext(ctx, "catch-up stopped early, the next run continues here", "error", err)
	}
}

// catchUp goes through BunMail's list, oldest first. The position is saved
// after each page, so a failure half way loses no progress. It never moves
// past a message that may still be stored later.
func (c *CatchUp) catchUp(ctx context.Context, count *tally) error {
	installed, reached, err := c.position.CatchUpPosition(ctx)
	if err != nil {
		return err
	}
	since := reached.Add(-catchUpOverlap)
	if since.Before(installed) {
		since = installed
	}
	// The list does not go back that far any more.
	maps.DeleteFunc(c.settled, func(_ string, receivedAt time.Time) bool { return receivedAt.Before(since) })

	for after := ""; ; {
		page, err := c.page(ctx, since, after)
		if err != nil {
			return err
		}
		for i := range page.Messages {
			if err := c.ingest(ctx, &page.Messages[i], count); err != nil {
				return err
			}
		}
		if last := len(page.Messages) - 1; last >= 0 {
			// A time in the future, from a clock that was wrong for a while,
			// would hide everything that arrives until then.
			reached := page.Messages[last].ReceivedAt
			if now := time.Now(); reached.After(now) {
				reached = now
			}
			if err := c.position.SaveCatchUpPosition(ctx, reached); err != nil {
				return err
			}
		}
		if page.Next == "" {
			return nil
		}
		after = page.Next
	}
}

// page reads one page: the first one by time, the others by the last id. After
// a failure it asks for one message at a time, in case the page is more than
// BunMail can put together.
func (c *CatchUp) page(ctx context.Context, since time.Time, after string) (bunmail.Page, error) {
	var page bunmail.Page
	limit := catchUpPageSize
	logger := c.service.logger.With("after", after)
	_, err := c.service.withRetries(ctx, logger, func() error {
		var err error
		if after == "" {
			page, err = c.received.ReceivedSince(ctx, since, limit)
		} else {
			page, err = c.received.ReceivedAfter(ctx, after, limit)
		}
		limit = 1
		return err
	})
	if err != nil {
		return bunmail.Page{}, fmt.Errorf("list received messages: %w", err)
	}
	return page, nil
}

// ingest stores one listed message if somebody still needs it. An error means
// the run has to stop here, because a later attempt may succeed.
func (c *CatchUp) ingest(ctx context.Context, message *bunmail.Message, count *tally) error {
	count.seen++
	if _, ok := c.settled[message.ID]; ok {
		count.skipped++
		return nil
	}

	started := time.Now()
	var result delivery
	logger := c.service.logger.With("inbound_email_id", message.ID)
	attempts, err := c.service.withRetries(ctx, logger, func() error {
		var err error
		result, err = c.service.deliver(ctx, message)
		return err
	})
	switch {
	case err == nil:
		// The usual case is a message the webhook already brought, and that
		// one has its line in the log.
		if result.stored > 0 || len(result.ignored) > 0 {
			c.service.logDelivery(ctx, message.ID, &result, started)
		}
		if result.stored > 0 {
			count.ingested++
		} else {
			count.skipped++
		}
	case ctx.Err() != nil || errors.Is(err, bunmail.ErrRefused) || !isFinal(err):
		// A refused key says nothing about this message.
		return fmt.Errorf("message %s: %w", message.ID, err)
	default:
		c.service.logFailure(ctx, message.ID, attempts, err)
		count.failed++
	}
	c.settled[message.ID] = message.ReceivedAt
	return nil
}
