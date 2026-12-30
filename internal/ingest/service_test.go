package ingest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
	"github.com/mohamedboukari/bunmail-mailbox/internal/spam"
)

// scriptedBunMail answers each call for a message with the next error of its
// script, and with success once the script is used up.
type scriptedBunMail struct {
	recipients []string
	script     []error
	calls      []string
	lastCall   time.Time
	rawCalls   int
}

func (b *scriptedBunMail) Message(_ context.Context, id string) (bunmail.Message, error) {
	b.calls = append(b.calls, id)
	b.lastCall = time.Now()
	if len(b.script) > 0 {
		err := b.script[0]
		b.script = b.script[1:]
		if err != nil {
			return bunmail.Message{}, err
		}
	}
	return bunmail.Message{ID: id, EnvelopeRecipients: b.recipients, ReceivedAt: time.Unix(1, 0)}, nil
}

func (b *scriptedBunMail) RawMessage(context.Context, string) ([]byte, error) {
	b.rawCalls++
	return []byte("raw"), nil
}

// fakeUsers maps addresses to user ids.
type fakeUsers map[string]int64

func (u fakeUsers) IDsByAddress(_ context.Context, addresses []string) (map[string]int64, error) {
	ids := map[string]int64{}
	for _, address := range addresses {
		if id, ok := u[address]; ok {
			ids[address] = id
		}
	}
	return ids, nil
}

// fakeMessages remembers who got what.
type fakeMessages struct {
	stored map[string][]int64
	err    error
}

func (m *fakeMessages) NotIngested(_ context.Context, id string, userIDs []int64) ([]int64, error) {
	return slices.DeleteFunc(slices.Clone(userIDs), func(u int64) bool { return slices.Contains(m.stored[id], u) }), nil
}

func (m *fakeMessages) Receive(_ context.Context, incoming *messages.Incoming) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	if m.stored == nil {
		m.stored = map[string][]int64{}
	}
	m.stored[incoming.InboundID] = append(m.stored[incoming.InboundID], incoming.UserIDs...)
	return len(incoming.UserIDs), nil
}

var testWaits = []time.Duration{time.Second, 5 * time.Second}

// runOne queues one message, runs the worker for an hour of fake time and
// returns how long the attempts took and the log.
func runOne(t *testing.T, bunMail *scriptedBunMail, store *fakeMessages) (took time.Duration, logs string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		buffer := &bytes.Buffer{}
		service := NewService(bunMail, fakeUsers{"alice@example.com": 1}, store,
			Options{QueueSize: 1, RetryWaits: testWaits}, slog.New(slog.NewJSONHandler(buffer, nil)))
		if err := service.Enqueue(t.Context(), "inb_1"); err != nil {
			t.Fatalf("Enqueue() error = %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := time.Now()
		done := make(chan struct{})
		go func() {
			service.Run(ctx)
			close(done)
		}()
		time.Sleep(time.Hour)
		cancel()
		<-done
		took, logs = bunMail.lastCall.Sub(started), buffer.String()
	})
	return took, logs
}

func TestRunRetries(t *testing.T) {
	t.Parallel()

	busy := &bunmail.StatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 40 * time.Second}
	busyForever := &bunmail.StatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: time.Hour}
	tests := []struct {
		name       string
		script     []error
		storeErr   error
		wantCalls  int
		wantTook   time.Duration
		wantStored bool
		wantLog    string
	}{
		{"success at once", nil, nil, 1, 0, true, `"msg":"message ingested"`},
		{"network failure, then success", []error{io.ErrUnexpectedEOF}, nil, 2, time.Second, true, `"msg":"ingest failed, will retry"`},
		{"two failures, then success", []error{io.EOF, io.EOF}, nil, 3, 6 * time.Second, true, `"msg":"message ingested"`},
		{"attempts used up", []error{io.EOF, io.EOF, io.EOF, io.EOF}, nil, 3, 6 * time.Second, false, `"msg":"message not ingested"`},
		{"waits as long as bunmail asks", []error{busy}, nil, 2, 40 * time.Second, true, `"msg":"message ingested"`},
		{"never waits over a minute", []error{busyForever}, nil, 2, time.Minute, true, `"msg":"message ingested"`},
		{"deleted in bunmail", []error{&bunmail.StatusError{StatusCode: 404}}, nil, 1, 0, false, `"msg":"message is no longer in bunmail"`},
		{"key refused", []error{&bunmail.StatusError{StatusCode: 401}}, nil, 1, 0, false, `"msg":"message not ingested"`},
		{"too large", []error{bunmail.ErrTooLarge}, nil, 1, 0, false, `"msg":"message not ingested"`},
		{"user without an INBOX", nil, messages.ErrNoInbox, 1, 0, false, `"msg":"message not ingested"`},
		{"store fails", nil, errors.New("database down"), 3, 6 * time.Second, false, `"attempts":3`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bunMail := &scriptedBunMail{recipients: []string{"alice@example.com"}, script: tt.script}
			store := &fakeMessages{err: tt.storeErr}

			took, logs := runOne(t, bunMail, store)
			if len(bunMail.calls) != tt.wantCalls || took != tt.wantTook {
				t.Errorf("%d attempts in %v, want %d in %v", len(bunMail.calls), took, tt.wantCalls, tt.wantTook)
			}
			if stored := len(store.stored["inb_1"]) == 1; stored != tt.wantStored {
				t.Errorf("stored = %t, want %t", stored, tt.wantStored)
			}
			if !strings.Contains(logs, tt.wantLog) || !strings.Contains(logs, `"inbound_email_id":"inb_1"`) {
				t.Errorf("log = %s, want %s with the id", logs, tt.wantLog)
			}
		})
	}
}

func TestRunStopsDuringAWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		logs := &bytes.Buffer{}
		bunMail := &scriptedBunMail{script: []error{io.EOF, io.EOF, io.EOF}}
		service := NewService(bunMail, fakeUsers{}, &fakeMessages{},
			Options{QueueSize: 3, RetryWaits: []time.Duration{time.Hour}}, slog.New(slog.NewJSONHandler(logs, nil)))
		for _, id := range []string{"inb_1", "inb_2", "inb_3"} {
			if err := service.Enqueue(t.Context(), id); err != nil {
				t.Fatalf("Enqueue() error = %v", err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			service.Run(ctx)
			close(done)
		}()
		synctest.Wait()
		started := time.Now()
		cancel()
		<-done
		if waited := time.Since(started); waited != 0 {
			t.Errorf("Run() returned %v after the stop, want at once", waited)
		}
		// The first message was given one more try with a cancelled context at
		// most; the others were never started.
		if slices.Contains(bunMail.calls, "inb_2") {
			t.Errorf("calls = %v, want no new message after the stop", bunMail.calls)
		}
		if !strings.Contains(logs.String(), `"waiting":2`) {
			t.Errorf("log = %s, want the two messages left behind", logs)
		}
	})
}

// stoppingFilter stops the service while it checks a message.
type stoppingFilter struct{ stop context.CancelFunc }

func (f stoppingFilter) Check(ctx context.Context, _ *spam.Message) (spam.Verdict, error) {
	f.stop()
	return spam.Verdict{}, ctx.Err()
}

// A message is not put in the INBOX unchecked only because the service stops.
func TestStopDuringTheSpamCheckStoresNothing(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	store := &fakeMessages{}
	service := NewService(&scriptedBunMail{recipients: []string{"alice@example.com"}}, fakeUsers{"alice@example.com": 1}, store,
		Options{SpamFilter: stoppingFilter{cancel}}, slog.New(slog.DiscardHandler))
	if err := service.Ingest(ctx, "inb_1"); !errors.Is(err, context.Canceled) {
		t.Errorf("Ingest() error = %v, want context.Canceled", err)
	}
	if len(store.stored) != 0 {
		t.Errorf("stored = %v, want nothing", store.stored)
	}
}

// scriptedFilter answers each check with the next error of its script, and with
// spam once the script is used up.
type scriptedFilter struct {
	script []error
	checks int
}

func (f *scriptedFilter) Check(context.Context, *spam.Message) (spam.Verdict, error) {
	f.checks++
	if len(f.script) > 0 {
		err := f.script[0]
		f.script = f.script[1:]
		if err != nil {
			return spam.Verdict{}, err
		}
	}
	return spam.Verdict{Spam: true, Score: 9}, nil
}

// A restart of rspamd costs one pause, and not one for each message.
func TestSpamCheckIsRetriedOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		down := errors.New("connection refused")
		filter := &scriptedFilter{script: []error{down, nil, down, down, down, nil, down}}
		logs := &bytes.Buffer{}
		service := NewService(&scriptedBunMail{recipients: []string{"alice@example.com"}}, fakeUsers{"alice@example.com": 1}, &fakeMessages{},
			Options{SpamFilter: filter, SpamRetryWait: 10 * time.Second}, slog.New(slog.NewJSONHandler(logs, nil)))

		for _, step := range []struct {
			id     string
			checks int
			waited time.Duration
			junk   bool
		}{
			{id: "back after the pause", checks: 2, waited: 10 * time.Second, junk: true},
			{id: "still down after the pause", checks: 2, waited: 10 * time.Second},
			{id: "known to be down", checks: 1},
			{id: "up", checks: 1, junk: true},
			{id: "down again", checks: 2, waited: 10 * time.Second, junk: true},
		} {
			filter.checks = 0
			logs.Reset()
			started := time.Now()
			if err := service.Ingest(t.Context(), step.id); err != nil {
				t.Fatalf("%s: Ingest() error = %v", step.id, err)
			}
			if waited := time.Since(started); filter.checks != step.checks || waited != step.waited {
				t.Errorf("%s: %d checks in %v, want %d in %v", step.id, filter.checks, waited, step.checks, step.waited)
			}
			if got := strings.Contains(logs.String(), `"junk":true`); got != step.junk {
				t.Errorf("%s: junk = %t, want %t, log = %s", step.id, got, step.junk, logs)
			}
		}
	})
}

func TestEnqueue(t *testing.T) {
	t.Parallel()

	logs := &bytes.Buffer{}
	service := NewService(nil, nil, nil, Options{QueueSize: 2}, slog.New(slog.NewJSONHandler(logs, nil)))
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
	if got := <-service.queue; got != "inb_1" {
		t.Errorf("first in the queue = %s, want inb_1", got)
	}
}
