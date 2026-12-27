package management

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
	"sync"
	"testing"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

// fakeUsers remembers the calls and gives every one the same result.
type fakeUsers struct {
	mutex sync.Mutex
	calls []string
	err   error
	// wait is how long a call takes, unless its context ends first.
	wait time.Duration
	// empty is set for a service without users and devices.
	empty bool
}

var (
	created = time.Date(2026, 12, 27, 15, 4, 5, 0, time.FixedZone("CET", 3600))
	alice   = users.User{ID: 7, Address: "alice@example.com", CreatedAt: created}
	phone   = users.AppPassword{ID: 9, Name: "phone", Label: "a1b2", CreatedAt: created, CanSend: true}
)

func (f *fakeUsers) call(ctx context.Context, format string, args ...any) error {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	select {
	case <-time.After(f.wait):
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeUsers) List(ctx context.Context) ([]users.User, error) {
	if f.empty {
		return nil, nil
	}
	disabled := users.User{ID: 8, Address: "bob@example.com", Disabled: true, CreatedAt: created}
	return []users.User{alice, disabled}, f.call(ctx, "list")
}

func (f *fakeUsers) Create(ctx context.Context, address string) (users.User, error) {
	return alice, f.call(ctx, "create %s", address)
}

func (f *fakeUsers) DisableID(ctx context.Context, userID int64) (users.User, error) {
	return alice, f.call(ctx, "disable %d", userID)
}

func (f *fakeUsers) EnableID(ctx context.Context, userID int64) (users.User, error) {
	return alice, f.call(ctx, "enable %d", userID)
}

func (f *fakeUsers) DeleteID(ctx context.Context, userID int64, address string) error {
	return f.call(ctx, "delete %d %s", userID, address)
}

func (f *fakeUsers) Devices(ctx context.Context, userID int64) ([]users.AppPassword, error) {
	if f.empty {
		return nil, nil
	}
	old := phone
	old.CanSend, old.LastUsedAt, old.RevokedAt = false, &created, &created
	return []users.AppPassword{phone, old}, f.call(ctx, "devices %d", userID)
}

func (f *fakeUsers) AddDevice(ctx context.Context, userID int64, name string) (users.Credentials, error) {
	return users.Credentials{Device: phone, Address: alice.Address, AppPassword: "private-imap", SendingKey: "private-smtp"}, f.call(ctx, "add device %d %s", userID, name)
}

func (f *fakeUsers) RevokeDevice(ctx context.Context, userID, deviceID int64) (users.User, error) {
	return alice, f.call(ctx, "revoke %d %d", userID, deviceID)
}

func (f *fakeUsers) RenewDevice(ctx context.Context, userID, deviceID int64) (users.Credentials, error) {
	return users.Credentials{Device: phone, Address: alice.Address, SendingKey: "private-smtp"}, f.call(ctx, "renew %d %d", userID, deviceID)
}

// logBuffer is a log that the handler and the test use at the same time.
type logBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.Write(p)
}

// take returns the log and empties it.
func (b *logBuffer) take() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	defer b.buffer.Reset()
	return b.buffer.String()
}

// startAPI serves the API with the limits of the real listener, but shorter.
func startAPI(t *testing.T, service Users) (url string, logs *logBuffer) {
	t.Helper()
	logs = &logBuffer{}
	server := httptest.NewUnstartedServer(NewHandler(testSecret, service, slog.New(slog.NewJSONHandler(logs, nil))))
	server.Config.ReadTimeout = 200 * time.Millisecond
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()
	t.Cleanup(server.Close)
	return server.URL, logs
}

// send makes one request, given as "METHOD /path".
func send(t *testing.T, url, request, authorization, body string) (resp *http.Response, answer string) {
	t.Helper()
	method, path, _ := strings.Cut(request, " ")
	req, err := http.NewRequestWithContext(t.Context(), method, url+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", request, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s: read the answer: %v", request, err)
	}
	return resp, string(data)
}

func TestRequests(t *testing.T) {
	t.Parallel()

	const (
		at       = `"2026-12-27T14:04:05Z"`
		aliceRow = `{"id":7,"address":"alice@example.com","status":"active","createdAt":` + at + `}`
		phoneRow = `{"id":9,"name":"phone","label":"a1b2","createdAt":` + at + `,"lastUsedAt":null,"revokedAt":null,"canSend":true}`
		smtp     = `{"userName":"apikey","password":"private-smtp"}`
		key      = "/api/v1/users/7/devices/9/sending-key"
	)
	tests := []struct {
		request, body string
		call          string
		status        int
		data          string
		// log is the message of the line about a change, empty when nothing
		// changes.
		log string
		// pending is set for what may leave a sending key.
		pending bool
	}{
		{"GET /api/v1/users", "", "list", 200, `[` + aliceRow + `,{"id":8,"address":"bob@example.com","status":"disabled","createdAt":` + at + `}]`, "", false},
		{"POST /api/v1/users", `{"address":"Alice@example.com"}`, "create Alice@example.com", 201, aliceRow, "user created", false},
		{"POST /api/v1/users/7/disable", "", "disable 7", 200, `{"sendingKeyPending":false}`, "user disabled", true},
		{"POST /api/v1/users/7/enable", "", "enable 7", 200, `{"sendingKeyPending":false}`, "user enabled", false},
		{"DELETE /api/v1/users/7", `{"address":"alice@example.com"}`, "delete 7 alice@example.com", 200, `{"sendingKeyPending":false}`, "user deleted", true},
		{"GET /api/v1/users/7/devices", "", "devices 7", 200, `[` + phoneRow + `,{"id":9,"name":"phone","label":"a1b2","createdAt":` + at + `,"lastUsedAt":` + at + `,"revokedAt":` + at + `,"canSend":false}]`, "", false},
		{"POST /api/v1/users/7/devices", `{"name":"phone"}`, "add device 7 phone", 201, `{"device":` + phoneRow + `,"imap":{"userName":"alice@example.com","password":"private-imap"},"smtp":` + smtp + `}`, "device created", false},
		{"DELETE /api/v1/users/7/devices/9", "", "revoke 7 9", 200, `{"sendingKeyPending":false}`, "device revoked", true},
		{"POST " + key, "", "renew 7 9", 200, `{"smtp":` + smtp + `,"sendingKeyPending":false}`, "sending key renewed", true},
	}
	for _, tt := range tests {
		t.Run(tt.request, func(t *testing.T) {
			t.Parallel()

			service := &fakeUsers{}
			url, logs := startAPI(t, service)
			resp, answer := send(t, url, tt.request, rightAuth, tt.body)
			if want := `{"success":true,"data":` + tt.data + `}`; resp.StatusCode != tt.status || answer != want {
				t.Errorf("answer %d %s\nwant %d %s", resp.StatusCode, answer, tt.status, want)
			}
			if len(service.calls) != 1 || service.calls[0] != tt.call {
				t.Errorf("calls = %q, want %q", service.calls, tt.call)
			}
			if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Content-Type") != "application/json" {
				t.Errorf("headers = %v", resp.Header)
			}
			text := logs.take()
			if tt.log == "" {
				if text != "" {
					t.Errorf("log = %s, want nothing for a read", text)
				}
			} else if strings.Count(text, "\n") != 1 || !strings.Contains(text, `"msg":"`+tt.log+`"`) || !strings.Contains(text, `"user_id":7,"address":"a***@example.com"`) {
				t.Errorf("log = %s, want one line %q", text, tt.log)
			}

			// The change is made, and only the key is left to do.
			service.err = fmt.Errorf("x: %w: %w", users.ErrKeyStillWorks, errors.New("BunMail is down"))
			resp, pendingAnswer := send(t, url, tt.request, rightAuth, tt.body)
			pendingLog := logs.take()
			if tt.pending {
				if want := strings.Replace(answer, `Pending":false`, `Pending":true`, 1); resp.StatusCode != tt.status || pendingAnswer != want || !strings.Contains(pendingLog, `"sending_key_pending":true`) {
					t.Errorf("with a key left: %d %s, log %s", resp.StatusCode, pendingAnswer, pendingLog)
				}
			} else if resp.StatusCode != http.StatusInternalServerError {
				t.Errorf("unexpected failure = %d", resp.StatusCode)
			}

			// Anything unexpected is not explained to the caller.
			service.err = errors.New("relation users does not exist")
			resp, answer = send(t, url, tt.request, rightAuth, tt.body)
			failLog := logs.take()
			if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(answer, `"code":"INTERNAL_ERROR"`) || strings.Contains(answer, "relation") || strings.Contains(answer, "private") {
				t.Errorf("failure = %d %s", resp.StatusCode, answer)
			}
			if !strings.Contains(failLog, `"level":"ERROR"`) || !strings.Contains(failLog, "relation users") {
				t.Errorf("log of the failure = %s", failLog)
			}
			for _, secret := range []string{"private", testSecret, "alice@", "Alice@"} {
				if strings.Contains(text+pendingLog+failLog, secret) {
					t.Errorf("the log holds %q", secret)
				}
			}
		})
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()

	service := &fakeUsers{}
	url, logs := startAPI(t, service)
	const (
		noUser   = `{"success":false,"error":"no such user","code":"USER_NOT_FOUND"}`
		noDevice = `{"success":false,"error":"no such app password","code":"DEVICE_NOT_FOUND"}`
		badBody  = `{"success":false,"error":"the body is not the expected JSON","code":"INVALID_BODY"}`
	)
	tests := []struct {
		request, body string
		err           error
		status        int
		answer        string
	}{
		{"POST /api/v1/users", `{"address":"x"}`, users.ErrBadAddress, 400, `{"success":false,"error":"not a usable email address","code":"INVALID_ADDRESS"}`},
		{"POST /api/v1/users", `{"address":"x"}`, users.ErrUserExists, 409, `{"success":false,"error":"user already exists","code":"USER_EXISTS"}`},
		{"POST /api/v1/users/7/disable", "", users.ErrNoUser, 404, noUser},
		{"DELETE /api/v1/users/7", `{"address":"x"}`, users.ErrNotConfirmed, 400, `{"success":false,"error":"the address does not belong to this user","code":"NOT_CONFIRMED"}`},
		{"POST /api/v1/users/7/devices", `{"name":"x"}`, users.ErrBadName, 400, `{"success":false,"error":"name must be 1 to 64 printable characters","code":"INVALID_NAME"}`},
		{"POST /api/v1/users/7/devices", `{"name":"x"}`, users.ErrNameTaken, 409, `{"success":false,"error":"an app password with this name already exists","code":"DEVICE_NAME_TAKEN"}`},
		{"POST /api/v1/users/7/devices", `{"name":"x"}`, users.ErrUserDisabled, 409, `{"success":false,"error":"the user is disabled","code":"USER_DISABLED"}`},
		{"POST /api/v1/users/7/devices", `{"name":"x"}`, users.ErrNoSendingKey, 502, `{"success":false,"error":"BunMail did not create a sending key","code":"BUNMAIL_UNAVAILABLE"}`},
		{"DELETE /api/v1/users/7/devices/9", "", users.ErrNoAppPassword, 404, noDevice},

		// These never reach the service.
		{"POST /api/v1/users", ``, nil, 400, badBody},
		{"POST /api/v1/users", `{"address":"eve@example.com"`, nil, 400, badBody},
		{"POST /api/v1/users", `{"address":["eve@example.com"]}`, nil, 400, badBody},
		{"POST /api/v1/users", `{"address":"a"} {"address":"b"}`, nil, 400, badBody},
		{"DELETE /api/v1/users/7", ``, nil, 400, badBody},
		{"POST /api/v1/users/7/devices", `[]`, nil, 400, badBody},
		{"POST /api/v1/users", `{"address":"` + strings.Repeat("a", maxBodyBytes) + `"}`, nil, 413, `{"success":false,"error":"the body is too large","code":"BODY_TOO_LARGE"}`},
		{"POST /api/v1/users/0/disable", "", nil, 404, noUser},
		{"POST /api/v1/users/-7/enable", "", nil, 404, noUser},
		{"DELETE /api/v1/users/alice@example.com", `{"address":"alice@example.com"}`, nil, 404, noUser},
		{"GET /api/v1/users/99999999999999999999/devices", "", nil, 404, noUser},
		{"POST /api/v1/users/x/devices", `{"name":"x"}`, nil, 404, noUser},
		{"DELETE /api/v1/users/x/devices/9", "", nil, 404, noUser},
		{"DELETE /api/v1/users/7/devices/phone", "", nil, 404, noDevice},
		{"POST /api/v1/users/7/devices/0/sending-key", "", nil, 404, noDevice},
		{"GET /api/v1/other", "", nil, 404, "404 page not found\n"},
		{"PUT /api/v1/users", "", nil, 405, "Method Not Allowed\n"},
	}
	for _, tt := range tests {
		service.calls, service.err = nil, nil
		if tt.err != nil {
			service.err = fmt.Errorf("private detail: %w", tt.err)
		}
		resp, answer := send(t, url, tt.request, rightAuth, tt.body)
		if resp.StatusCode != tt.status || answer != tt.answer {
			t.Errorf("%s %.40s: %d %s\nwant %d %s", tt.request, tt.body, resp.StatusCode, answer, tt.status, tt.answer)
		}
		if tt.err == nil && len(service.calls) != 0 {
			t.Errorf("%s %.40s: calls = %q", tt.request, tt.body, service.calls)
		}
		text := logs.take()
		if strings.Contains(answer, `"code"`) && (strings.Count(text, "\n") != 1 || !strings.Contains(text, `"level":"WARN"`)) {
			t.Errorf("%s: log = %s, want one warning", tt.request, text)
		}
		if strings.Contains(text, "eve@") || strings.Contains(text, "alice@") {
			t.Errorf("%s: the log holds an address: %s", tt.request, text)
		}
	}
}

func TestEmptyLists(t *testing.T) {
	t.Parallel()

	url, _ := startAPI(t, &fakeUsers{empty: true})
	for _, request := range []string{"GET /api/v1/users", "GET /api/v1/users/7/devices"} {
		if resp, answer := send(t, url, request, rightAuth, ""); resp.StatusCode != http.StatusOK || answer != `{"success":true,"data":[]}` {
			t.Errorf("%s = %d %s, want an empty list and not null", request, resp.StatusCode, answer)
		}
	}
}

// Without the secret nothing happens, and nothing is told.
func TestSecretComesFirst(t *testing.T) {
	t.Parallel()

	service := &fakeUsers{}
	url, logs := startAPI(t, service)
	const refused = `{"success":false,"error":"the secret is missing or wrong","code":"UNAUTHORIZED"}`
	for i, request := range []string{
		"GET /api/v1/users", "POST /api/v1/users", "POST /api/v1/users/7/disable", "POST /api/v1/users/7/enable", "DELETE /api/v1/users/7",
		"GET /api/v1/users/7/devices", "POST /api/v1/users/7/devices", "DELETE /api/v1/users/7/devices/9", "POST /api/v1/users/7/devices/9/sending-key",
		"GET /api/v1/other",
	} {
		header := ""
		if i%2 == 1 {
			header = "Bearer wrong-secret"
		}
		resp, answer := send(t, url, request, header, `{"address":"eve@example.com"}`)
		if resp.StatusCode != http.StatusUnauthorized || answer != refused || resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d %s", request, resp.StatusCode, answer)
		}
	}
	text := logs.take()
	if strings.Count(text, "\n") != maxWrong || strings.Count(text, `"locked":true`) != 1 || strings.Contains(text, "wrong-secret") || strings.Contains(text, "eve@") {
		t.Errorf("log = %s, want %d lines, and the last with the lock", text, maxWrong)
	}

	// That was the tenth: the right one has to wait now.
	resp, answer := send(t, url, "GET /api/v1/users", rightAuth, "")
	var body struct{ Code string }
	if err := json.Unmarshal([]byte(answer), &body); err != nil || resp.StatusCode != http.StatusTooManyRequests || body.Code != "TOO_MANY_ATTEMPTS" || resp.Header.Get("Retry-After") != "60" {
		t.Errorf("during the lock: %d %s, Retry-After %q", resp.StatusCode, answer, resp.Header.Get("Retry-After"))
	}
	if text := logs.take(); text != "" {
		t.Errorf("log during the lock = %s, want nothing", text)
	}
	if len(service.calls) != 0 {
		t.Errorf("calls = %q", service.calls)
	}
}

// BunMail may take longer than the time limits of the listener.
func TestSlowRequest(t *testing.T) {
	t.Parallel()

	url, logs := startAPI(t, &fakeUsers{wait: 600 * time.Millisecond})
	for _, request := range []string{"POST /api/v1/users/7/disable", "POST /api/v1/users/7/devices"} {
		if resp, answer := send(t, url, request, rightAuth, `{"name":"phone"}`); resp.StatusCode >= 300 {
			t.Errorf("%s: %d %s, log %s", request, resp.StatusCode, answer, logs.take())
		}
	}
}

// A caller that goes away, or a stop of the service, ends the work.
func TestCallerGoesAway(t *testing.T) {
	t.Parallel()

	url, logs := startAPI(t, &fakeUsers{wait: time.Minute})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/api/v1/users/7/disable", http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", rightAuth)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("answer = %d", resp.StatusCode)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if strings.Contains(logs.take(), "context canceled") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the request goes on")
		}
	}
}
