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
	"fmt"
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
	"sync/atomic"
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

// The management API in the running service: off without its secret, the same
// accounts as the commands, and no request that holds up a stop.
func TestServeManagementAPI(t *testing.T) {
	t.Parallel()

	const secret = "test-management-secret-not-a-real-one"
	keys, _ := startKeysAPI(t)
	hang := make(chan struct{})
	var hanging atomic.Bool
	bunMail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/api-keys") {
			if hanging.Load() {
				<-hang
			}
			keys.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"success":true,"data":[],"pagination":{"nextAfter":null}}`)
	}))
	t.Cleanup(bunMail.Close)
	t.Cleanup(func() { close(hang) })
	env := testEnv(t, dbtest.NewDatabase(t), bunMail.URL)

	start := func() (logs *syncBuffer, stop func(), exit chan int) {
		ctx, stop := context.WithCancel(t.Context())
		t.Cleanup(stop)
		logs, exit = &syncBuffer{}, make(chan int, 1)
		go func() { exit <- run(ctx, nil, lookupIn(env), logs, io.Discard) }()
		eventually(t, "the start", func() bool { return strings.Contains(logs.String(), `"msg":"mailboxd started"`) })
		return logs, stop, exit
	}
	wait := func(exit chan int, logs *syncBuffer) {
		t.Helper()
		select {
		case code := <-exit:
			if code != 0 {
				t.Errorf("run() = %d, log: %s", code, logs)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("run() did not return after the stop")
		}
	}
	call := func(method, path, body string) (status int, answer string, err error) {
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+env["WEBHOOK_LISTEN_ADDR"]+path, strings.NewReader(body))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data), err
	}

	logs, stop, exit := start()
	if status, answer, err := call("GET", "/api/v1/users", ""); err != nil || status != http.StatusNotFound {
		t.Errorf("without a secret = %d %s, %v, want 404", status, answer, err)
	}
	if !strings.Contains(logs.String(), `"management_api":false`) {
		t.Errorf("log = %s", logs)
	}
	stop()
	wait(exit, logs)

	env["MANAGEMENT_API_SECRET"] = secret
	logs, stop, exit = start()
	if !strings.Contains(logs.String(), `"management_api":true`) || strings.Contains(logs.String(), secret) {
		t.Errorf("log = %s", logs)
	}
	if status, answer, err := call("POST", "/api/v1/users", `{"address":"alice@example.com"}`); err != nil || status != http.StatusCreated {
		t.Fatalf("create a user = %d %s, %v", status, answer, err)
	}
	status, answer, err := call("POST", "/api/v1/users/1/devices", `{"name":"phone"}`)
	if err != nil || status != http.StatusCreated || !strings.Contains(answer, `"password":"bm_live_1"`) {
		t.Fatalf("create a device = %d %s, %v", status, answer, err)
	}
	client, err := imapclient.DialTLS(env["IMAP_LISTEN_ADDR"], &imapclient.Options{TLSConfig: &tls.Config{InsecureSkipVerify: true}})
	if err != nil {
		t.Fatalf("connect over IMAP: %v", err)
	}
	defer client.Close()
	if err := client.Login("alice@example.com", regexp.MustCompile(`[a-z0-9]{4}(-[a-z0-9]{4}){4}`).FindString(answer)).Wait(); err != nil {
		t.Errorf("log in with the password of the answer: %v", err)
	}
	var out bytes.Buffer
	if code := run(t.Context(), []string{"app-password", "list", "alice@example.com"}, lookupIn(env), &out, &out); code != 0 || !strings.Contains(out.String(), "phone") {
		t.Errorf("app-password list = %d: %s", code, &out)
	}
	keys.setDown(true)
	if status, answer, err := call("POST", "/api/v1/users/1/devices", `{"name":"laptop"}`); err != nil || status != http.StatusBadGateway {
		t.Errorf("create a device while BunMail is down = %d %s, %v", status, answer, err)
	}
	keys.setDown(false)

	// A request that waits for BunMail is under way when the service stops.
	hanging.Store(true)
	answered := make(chan string, 1)
	go func() {
		status, answer, err := call("POST", "/api/v1/users/1/disable", "")
		answered <- fmt.Sprint(status, answer, err)
	}()
	// The rows change first, and then it asks BunMail.
	eventually(t, "the user to be disabled", func() bool {
		var out bytes.Buffer
		run(t.Context(), []string{"user", "list"}, lookupIn(env), &out, &out)
		return strings.Contains(out.String(), "disabled")
	})
	stopped := time.Now()
	stop()
	wait(exit, logs)
	if took := time.Since(stopped); took > shutdownTimeout {
		t.Errorf("the stop took %v", took)
	}
	if got := <-answered; !strings.Contains(got, `"sendingKeyPending":true`) {
		t.Errorf("answer during the stop = %s", got)
	}
	if text := logs.String(); strings.Contains(text, "bm_live_") || strings.Contains(text, "alice@") || strings.Contains(text, secret) {
		t.Error("the log holds a secret or an address")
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
