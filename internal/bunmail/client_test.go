package bunmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testKey stands for the admin key. The tests look for it in every error.
const testKey = "test-admin-key-that-must-not-leak"

// newTestClient returns a Client for a test server that answers with handler.
// Every request must carry the key.
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testKey {
			t.Error("request without the api key")
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := New(server.URL, testKey)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return client
}

// answer returns a handler that sends one fixed answer.
func answer(status int, contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

// wantNoLeak fails when an error repeats the admin key or text of the answer.
func wantNoLeak(t *testing.T, err error) {
	t.Helper()
	for _, secret := range []string{testKey, "private"} {
		if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), secret) {
			t.Errorf("error %q holds %q", err, secret)
		}
	}
}

func TestRawMessageIsByteExact(t *testing.T) {
	t.Parallel()

	// Every byte value, a bare CR, a bare LF and no final line break.
	raw := []byte("Subject: hi\r\n\r\n\r \n ")
	for b := range 256 {
		raw = append(raw, byte(b))
	}
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/inbound/inb_1/raw" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "message/rfc822")
		w.Write(raw)
	})

	got, err := client.RawMessage(t.Context(), "inb_1")
	if err != nil {
		t.Fatalf("RawMessage() error = %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Errorf("RawMessage() = %q, want %q", got, raw)
	}
}

func TestMessage(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/inbound/inb_1" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		// The shape of BunMail 0.15.0, To header and body included.
		answer(http.StatusOK, "application/json;charset=utf-8", `{"success":true,"data":{
			"id":"inb_1","from":"sender@example.net","to":"forged@example.com",
			"envelopeRecipients":["alice@example.com","bob@example.com"],
			"subject":"private","html":null,"text":"private",
			"receivedAt":"2026-12-24T13:37:00.123Z","attachments":[]}}`)(w, r)
	})

	got, err := client.Message(t.Context(), "inb_1")
	if err != nil {
		t.Fatalf("Message() error = %v", err)
	}
	if want := time.Date(2026, 12, 24, 13, 37, 0, 123000000, time.UTC); !got.ReceivedAt.Equal(want) {
		t.Errorf("ReceivedAt = %v, want %v", got.ReceivedAt, want)
	}
	if got.ID != "inb_1" || strings.Join(got.EnvelopeRecipients, " ") != "alice@example.com bob@example.com" {
		t.Errorf("Message() = %+v", got)
	}
}

// Every way a call can fail, checked on both kinds of answers.
func TestFailedAnswers(t *testing.T) {
	t.Parallel()

	const page = "<html>private login page</html>"
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr error
	}{
		{"not found", answer(404, "application/json", `{"success":false,"error":"private"}`), ErrNotFound},
		{"wrong key", answer(401, "application/json", `{"success":false,"error":"private"}`), ErrRefused},
		{"not an admin key", answer(403, "application/json", `{"success":false,"error":"private","code":"ADMIN_REQUIRED"}`), ErrRefused},
		{"page of a proxy", answer(200, "text/html", page), ErrBadResponse},
		{"no content type", func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			io.WriteString(w, page)
		}, ErrBadResponse},
		{"empty json", answer(200, "application/json", `{}`), ErrBadResponse},
		{"broken json", answer(200, "application/json", `{"private`), ErrBadResponse},
		{"json of another type", answer(200, "application/json", `{"success":true,"data":"private"}`), ErrBadResponse},
		{"another message", answer(200, "application/json", `{"success":true,"data":{"id":"inb_2","receivedAt":"2026-12-24T13:37:00Z"}}`), ErrBadResponse},
		{"no received time", answer(200, "application/json", `{"success":true,"data":{"id":"inb_1"}}`), ErrBadResponse},
		{"empty raw message", answer(200, "message/rfc822", ""), ErrBadResponse},
		{"cut short", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", r.Header.Get("Accept"))
			w.Header().Set("Content-Length", "1000")
			io.WriteString(w, "private")
		}, io.ErrUnexpectedEOF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(t, tt.handler)

			_, err := client.Message(t.Context(), "inb_1")
			if !errors.Is(err, tt.wantErr) && tt.name != "empty raw message" {
				t.Errorf("Message() error = %v, want %v", err, tt.wantErr)
			}
			wantNoLeak(t, err)

			raw, err := client.RawMessage(t.Context(), "inb_1")
			if !errors.Is(err, tt.wantErr) || raw != nil {
				t.Errorf("RawMessage() = %q, %v, want nil, %v", raw, err, tt.wantErr)
			}
			wantNoLeak(t, err)
		})
	}
}

func TestStatusErrorDetails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		want       StatusError
	}{
		{"rate limit", 429, "17", `{"success":false,"error":"private","retryAfter":17}`, StatusError{StatusCode: 429, RetryAfter: 17 * time.Second}},
		{"code", 422, "", `{"success":false,"error":"private","code":"VALIDATION_ERROR"}`, StatusError{StatusCode: 422, Code: "VALIDATION_ERROR"}},
		{"code that is not one", 500, "", `{"code":"private\nline"}`, StatusError{StatusCode: 500}},
		{"answer of a proxy", 502, "soon", "<html>private</html>", StatusError{StatusCode: 502}},
		{"absurd wait", 503, "999999999", "", StatusError{StatusCode: 503, RetryAfter: time.Hour}},
		{"negative wait", 503, "-5", "", StatusError{StatusCode: 503}},
		{"created", 201, "", "", StatusError{StatusCode: 201}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				answer(tt.status, "application/json", tt.body)(w, r)
			})

			_, err := client.RawMessage(t.Context(), "inb_1")
			got, ok := errors.AsType[*StatusError](err)
			if !ok || *got != tt.want {
				t.Fatalf("error = %+v, want %+v", got, tt.want)
			}
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrRefused) {
				t.Errorf("error %v matches ErrNotFound or ErrRefused", err)
			}
			wantNoLeak(t, err)
		})
	}
}

func TestSizeLimits(t *testing.T) {
	t.Parallel()

	// The answer is as long as the path says, sent with and without its length
	// announced.
	for _, announced := range []bool{true, false} {
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", r.Header.Get("Accept"))
			size := 100
			if strings.Contains(r.URL.Path, "over") {
				size = 101
			}
			if !announced {
				w.(http.Flusher).Flush()
			}
			w.Write(bytes.Repeat([]byte("a"), size))
		})
		client.maxRawBytes, client.maxJSONBytes = 100, 100

		if raw, err := client.RawMessage(t.Context(), "exact"); err != nil || len(raw) != 100 {
			t.Errorf("announced %t: RawMessage(exact) = %d bytes, %v, want 100, nil", announced, len(raw), err)
		}
		if raw, err := client.RawMessage(t.Context(), "over"); !errors.Is(err, ErrTooLarge) || raw != nil {
			t.Errorf("announced %t: RawMessage(over) = %d bytes, %v, want ErrTooLarge", announced, len(raw), err)
		}
		if _, err := client.Message(t.Context(), "over"); !errors.Is(err, ErrTooLarge) {
			t.Errorf("announced %t: Message(over) error = %v, want ErrTooLarge", announced, err)
		}
	}
}

func TestTimeoutAndCancel(t *testing.T) {
	t.Parallel()

	// Sends the headers and a first byte, then stalls until the client gives
	// up: the limit has to cover the body too.
	stall := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "message/rfc822")
		io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		client := newTestClient(t, stall)
		if client.http.Timeout != defaultTimeout {
			t.Errorf("timeout = %v, want %v", client.http.Timeout, defaultTimeout)
		}
		client.http.Timeout = 50 * time.Millisecond

		_, err := client.RawMessage(t.Context(), "inb_1")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want a timeout", err)
		}
		wantNoLeak(t, err)
	})
	t.Run("cancel", func(t *testing.T) {
		t.Parallel()
		client := newTestClient(t, stall)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		if _, err := client.RawMessage(ctx, "inb_1"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want the context's", err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		// Nothing listens on port 1.
		client, err := New("http://127.0.0.1:1", testKey)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		_, err = client.RawMessage(t.Context(), "inb_1")
		if err == nil {
			t.Fatal("RawMessage() error = nil, want a connection error")
		}
		wantNoLeak(t, err)
	})
}

func TestRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()

	var followed atomic.Bool
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Store(true)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})

	_, err := client.RawMessage(t.Context(), "inb_1")
	if got, ok := errors.AsType[*StatusError](err); !ok || got.StatusCode != http.StatusFound {
		t.Errorf("error = %v, want status 302", err)
	}
	if followed.Load() {
		t.Error("the redirect was followed with the api key")
	}
}

func TestInvalidIDMakesNoRequest(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("request to %s", r.URL.Path)
	})
	for _, bad := range []string{"", ".", "..", "../api-keys", "inb_1/raw", "inb_1?a=b", "inb 1", "inb_1\n", strings.Repeat("a", 129)} {
		_, messageErr := client.Message(t.Context(), bad)
		_, rawErr := client.RawMessage(t.Context(), bad)
		for _, err := range []error{messageErr, rawErr, client.RevokeSendingKey(t.Context(), bad)} {
			if !errors.Is(err, ErrInvalidID) {
				t.Errorf("id %q: error = %v, want ErrInvalidID", bad, err)
			}
		}
	}
}

func TestBaseURLPathIsKept(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mail/api/v1/inbound/inb_1/raw" {
			t.Errorf("path = %s", r.URL.Path)
		}
		answer(http.StatusOK, "message/rfc822", "a")(w, r)
	})
	client.baseURL = client.baseURL.JoinPath("mail/")
	if _, err := client.RawMessage(t.Context(), "inb_1"); err != nil {
		t.Errorf("RawMessage() error = %v", err)
	}

	for _, bad := range []string{"", "bunmail", "http://" + testKey + " host/%zz"} {
		if _, err := New(bad, testKey); err == nil {
			t.Errorf("New(%q) error = nil", bad)
		} else {
			wantNoLeak(t, err)
		}
	}
}

func TestSecretsAreNeverPrinted(t *testing.T) {
	t.Parallel()

	client, err := New("http://bunmail:3000", testKey)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	secret := Secret(testKey)
	holder := struct{ Key Secret }{secret}

	var log bytes.Buffer
	for _, handler := range []slog.Handler{slog.NewJSONHandler(&log, nil), slog.NewTextHandler(&log, nil)} {
		slog.New(handler).Info("test", "client", client, "value", *client, "secret", secret, "holder", holder)
	}
	encoded, err := json.Marshal(holder)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	for _, text := range []string{
		log.String(),
		string(encoded),
		fmt.Sprintf("%v %+v %#v %s", client, client, client, client),
		fmt.Sprintf("%v %+v %#v %s", *client, *client, *client, *client),
		fmt.Sprintf("%v %+v %#v %s %q %x", secret, secret, secret, secret, secret, secret),
		fmt.Sprintf("%v %+v %#v", holder, holder, holder),
	} {
		if strings.Contains(text, testKey) || strings.Contains(text, fmt.Sprintf("%x", testKey)) {
			t.Errorf("printed text holds the key: %s", text)
		}
	}
	if secret.Reveal() != testKey {
		t.Error("Reveal() does not return the value")
	}
}
