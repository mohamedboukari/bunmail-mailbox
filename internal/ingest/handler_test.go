package ingest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testSecret is plainly not a real secret.
const testSecret = "test-webhook-secret-not-a-real-one-0000"

// testTolerance is the window used by the tests.
const testTolerance = 5 * time.Minute

// validBody is an email.received event as BunMail sends it. The subject and
// the addresses are markers the log checks look for.
const validBody = `{"event":"email.received","timestamp":"2026-12-10T12:00:00.000Z",` +
	`"data":{"inboundEmailId":"inb_0123456789abcdef","from":"sender-marker@example.org",` +
	`"to":"recipient-marker@example.com","subject":"subject-marker"}}`

// fakeClock is a clock the tests move by hand.
type fakeClock struct {
	mutex sync.Mutex
	now   time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_800_000_000, 0)}
}

func (c *fakeClock) Now() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.now = c.now.Add(d)
}

// fakeService records what the handler hands over.
type fakeService struct {
	mutex sync.Mutex
	ids   []string
	err   error
}

func (s *fakeService) Enqueue(_ context.Context, id string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.err != nil {
		return s.err
	}
	s.ids = append(s.ids, id)
	return nil
}

func (s *fakeService) received() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]string(nil), s.ids...)
}

// harness is a handler with its fakes and its captured log.
type harness struct {
	handler *Handler
	service *fakeService
	clock   *fakeClock
	logs    *bytes.Buffer
}

func newHarness() *harness {
	h := &harness{service: &fakeService{}, clock: newFakeClock(), logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(h.logs, nil))
	h.handler = NewHandler(NewVerifier(testSecret, testTolerance, h.clock.Now), h.service, logger)
	return h
}

// sign computes the signature BunMail would send.
func sign(secret, timestamp, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "." + body))
	return hex.EncodeToString(mac.Sum(nil))
}

// signedRequest builds a correctly signed POST at the clock's current time.
func (h *harness) signedRequest(body string) *http.Request {
	timestamp := strconv.FormatInt(h.clock.Now().Unix(), 10)
	r := httptest.NewRequest(http.MethodPost, "/webhooks/bunmail", strings.NewReader(body))
	r.Header.Set(headerTimestamp, timestamp)
	r.Header.Set(headerSignature, sign(testSecret, timestamp, body))
	return r
}

// do sends the request and returns the status code.
func (h *harness) do(r *http.Request) int {
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	return w.Code
}

func TestHandlerAcceptsValidRequest(t *testing.T) {
	t.Parallel()

	h := newHarness()
	if got := h.do(h.signedRequest(validBody)); got != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", got, http.StatusAccepted)
	}
	if got := h.service.received(); len(got) != 1 || got[0] != "inb_0123456789abcdef" {
		t.Errorf("service received %v, want the one inbound email id", got)
	}
	if !strings.Contains(h.logs.String(), `"msg":"webhook event accepted"`) {
		t.Errorf("log = %s, want the accepted line", h.logs)
	}
}

func TestHandlerRejects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// request builds the request to send from a fresh harness.
		request    func(h *harness) *http.Request
		wantStatus int
		wantReason string
	}{
		{
			name: "wrong signature",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				r.Header.Set(headerSignature, sign("another-secret-another-secret-0000", r.Header.Get(headerTimestamp), validBody))
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrBadSignature.Error(),
		},
		{
			name: "signature over another body",
			request: func(h *harness) *http.Request {
				tampered := strings.Replace(validBody, "inb_0123456789abcdef", "inb_ffffffffffffffff", 1)
				r := h.signedRequest(tampered)
				r.Header.Set(headerSignature, sign(testSecret, r.Header.Get(headerTimestamp), validBody))
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrBadSignature.Error(),
		},
		{
			name: "signature over the body alone, without the timestamp",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				mac := hmac.New(sha256.New, []byte(testSecret))
				mac.Write([]byte(validBody))
				r.Header.Set(headerSignature, hex.EncodeToString(mac.Sum(nil)))
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrBadSignature.Error(),
		},
		{
			name: "signature is not hex",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				r.Header.Set(headerSignature, "not-a-signature")
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrBadSignature.Error(),
		},
		{
			name: "signature too short",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				r.Header.Set(headerSignature, r.Header.Get(headerSignature)[:32])
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrBadSignature.Error(),
		},
		{
			name: "missing signature header",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				r.Header.Del(headerSignature)
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrMissingHeader.Error(),
		},
		{
			name: "missing timestamp header",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				r.Header.Del(headerTimestamp)
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrMissingHeader.Error(),
		},
		{
			name: "timestamp is not a number",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				r.Header.Set(headerTimestamp, "yesterday")
				r.Header.Set(headerSignature, sign(testSecret, "yesterday", validBody))
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrBadTimestamp.Error(),
		},
		{
			name: "stale timestamp with a signature that matches it",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				h.clock.Advance(testTolerance + time.Second)
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrStaleTimestamp.Error(),
		},
		{
			name: "timestamp from the future with a signature that matches it",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				h.clock.Advance(-testTolerance - time.Second)
				return r
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: ErrStaleTimestamp.Error(),
		},
		{
			name: "oversized body",
			request: func(h *harness) *http.Request {
				return h.signedRequest(`{"event":"email.received","pad":"` + strings.Repeat("x", maxBodyBytes) + `"}`)
			},
			wantStatus: http.StatusRequestEntityTooLarge,
			wantReason: "body too large",
		},
		{
			name: "wrong method",
			request: func(h *harness) *http.Request {
				r := h.signedRequest(validBody)
				r.Method = http.MethodGet
				return r
			},
			wantStatus: http.StatusMethodNotAllowed,
			wantReason: "method not allowed",
		},
		{
			name:       "signed body that is not JSON",
			request:    func(h *harness) *http.Request { return h.signedRequest("subject-marker is not json") },
			wantStatus: http.StatusBadRequest,
			wantReason: "body is not the expected JSON",
		},
		{
			name: "signed event without an inbound email id",
			request: func(h *harness) *http.Request {
				return h.signedRequest(`{"event":"email.received","data":{"subject":"subject-marker"}}`)
			},
			wantStatus: http.StatusBadRequest,
			wantReason: ErrBadInboundID.Error(),
		},
		{
			name: "signed event whose id would change the request path",
			request: func(h *harness) *http.Request {
				return h.signedRequest(`{"event":"email.received","data":{"inboundEmailId":"../../api-keys"}}`)
			},
			wantStatus: http.StatusBadRequest,
			wantReason: ErrBadInboundID.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness()
			r := tt.request(h)
			signature := r.Header.Get(headerSignature)

			if got := h.do(r); got != tt.wantStatus {
				t.Errorf("status = %d, want %d", got, tt.wantStatus)
			}
			// Nothing is processed on rejection.
			if got := h.service.received(); len(got) != 0 {
				t.Errorf("service received %v, want nothing", got)
			}

			logs := h.logs.String()
			if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, tt.wantReason) {
				t.Errorf("log = %s, want a warn line with reason %q", logs, tt.wantReason)
			}
			// The log never holds the secret, the signature or the content.
			leaks := []string{testSecret, "subject-marker", "sender-marker", "recipient-marker"}
			if len(signature) == hex.EncodedLen(sha256.Size) {
				leaks = append(leaks, signature)
			}
			for _, leak := range leaks {
				if strings.Contains(logs, leak) {
					t.Errorf("log = %s, leaks %q", logs, leak)
				}
			}
		})
	}
}

func TestHandlerRejectsReplay(t *testing.T) {
	t.Parallel()

	h := newHarness()
	first := h.signedRequest(validBody)
	replay := httptest.NewRequest(http.MethodPost, "/webhooks/bunmail", strings.NewReader(validBody))
	replay.Header = first.Header.Clone()

	if got := h.do(first); got != http.StatusAccepted {
		t.Fatalf("first status = %d, want %d", got, http.StatusAccepted)
	}
	// The same signed request again, still inside the window.
	h.clock.Advance(time.Minute)
	if got := h.do(replay); got != http.StatusUnauthorized {
		t.Errorf("replay status = %d, want %d", got, http.StatusUnauthorized)
	}
	if got := h.service.received(); len(got) != 1 {
		t.Errorf("service received %d events, want 1", len(got))
	}
	if !strings.Contains(h.logs.String(), ErrReplay.Error()) {
		t.Errorf("log = %s, want the replay reason", h.logs)
	}

	// A retry by BunMail is signed again with a fresh timestamp: it is a new
	// request and passes. De-duplication of the message is the store's job.
	if got := h.do(h.signedRequest(validBody)); got != http.StatusAccepted {
		t.Errorf("retry status = %d, want %d", got, http.StatusAccepted)
	}
}

func TestHandlerIgnoresOtherEvents(t *testing.T) {
	t.Parallel()

	h := newHarness()
	body := `{"event":"email.sent","data":{"emailId":"msg_0123"}}`
	if got := h.do(h.signedRequest(body)); got != http.StatusNoContent {
		t.Errorf("status = %d, want %d", got, http.StatusNoContent)
	}
	if got := h.service.received(); len(got) != 0 {
		t.Errorf("service received %v, want nothing", got)
	}
}

func TestHandlerWhenServiceCannotTakeWork(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{name: "queue full", err: ErrQueueFull, wantStatus: http.StatusServiceUnavailable},
		{name: "unexpected error", err: errors.New("boom"), wantStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness()
			h.service.err = tt.err
			if got := h.do(h.signedRequest(validBody)); got != tt.wantStatus {
				t.Errorf("status = %d, want %d", got, tt.wantStatus)
			}
		})
	}
}

func TestVerifierForgetsExpiredSignatures(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	verifier := NewVerifier(testSecret, testTolerance, clock.Now)

	for i := range 3 {
		clock.Advance(time.Second)
		timestamp := strconv.FormatInt(clock.Now().Unix(), 10)
		body := []byte(strconv.Itoa(i))
		if err := verifier.Verify(timestamp, sign(testSecret, timestamp, string(body)), body); err != nil {
			t.Fatalf("Verify() error = %v", err)
		}
	}
	if got := len(verifier.seen); got != 3 {
		t.Fatalf("remembered signatures = %d, want 3", got)
	}

	// Once their timestamps are out of the window the timestamp check
	// refuses them anyway, so the next accepted request drops them.
	clock.Advance(2*testTolerance + time.Second)
	timestamp := strconv.FormatInt(clock.Now().Unix(), 10)
	if err := verifier.Verify(timestamp, sign(testSecret, timestamp, "new"), []byte("new")); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if got := len(verifier.seen); got != 1 {
		t.Errorf("remembered signatures = %d, want 1", got)
	}
}

func TestVerifierAcceptsOneOfManyConcurrentCopies(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	verifier := NewVerifier(testSecret, testTolerance, clock.Now)
	timestamp := strconv.FormatInt(clock.Now().Unix(), 10)
	signature := sign(testSecret, timestamp, validBody)

	const copies = 20
	results := make([]error, copies)
	var wg sync.WaitGroup
	for i := range copies {
		wg.Go(func() { results[i] = verifier.Verify(timestamp, signature, []byte(validBody)) })
	}
	wg.Wait()

	accepted := 0
	for _, err := range results {
		switch {
		case err == nil:
			accepted++
		case !errors.Is(err, ErrReplay):
			t.Errorf("Verify() error = %v, want nil or ErrReplay", err)
		}
	}
	if accepted != 1 {
		t.Errorf("accepted %d copies, want exactly 1", accepted)
	}
}

func TestServiceQueue(t *testing.T) {
	t.Parallel()

	logs := &bytes.Buffer{}
	service := NewService(2, slog.New(slog.NewJSONHandler(logs, nil)))

	for _, id := range []string{"inb_1", "inb_2"} {
		if err := service.Enqueue(t.Context(), id); err != nil {
			t.Fatalf("Enqueue(%s) error = %v", id, err)
		}
	}
	if err := service.Enqueue(t.Context(), "inb_3"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Enqueue() on a full queue error = %v, want ErrQueueFull", err)
	}
	if !strings.Contains(logs.String(), `"msg":"ingest queue full"`) {
		t.Errorf("log = %s, want the queue full warning", logs)
	}

	if got := <-service.Pending(); got != "inb_1" {
		t.Errorf("Pending() = %s, want inb_1 first", got)
	}
	if err := service.Enqueue(t.Context(), "inb_3"); err != nil {
		t.Errorf("Enqueue() after one was taken error = %v", err)
	}
}
