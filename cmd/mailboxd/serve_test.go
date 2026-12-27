package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"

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
	certFile, keyFile := testCertificate(t)
	return map[string]string{
		"IMAP_LISTEN_ADDR":       freeAddr(t),
		"IMAP_TLS_CERT_FILE":     certFile,
		"IMAP_TLS_KEY_FILE":      keyFile,
		"DATABASE_URL":           databaseURL,
		"WEBHOOK_LISTEN_ADDR":    freeAddr(t),
		"BUNMAIL_WEBHOOK_SECRET": testWebhookSecret,
		"BUNMAIL_URL":            bunMailURL,
		"BUNMAIL_API_KEY":        "test-bunmail-key-not-a-real-one-0000000",
		"BLOB_DIR":               t.TempDir(),
	}
}

// testCertificate writes the certificate of httptest, for 127.0.0.1, to files.
func testCertificate(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	pair := server.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for file, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: pair.Certificate[0]},
		keyFile:  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}
	return certFile, keyFile
}

const testWebhookSecret = "test-webhook-secret-not-a-real-one-0000"

func lookupIn(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
}

// From a missed message and from a signed webhook to rows in the INBOX, a key
// that still has to be revoked, a login of a mail app, then a clean stop.
func TestServeStoresMail(t *testing.T) {
	t.Parallel()

	keys, _ := startKeysAPI(t)
	keys.working["bm_live_old"] = "of a deleted user"
	bunMail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/api-keys") {
			keys.ServeHTTP(w, r)
			return
		}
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
		WITH u AS (INSERT INTO users (address) VALUES ('alice@example.com') RETURNING id)
		INSERT INTO mailboxes (user_id, name, uid_validity) SELECT id, 'INBOX', 1 FROM u`
	if _, err := conn.Exec(t.Context(), insert); err != nil {
		t.Fatalf("add user: %v", err)
	}
	if _, err := conn.Exec(t.Context(), "INSERT INTO sending_keys (bunmail_key_id) VALUES ('key_old')"); err != nil {
		t.Fatalf("add key: %v", err)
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

	eventually(t, "the old key to be revoked", func() bool { return len(keys.keys()) == 0 })

	var password bytes.Buffer
	if code := run(t.Context(), []string{"app-password", "add", "alice@example.com", "phone"}, lookupIn(env), &password, &password); code != 0 {
		t.Fatalf("app-password add = %d: %s", code, password.String())
	}
	secret := regexp.MustCompile(`[a-z0-9]{4}(-[a-z0-9]{4})+`).FindString(password.String())
	if strings.Contains(logs.String(), "bm_live_") {
		t.Error("the log holds a sending key")
	}
	client, err := imapclient.DialTLS(env["IMAP_LISTEN_ADDR"], &imapclient.Options{TLSConfig: &tls.Config{InsecureSkipVerify: true}})
	if err != nil {
		t.Fatalf("connect over IMAP: %v", err)
	}
	defer client.Close()
	if err := client.Login("alice@example.com", secret).Wait(); err != nil {
		t.Fatalf("log in over IMAP: %v", err)
	}

	stop()
	select {
	case <-client.Closed():
	case <-time.After(10 * time.Second):
		t.Error("the mail app is still connected after the stop")
	}
	select {
	case code := <-exit:
		_, afterSession, _ := strings.Cut(logs.String(), `"msg":"imap session closed"`)
		if code != 0 || !strings.Contains(afterSession, `"msg":"mailboxd stopped"`) {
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
		{"webhook port is taken", "WEBHOOK_LISTEN_ADDR", taken.Addr().String(), "listen for webhooks"},
		{"IMAP port is taken", "IMAP_LISTEN_ADDR", taken.Addr().String(), "listen for IMAP"},
		{"no certificate", "IMAP_TLS_CERT_FILE", "/does/not/exist.pem", "load the IMAP certificate"},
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
