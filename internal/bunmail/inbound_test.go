package bunmail

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestReceived(t *testing.T) {
	t.Parallel()

	var got url.Values
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/inbound" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		got = r.URL.Query()
		next := `"inb_2"`
		if got.Has("after") {
			next = "null"
		}
		answer(http.StatusOK, "application/json", `{"success":true,"data":[
			{"id":"inb_1","text":"private","envelopeRecipients":["alice@example.com"],"receivedAt":"2026-12-24T13:37:00.123Z"},
			{"id":"inb_2","text":null,"envelopeRecipients":[],"receivedAt":"2026-12-24T13:38:00.000Z"}],
			"pagination":{"limit":2,"nextAfter":`+next+`}}`)(w, r)
	})

	// Another time zone and more digits than BunMail takes.
	since := time.Date(2026, 12, 24, 14, 0, 0, 123999999, time.FixedZone("CET", 3600))
	page, err := client.ReceivedSince(t.Context(), since, 2)
	if err != nil {
		t.Fatalf("ReceivedSince() error = %v", err)
	}
	if got.Encode() != "limit=2&since=2026-12-24T13%3A00%3A00.123Z" {
		t.Errorf("query = %s", got.Encode())
	}
	if page.Next != "inb_2" || len(page.Messages) != 2 || page.Messages[0].EnvelopeRecipients[0] != "alice@example.com" ||
		!page.Messages[1].ReceivedAt.Equal(time.Date(2026, 12, 24, 13, 38, 0, 0, time.UTC)) {
		t.Errorf("ReceivedSince() = %+v", page)
	}

	page, err = client.ReceivedAfter(t.Context(), "inb_0", 100)
	if err != nil || page.Next != "" || len(page.Messages) != 2 {
		t.Errorf("ReceivedAfter() = %+v, %v, want the last page", page, err)
	}
	if got.Encode() != "after=inb_0&limit=100" {
		t.Errorf("query = %s", got.Encode())
	}
}

func TestReceivedRefusesABadList(t *testing.T) {
	t.Parallel()

	const good = `{"id":"inb_1","receivedAt":"2026-12-24T13:37:00.000Z"}`
	tests := []struct{ name, data, pagination string }{
		{"bunmail without the cursor", good, `{"page":1,"limit":10,"total":500}`},
		{"cursor is not the last message", good, `{"nextAfter":"inb_9"}`},
		{"cursor on an empty page", "", `{"nextAfter":"inb_1"}`},
		{"cursor is not text", good, `{"nextAfter":7}`},
		{"the same page for ever", `{"id":"inb_0","receivedAt":"2026-12-24T13:37:00.000Z"}`, `{"nextAfter":"inb_0"}`},
		{"message without an id", `{"receivedAt":"2026-12-24T13:37:00.000Z"}`, `{"nextAfter":null}`},
		{"message without a time", `{"id":"inb_1"}`, `{"nextAfter":null}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(t, answer(http.StatusOK, "application/json",
				`{"success":true,"data":[`+tt.data+`],"pagination":`+tt.pagination+`}`))
			if page, err := client.ReceivedAfter(t.Context(), "inb_0", 10); !errors.Is(err, ErrBadResponse) || len(page.Messages) != 0 {
				t.Errorf("ReceivedAfter() = %+v, %v, want ErrBadResponse", page, err)
			}
		})
	}

	client := newTestClient(t, func(http.ResponseWriter, *http.Request) { t.Error("request with a malformed id") })
	if _, err := client.ReceivedAfter(t.Context(), "../api-keys", 10); !errors.Is(err, ErrInvalidID) {
		t.Errorf("ReceivedAfter() with a malformed id error = %v", err)
	}
}

// A body of any size does not keep the recipients from being read.
func TestMessageWithAHugeBody(t *testing.T) {
	t.Parallel()

	const size = 40 << 20
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"success":true,"data":{"id":"inb_1","envelopeRecipients":["alice@example.com"],"text":"`)
		chunk := strings.Repeat(`\u0001\"\\`, 1<<10)
		for sent := 0; sent < size; sent += len(chunk) {
			io.WriteString(w, chunk)
		}
		io.WriteString(w, `","receivedAt":"2026-12-24T13:37:00.000Z"}}`)
	})
	client.maxJSONBytes = 64 << 10
	message, err := client.Message(t.Context(), "inb_1")
	if err != nil || message.EnvelopeRecipients[0] != "alice@example.com" || message.ReceivedAt.IsZero() {
		t.Errorf("Message() = %+v, %v", message, err)
	}
}

func TestShortStrings(t *testing.T) {
	t.Parallel()

	fill := strings.Repeat("a", maxStringLength-1)
	tests := []struct{ name, in, want string }{
		{"nothing to cut", `{"a":"b\"c\\","d":[1,"\u00e9é"]}`, `{"a":"b\"c\\","d":[1,"\u00e9é"]}`},
		{"exactly the limit", `["` + fill + `b"]`, `["` + fill + `b"]`},
		{"over the limit", `["` + fill + `bcd","e"]`, `["` + fill + `b","e"]`},
		{"escaped quote kept whole", `["` + fill + `\"x"]`, `["` + fill + `\""]`},
		{"escaped quote dropped whole", `["` + fill + `b\"x","e"]`, `["` + fill + `b","e"]`},
		{"escaped backslash before the end", `["` + fill + `bc\\","e"]`, `["` + fill + `b","e"]`},
		{"unicode escape kept whole", `["` + fill + `\u0022x"]`, `["` + fill + `\u0022"]`},
		{"unicode escape dropped whole", `["` + fill + `b\u0022x","e"]`, `["` + fill + `b","e"]`},
		{"key", `{"` + fill + `bcd":1}`, `{"` + fill + `b":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for name, source := range map[string]io.Reader{
				"at once":        strings.NewReader(tt.in),
				"byte by byte":   iotest.OneByteReader(strings.NewReader(tt.in)),
				"end with bytes": iotest.DataErrReader(strings.NewReader(tt.in)),
			} {
				got, err := io.ReadAll(&shortStrings{source: source})
				if err != nil || string(got) != tt.want {
					t.Errorf("%s: %d bytes, %v, want %d bytes", name, len(got), err, len(tt.want))
				}
				if !json.Valid(got) {
					t.Errorf("%s: not valid json", name)
				}
			}
		})
	}

	broken := errors.New("connection lost")
	if _, err := io.ReadAll(&shortStrings{source: io.MultiReader(strings.NewReader(`{"a":"b`), iotest.ErrReader(broken))}); !errors.Is(err, broken) {
		t.Errorf("error = %v, want the one of the source", err)
	}
}
