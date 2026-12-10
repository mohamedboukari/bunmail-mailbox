package ingest

import (
	"context"
	"log/slog"
)

// Service takes verified events from the handler. For now it is only the
// queue between the webhook and the worker that fetches and stores the
// message (#6): the handler must answer BunMail within its 10 second limit,
// so it never does that work itself.
//
// The queue lives in memory. An event that is still queued when the process
// stops is not lost for good: BunMail keeps the message, and the catch-up
// poll (#24) finds it.
type Service struct {
	queue  chan string
	logger *slog.Logger
}

// NewService returns a Service whose queue holds up to queueSize inbound
// email ids.
func NewService(queueSize int, logger *slog.Logger) *Service {
	return &Service{queue: make(chan string, queueSize), logger: logger}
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

// Pending is the stream of inbound email ids waiting to be ingested, read by
// the worker.
func (s *Service) Pending() <-chan string {
	return s.queue
}
