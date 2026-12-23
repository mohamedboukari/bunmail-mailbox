package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
)

// Headers BunMail sets on every webhook delivery.
const (
	headerSignature = "X-BunMail-Signature"
	headerTimestamp = "X-BunMail-Timestamp"
)

// maxBodyBytes caps the webhook body. An email.received event is a few
// hundred bytes (ids, addresses, a subject); the message itself is fetched
// separately. The cap keeps an unauthenticated caller from making the
// service buffer or hash a large body.
const maxBodyBytes = 64 << 10

// Enqueuer is what the handler needs from the service: a place to hand a
// verified inbound email id to, without waiting for the work.
type Enqueuer interface {
	Enqueue(ctx context.Context, inboundEmailID string) error
}

// Handler is the HTTP endpoint for BunMail's webhook. It only checks the
// request and passes the inbound email id on; fetching and storing the
// message is the service's work.
type Handler struct {
	verifier *Verifier
	service  Enqueuer
	logger   *slog.Logger
}

// NewHandler returns the webhook handler.
func NewHandler(verifier *Verifier, service Enqueuer, logger *slog.Logger) *Handler {
	return &Handler{verifier: verifier, service: service, logger: logger}
}

// ServeHTTP checks the request in order of cost and trust: method, headers
// and timestamp first, then the size capped body and its signature, and only
// after that the JSON. Nothing from an unverified body is parsed, logged or
// acted on. A refused request gets a bare status code: the reason goes to
// the log, never to the caller.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.reject(ctx, w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	signature := r.Header.Get(headerSignature)
	timestamp := r.Header.Get(headerTimestamp)
	if signature == "" || timestamp == "" {
		h.reject(ctx, w, r, http.StatusUnauthorized, ErrMissingHeader.Error())
		return
	}
	// The timestamp needs no body, so a stale or malformed one is refused
	// before a single body byte is read.
	if _, err := h.verifier.CheckTimestamp(timestamp); err != nil {
		h.reject(ctx, w, r, http.StatusUnauthorized, err.Error())
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			h.reject(ctx, w, r, http.StatusRequestEntityTooLarge, "body too large")
			return
		}
		h.reject(ctx, w, r, http.StatusBadRequest, "body could not be read")
		return
	}

	if err := h.verifier.Verify(timestamp, signature, body); err != nil {
		h.reject(ctx, w, r, http.StatusUnauthorized, err.Error())
		return
	}

	// From here on the request is known to come from BunMail.
	var event webhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		h.reject(ctx, w, r, http.StatusBadRequest, "body is not the expected JSON")
		return
	}
	if event.Event != eventEmailReceived {
		// The webhook may be subscribed to more events than this service
		// uses. Accept them, so BunMail does not retry, and do nothing.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !validInboundID(event.Data.InboundEmailID) {
		h.reject(ctx, w, r, http.StatusBadRequest, ErrBadInboundID.Error())
		return
	}

	if err := h.service.Enqueue(ctx, event.Data.InboundEmailID); err != nil {
		if errors.Is(err, ErrQueueFull) {
			// The service logged it. BunMail retries with a backoff.
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		h.logger.ErrorContext(ctx, "webhook event not accepted",
			"inbound_email_id", event.Data.InboundEmailID, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	h.logger.InfoContext(ctx, "webhook event accepted", "inbound_email_id", event.Data.InboundEmailID)
	w.WriteHeader(http.StatusAccepted)
}

// reject answers with a bare status and logs why. The log line holds the
// reason and where the request came from, and nothing of what it carried:
// no header value, no body, no signature.
func (h *Handler) reject(ctx context.Context, w http.ResponseWriter, r *http.Request, status int, reason string) {
	h.logger.WarnContext(ctx, "webhook request rejected",
		"reason", reason,
		"status", status,
		"remote_addr", r.RemoteAddr,
	)
	w.WriteHeader(status)
}
