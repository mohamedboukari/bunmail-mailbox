package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/bunmail"
	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// fakeList is BunMail's list of received messages, and the catch-up position.
type fakeList struct {
	*scriptedBunMail
	listed []bunmail.Message
	// failures are the errors of the next calls for a page.
	failures []error
	// rawFailures are the errors of the downloads, by message id.
	rawFailures map[string]error

	limits             []int
	since              []time.Time
	calledAt           []time.Time
	installed, reached time.Time
}

func (l *fakeList) ReceivedSince(_ context.Context, since time.Time, limit int) (bunmail.Page, error) {
	l.limits = append(l.limits, limit)
	l.since = append(l.since, since)
	l.calledAt = append(l.calledAt, time.Now())
	if len(l.failures) > 0 {
		err := l.failures[0]
		l.failures = l.failures[1:]
		return bunmail.Page{}, err
	}
	return bunmail.Page{Messages: l.listed}, nil
}

func (*fakeList) ReceivedAfter(context.Context, string, int) (bunmail.Page, error) {
	return bunmail.Page{}, errors.New("no second page here")
}

func (l *fakeList) RawMessage(_ context.Context, id string) ([]byte, error) {
	l.rawCalls++
	return []byte("raw"), l.rawFailures[id]
}

func (l *fakeList) CatchUpPosition(context.Context) (installed, reached time.Time, err error) {
	return l.installed, l.reached, nil
}

func (l *fakeList) SaveCatchUpPosition(_ context.Context, reached time.Time) error {
	l.reached = reached
	return nil
}

// newFakeCatchUp returns a catch-up over messages for alice, received one
// minute apart and the last one just now.
func newFakeCatchUp(ids ...string) (*CatchUp, *fakeList, *fakeMessages, *bytes.Buffer) {
	now := time.Now()
	list := &fakeList{scriptedBunMail: &scriptedBunMail{}, installed: now.Add(-24 * time.Hour), reached: now.Add(-2 * time.Hour)}
	for i, id := range ids {
		list.listed = append(list.listed, bunmail.Message{
			ID: id, EnvelopeRecipients: []string{alice}, ReceivedAt: now.Add(time.Duration(i-len(ids)+1) * time.Minute),
		})
	}
	store, logs := &fakeMessages{}, &bytes.Buffer{}
	service := NewService(list, fakeUsers{alice: 1}, store, Options{RetryWaits: testWaits}, slog.New(slog.NewJSONHandler(logs, nil)))
	return NewCatchUp(service, list, list, 5*time.Minute), list, store, logs
}

func TestCatchUpRunsAtOnceAndOnTheInterval(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		catchUp, list, _, _ := newFakeCatchUp()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		started := time.Now()
		go func() {
			catchUp.Run(ctx)
			close(done)
		}()
		time.Sleep(11 * time.Minute)
		cancel()
		<-done
		var after []time.Duration
		for _, at := range list.calledAt {
			after = append(after, at.Sub(started))
		}
		if want := []time.Duration{0, 5 * time.Minute, 10 * time.Minute}; !slices.Equal(after, want) {
			t.Errorf("runs after %v, want %v", after, want)
		}
	})
}

func TestCatchUpStartsAnHourBack(t *testing.T) {
	t.Parallel()

	catchUp, list, _, _ := newFakeCatchUp()
	catchUp.runOnce(t.Context())
	if want := list.reached.Add(-time.Hour); !list.since[0].Equal(want) {
		t.Errorf("since = %v, want %v", list.since[0], want)
	}
	// Never past the installation.
	list.installed = list.reached.Add(-time.Minute)
	catchUp.runOnce(t.Context())
	if !list.since[1].Equal(list.installed) {
		t.Errorf("since = %v, want the installation %v", list.since[1], list.installed)
	}
}

func TestCatchUpFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		// settled tells that the run goes on and nobody asks again.
		settled bool
	}{
		{"deleted in bunmail", &bunmail.StatusError{StatusCode: 404}, true},
		{"too large", bunmail.ErrTooLarge, true},
		{"bunmail down", io.ErrUnexpectedEOF, false},
		{"key refused", &bunmail.StatusError{StatusCode: 401}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				catchUp, list, store, logs := newFakeCatchUp("inb_1", "inb_2", "inb_3")
				before := list.reached
				list.rawFailures = map[string]error{"inb_2": tt.err}

				catchUp.runOnce(t.Context())
				if len(store.stored["inb_1"]) != 1 || (len(store.stored["inb_3"]) == 1) != tt.settled {
					t.Errorf("stored = %v", store.stored)
				}
				if moved := !list.reached.Equal(before); moved != tt.settled {
					t.Errorf("position moved = %t, want %t", moved, tt.settled)
				}
				if !strings.Contains(logs.String(), "inb_2") {
					t.Errorf("log = %s, want the message that failed", logs)
				}

				list.rawFailures, list.rawCalls = nil, 0
				logs.Reset()
				catchUp.runOnce(t.Context())
				if tt.settled {
					if list.rawCalls != 0 || strings.Contains(logs.String(), "inb_") {
						t.Errorf("%d downloads and log %s, want the message left alone", list.rawCalls, logs)
					}
				} else if len(store.stored["inb_2"]) != 1 || len(store.stored["inb_3"]) != 1 {
					t.Errorf("stored = %v, want everything after the next run", store.stored)
				}
			})
		})
	}
}

func TestCatchUpListFailure(t *testing.T) {
	t.Parallel()

	t.Run("asks for less, then goes on", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			catchUp, list, store, _ := newFakeCatchUp("inb_1")
			list.failures = []error{&bunmail.StatusError{StatusCode: 500}}
			catchUp.runOnce(t.Context())
			if want := []int{catchUpPageSize, 1}; !slices.Equal(list.limits, want) || len(store.stored) != 1 {
				t.Errorf("limits = %v, stored = %v, want %v and one message", list.limits, store.stored, want)
			}
		})
	})
	t.Run("gives up until the next run", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			catchUp, list, _, logs := newFakeCatchUp("inb_1")
			before := list.reached
			list.failures = []error{io.EOF, io.EOF, io.EOF, io.EOF}
			catchUp.runOnce(t.Context())
			if len(list.limits) != 3 || !list.reached.Equal(before) || !strings.Contains(logs.String(), `"level":"ERROR"`) {
				t.Errorf("%d attempts, position %v, log %s", len(list.limits), list.reached, logs)
			}
		})
	})
}

func TestCatchUpIgnoresAFutureTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		catchUp, list, store, _ := newFakeCatchUp("inb_1")
		list.listed[0].ReceivedAt = time.Now().Add(24 * 365 * time.Hour)
		catchUp.runOnce(t.Context())
		if len(store.stored) != 1 || !list.reached.Equal(time.Now()) {
			t.Errorf("stored = %v, position = %v, want one message and now", store.stored, list.reached)
		}
	})
}

func TestCatchUpForgetsOldMessages(t *testing.T) {
	t.Parallel()

	catchUp, list, _, _ := newFakeCatchUp("inb_1", "inb_2")
	list.listed[0].ReceivedAt = time.Now().Add(-90 * time.Minute)
	catchUp.runOnce(t.Context())
	list.listed = nil
	catchUp.runOnce(t.Context())
	if _, ok := catchUp.settled["inb_2"]; !ok || len(catchUp.settled) != 1 {
		t.Errorf("settled = %v, want only the message of the last hour", catchUp.settled)
	}
}

func TestCatchUpStopsQuietly(t *testing.T) {
	t.Parallel()

	catchUp, list, _, logs := newFakeCatchUp("inb_1")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	list.failures = []error{ctx.Err()}
	catchUp.runOnce(ctx)
	if !strings.Contains(logs.String(), `"msg":"catch-up interrupted by shutdown"`) || strings.Contains(logs.String(), "ERROR") {
		t.Errorf("log = %s, want no error for a stop", logs)
	}
}

// A user without an INBOX must not cost the others their next attempt.
func TestIsFinalForSeveralUsers(t *testing.T) {
	t.Parallel()

	noInbox := fmt.Errorf("user 1: %w", messages.ErrNoInbox)
	tests := []struct {
		name string
		errs []error
		want bool
	}{
		{"all final", []error{noInbox, noInbox}, true},
		{"one temporary", []error{noInbox, errors.New("user 2: connection lost")}, false},
	}
	for _, tt := range tests {
		if got := isFinal(fmt.Errorf("stored for 0 of 2 users: %w", errors.Join(tt.errs...))); got != tt.want {
			t.Errorf("%s: isFinal() = %t, want %t", tt.name, got, tt.want)
		}
	}
}
