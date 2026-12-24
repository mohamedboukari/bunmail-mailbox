package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/db"
	"github.com/mohamedboukari/bunmail-mailbox/internal/db/dbtest"
	"github.com/mohamedboukari/bunmail-mailbox/migrations"
)

// syncBuffer is a log the test reads while the service writes it.
type syncBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.String()
}

// eventually waits for condition, for at most ten seconds.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for range 500 {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// testEnv is a complete environment around a real database.
func testEnv(t *testing.T, databaseURL, bunMailURL string) map[string]string {
	t.Helper()
	return map[string]string{
		"IMAP_TLS_CERT_FILE":     "/certs/fullchain.pem",
		"IMAP_TLS_KEY_FILE":      "/certs/privkey.pem",
		"DATABASE_URL":           databaseURL,
		"WEBHOOK_LISTEN_ADDR":    freeAddr(t),
		"BUNMAIL_WEBHOOK_SECRET": testWebhookSecret,
		"BUNMAIL_URL":            bunMailURL,
		"BUNMAIL_API_KEY":        "test-bunmail-key-not-a-real-one-0000000",
		"BLOB_DIR":               t.TempDir(),
	}
}

const testWebhookSecret = "test-webhook-secret-not-a-real-one-0000"

func lookupIn(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
}

// From a missed message and from a signed webhook to rows in the INBOX, then a
// clean stop.
func TestServeStoresMail(t *testing.T) {
	t.Parallel()

	bunMail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/raw") {
			w.Header().Set("Content-Type", "message/rfc822")
			io.WriteString(w, "Subject: hi\r\n\r\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/inbound" {
			received := time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
			io.WriteString(w, `{"success":true,"data":[{"id":"inb_missed","envelopeRecipients":["alice@example.com"],"receivedAt":"`+received+`"}],"pagination":{"nextAfter":null}}`)
			return
		}
		io.WriteString(w, `{"success":true,"data":{"id":"inb_1","envelopeRecipients":["alice@example.com"],"receivedAt":"2026-12-24T13:37:00.000Z"}}`)
	}))
	t.Cleanup(bunMail.Close)
	databaseURL := dbtest.NewDatabase(t)
	env := testEnv(t, databaseURL, bunMail.URL)

	conn, err := db.Open(t.Context(), databaseURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(conn.Close)
	if err := db.Migrate(t.Context(), conn, migrations.Files, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	const insert = `
		WITH u AS (INSERT INTO users (address, password_hash) VALUES ('alice@example.com', 'hash') RETURNING id)
		INSERT INTO mailboxes (user_id, name, uid_validity) SELECT id, 'INBOX', 1 FROM u`
	if _, err := conn.Exec(t.Context(), insert); err != nil {
		t.Fatalf("add user: %v", err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	logs := &syncBuffer{}
	exit := make(chan int, 1)
	go func() { exit <- run(ctx, nil, lookupIn(env), logs, io.Discard) }()
	started := regexp.MustCompile(`"msg":"mailboxd started".*"webhook_addr":"([^"]+)"`)
	eventually(t, "the start", func() bool { return started.MatchString(logs.String()) })
	url := "http://" + started.FindStringSubmatch(logs.String())[1] + webhookPath

	body := `{"event":"email.received","data":{"inboundEmailId":"inb_1"}}`
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(testWebhookSecret))
	mac.Write([]byte(timestamp + "." + body))
	post := func(signature string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("X-BunMail-Timestamp", timestamp)
		req.Header.Set("X-BunMail-Signature", signature)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post webhook: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := post(strings.Repeat("0", 64)); got != http.StatusUnauthorized {
		t.Errorf("forged webhook = %d, want 401", got)
	}
	if got := post(hex.EncodeToString(mac.Sum(nil))); got != http.StatusAccepted {
		t.Fatalf("webhook = %d, want 202", got)
	}
	for _, id := range []string{"inb_missed", "inb_1"} {
		eventually(t, id, func() bool {
			var n int
			if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM messages WHERE bunmail_inbound_id = $1", id).Scan(&n); err != nil {
				t.Fatalf("count messages: %v", err)
			}
			return n == 1
		})
	}

	stop()
	select {
	case code := <-exit:
		if code != 0 || !strings.Contains(logs.String(), `"msg":"mailboxd stopped"`) {
			t.Errorf("run() = %d, want a clean stop; log: %s", code, logs)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run() did not return after the stop")
	}
}

// freeAddr returns a localhost address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

func TestServeRefusesToStart(t *testing.T) {
	t.Parallel()

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { taken.Close() })
	databaseURL := dbtest.NewDatabase(t)

	tests := []struct{ name, key, value, want string }{
		{"port is taken", "WEBHOOK_LISTEN_ADDR", taken.Addr().String(), "listen for webhooks"},
		{"blob directory cannot be made", "BLOB_DIR", "/dev/null/blobs", "blob directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := testEnv(t, databaseURL, "http://127.0.0.1:1")
			env[tt.key] = tt.value
			var logs bytes.Buffer
			if code := run(t.Context(), nil, lookupIn(env), &logs, io.Discard); code != 1 || !strings.Contains(logs.String(), tt.want) {
				t.Errorf("run() = %d, log %s, want 1 and %q", code, logs.String(), tt.want)
			}
		})
	}
}
