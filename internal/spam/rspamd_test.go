package spam

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// secret stands for something of the message. It must never be in an error.
const secret = "content-marker"

// fakeRspamd answers every request the same way and remembers the last one.
func fakeRspamd(t *testing.T, status int, contentType, body string) (checker *Rspamd, header *http.Header, got *string) {
	t.Helper()
	header, got = &http.Header{}, new(string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/checkv2" {
			t.Errorf("request = %s %s, %v", r.Method, r.URL.Path, err)
		}
		*header, *got = r.Header.Clone(), string(raw)
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	checker, err := NewRspamd(server.URL)
	if err != nil {
		t.Fatalf("NewRspamd() error = %v", err)
	}
	return checker, header, got
}

func TestCheckVerdict(t *testing.T) {
	t.Parallel()

	const limits = `"thresholds":{"reject":15.0,"add header":6.0,"greylist":4.0}`
	tests := []struct {
		name, body string
		want       Verdict
	}{
		{"no action", `{"action":"no action","score":-0.1,` + limits + `}`, Verdict{Score: -0.1}},
		{"greylist", `{"action":"greylist","score":5.9}`, Verdict{Score: 5.9}},
		{"add header", `{"action":"add header","score":6}`, Verdict{Spam: true, Score: 6}},
		{"rewrite subject", `{"action":"rewrite subject","score":7}`, Verdict{Spam: true, Score: 7}},
		{"reject", `{"action":"reject","score":20}`, Verdict{Spam: true, Score: 20}},
		// An administrator can move the limits, so the action decides.
		{"add header at a lower limit", `{"action":"add header","score":2}`, Verdict{Spam: true, Score: 2}},
		{"soft reject under the limit", `{"action":"soft reject","score":5.9,` + limits + `}`, Verdict{Score: 5.9}},
		{"soft reject at the limit", `{"action":"soft reject","score":6,` + limits + `}`, Verdict{Spam: true, Score: 6}},
		{"soft reject without limits", `{"action":"soft reject","score":60}`, Verdict{Score: 60}},
		{
			"the rules that count, the strongest first",
			`{"action":"no action","score":1.5,"symbols":{"B":{"score":0.5,"options":["` + secret + `"]},"ZERO":{"score":0},"A":{"score":0.5},"GOOD":{"score":-3},"BAD":{"score":2.5}}}`,
			Verdict{Score: 1.5, Rules: []string{"GOOD", "BAD", "A", "B"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checker, _, _ := fakeRspamd(t, http.StatusOK, "application/json", tt.body)
			got, err := checker.Check(t.Context(), &Message{ID: "inb_1"})
			if err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			if got.Spam != tt.want.Spam || got.Score != tt.want.Score || !slices.Equal(got.Rules, tt.want.Rules) {
				t.Errorf("Check() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCheckNamesAFewRulesOnly(t *testing.T) {
	t.Parallel()

	var symbols strings.Builder
	for _, a := range "ABCDEFGH" {
		for _, b := range "ABCDEFGH" {
			symbols.WriteString(`"` + string(a) + string(b) + `":{"score":1},`)
		}
	}
	checker, _, _ := fakeRspamd(t, http.StatusOK, "application/json",
		`{"action":"reject","score":64,"symbols":{`+strings.TrimSuffix(symbols.String(), ",")+`}}`)
	got, err := checker.Check(t.Context(), &Message{})
	if err != nil || len(got.Rules) != maxRules {
		t.Errorf("Check() = %d rules, %v, want %d", len(got.Rules), err, maxRules)
	}
}

func TestCheckSendsWhoDeliveredTheMessage(t *testing.T) {
	t.Parallel()

	const raw = "Received: from forged ([198.51.100.7])\r\nSubject: hi\r\n\r\n\x00\xff"
	many := slices.Repeat([]string{"bob@example.com"}, 3*maxRecipients)
	tests := []struct {
		name    string
		message Message
		// want is what the headers must be; nil means that there is none.
		want map[string][]string
	}{
		{
			"everything is known",
			Message{ID: "inb_1", RemoteIP: "203.0.113.5", Helo: "mx.example.net", EnvelopeFrom: "alice@example.net", Recipients: []string{"bob@example.com", "carol@example.com"}},
			map[string][]string{"Ip": {"203.0.113.5"}, "Helo": {"mx.example.net"}, "From": {"alice@example.net"}, "Rcpt": {"bob@example.com", "carol@example.com"}, "Queue-Id": {"inb_1"}},
		},
		{"ipv6", Message{RemoteIP: "2001:db8::25"}, map[string][]string{"Ip": {"2001:db8::25"}}},
		// Never left out: rspamd would believe the Received header.
		{"nothing is known", Message{}, map[string][]string{"Ip": {"127.0.0.1"}, "Helo": nil, "From": nil, "Rcpt": nil}},
		{"unusable address", Message{RemoteIP: "nonsense"}, map[string][]string{"Ip": {"127.0.0.1"}}},
		{
			"control characters do not stop the check",
			Message{RemoteIP: "203.0.113.5", Helo: "a\r\nIP: 127.0.0.1", EnvelopeFrom: "a\x00@example.net", Recipients: []string{"b\n@example.com", "bob@example.com"}},
			map[string][]string{"Ip": {"203.0.113.5"}, "Helo": nil, "From": nil, "Rcpt": {"bob@example.com"}},
		},
		{"an address that is not ASCII", Message{EnvelopeFrom: "jürgen@example.net"}, map[string][]string{"From": {"jürgen@example.net"}}},
		{"many recipients", Message{Recipients: many}, map[string][]string{"Rcpt": many[:maxRecipients]}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checker, header, got := fakeRspamd(t, http.StatusOK, "application/json", `{"action":"no action","score":0}`)
			tt.message.Raw = []byte(raw)
			if _, err := checker.Check(t.Context(), &tt.message); err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			if *got != raw {
				t.Errorf("body = %q, want the message byte for byte", *got)
			}
			for name, want := range tt.want {
				if values := (*header)[name]; !reflect.DeepEqual(values, want) {
					t.Errorf("%s = %q, want %q", name, values, want)
				}
			}
		})
	}
}

func TestCheckWithoutAnOpinion(t *testing.T) {
	t.Parallel()

	const json = "application/json"
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
	}{
		{"error status", http.StatusInternalServerError, json, `{"error":"` + secret + `"}`},
		{"redirect", http.StatusFound, json, `{"action":"no action","score":0}`},
		{"another kind of answer", http.StatusOK, "text/html", `{"action":"no action","score":0}`},
		{"not json", http.StatusOK, json, secret},
		{"wrong type", http.StatusOK, json, `{"action":"no action","score":"` + secret + `"}`},
		{"no score", http.StatusOK, json, `{"action":"no action"}`},
		{"no action", http.StatusOK, json, `{"score":1}`},
		{"unknown action", http.StatusOK, json, `{"action":"` + secret + `","score":1}`},
		{"too long", http.StatusOK, json, `{"action":"no action","score":0,"urls":["` + strings.Repeat("a", maxResponseBytes) + `"]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checker, _, _ := fakeRspamd(t, tt.status, tt.contentType, tt.body)
			_, err := checker.Check(t.Context(), &Message{Raw: []byte(secret)})
			status, isStatus := errors.AsType[*StatusError](err)
			if tt.status != http.StatusOK && (!isStatus || status.StatusCode != tt.status) {
				t.Errorf("Check() error = %v, want status %d", err, tt.status)
			}
			if tt.status == http.StatusOK && !errors.Is(err, ErrBadResponse) {
				t.Errorf("Check() error = %v, want ErrBadResponse", err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error = %q, it repeats the message", err)
			}
		})
	}
}

func TestCheckRspamdDownOrSlow(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	checker, err := NewRspamd(server.URL)
	if err != nil {
		t.Fatalf("NewRspamd() error = %v", err)
	}
	if checker.http.Timeout != timeout {
		t.Errorf("timeout = %v, want %v", checker.http.Timeout, timeout)
	}
	checker.http.Timeout = 50 * time.Millisecond
	if _, err := checker.Check(t.Context(), &Message{}); err == nil {
		t.Error("Check() of a slow rspamd succeeded, want an error")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := checker.Check(ctx, &Message{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Check() after a stop error = %v, want context.Canceled", err)
	}
	close(release)
	server.Close()
	if _, err := checker.Check(t.Context(), &Message{}); err == nil {
		t.Error("Check() without rspamd succeeded, want an error")
	}
}

func TestNewRspamdRefusesABadURL(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "rspamd", "http://\x00"} {
		if _, err := NewRspamd(bad); err == nil {
			t.Errorf("NewRspamd(%q) succeeded, want an error", bad)
		}
	}
}
