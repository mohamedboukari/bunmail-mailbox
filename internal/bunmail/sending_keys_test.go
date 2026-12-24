package bunmail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// createdKey is BunMail's answer to a new key for alice.
const createdKey = `{"success":true,"data":{"id":"key_1","name":"Mailbox alice","keyPrefix":"bm_live_a1b2",
	"isActive":true,"isAdmin":false,"allowedSenders":["alice@example.com"],"createdByUserId":null,
	"disabledReason":null,"lastUsedAt":null,"createdAt":"2026-12-24T13:37:00.000Z","key":"private-raw-key"}}`

func TestCreateSendingKey(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/api-keys" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request = %s %s (%s)", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		senders, ok := body["allowedSenders"].([]any)
		if len(body) != 2 || body["name"] != "Mailbox alice" || !ok || len(senders) != 1 || senders[0] != "alice@example.com" {
			t.Errorf("body = %v", body)
		}
		answer(http.StatusOK, "application/json", createdKey)(w, r)
	})

	key, secret, err := client.CreateSendingKey(t.Context(), "Mailbox alice", "Alice@Example.com")
	if err != nil {
		t.Fatalf("CreateSendingKey() error = %v", err)
	}
	if key.ID != "key_1" || key.Name != "Mailbox alice" || key.Prefix != "bm_live_a1b2" || !key.Active || !slices.Equal(key.Senders, []string{"alice@example.com"}) {
		t.Errorf("key = %+v", key)
	}
	if secret.Reveal() != "private-raw-key" {
		t.Error("the secret is not the one BunMail returned")
	}
}

// An empty list of senders would let the key send as anyone.
func TestCreateSendingKeyNeedsAnAddress(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("request to %s", r.URL.Path)
	})
	for _, bad := range []string{"", " ", "alice", "@example.com", " alice@example.com", "Alice <alice@example.com>", "a@example.com, b@example.com"} {
		if _, _, err := client.CreateSendingKey(t.Context(), "Mailbox", bad); !errors.Is(err, ErrInvalidSender) {
			t.Errorf("address %q: error = %v, want ErrInvalidSender", bad, err)
		}
	}
}

func TestCreateSendingKeyRevokesAWrongKey(t *testing.T) {
	t.Parallel()

	tests := []struct{ name, old, wrong string }{
		{"may send as anyone", `["alice@example.com"]`, `[]`},
		{"may send as someone else", `["alice@example.com"]`, `["bob@example.com"]`},
		{"may send as someone else too", `["alice@example.com"]`, `["alice@example.com","bob@example.com"]`},
		{"is an admin key", `"isAdmin":false`, `"isAdmin":true`},
		{"has no secret", `"key":"private-raw-key"`, `"key":""`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			body := strings.Replace(createdKey, tt.old, tt.wrong, 1)
			if body == createdKey {
				t.Fatal("the answer was not changed")
			}
			var revoked atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/api-keys/key_1" {
					revoked.Add(1)
				}
				answer(http.StatusOK, "application/json", body)(w, r)
			})

			key, secret, err := client.CreateSendingKey(ctx, "Mailbox alice", "alice@example.com")
			if !errors.Is(err, ErrBadResponse) || key.ID != "" || secret != "" {
				t.Errorf("CreateSendingKey() = %+v, %v, want nothing and ErrBadResponse", key, err)
			}
			wantNoLeak(t, err)
			if revoked.Load() != 1 {
				t.Errorf("the key was revoked %d times, want once", revoked.Load())
			}
		})
	}
}

func TestSendingKeys(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/api-keys" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		answer(http.StatusOK, "application/json", `{"success":true,"data":[
			{"id":"key_1","name":"alice","keyPrefix":"bm_live_1","isActive":true,"isAdmin":false,"allowedSenders":["alice@example.com"]},
			{"id":"key_2","name":"bob","keyPrefix":"bm_live_2","isActive":false,"isAdmin":false,"allowedSenders":["bob@example.com"]},
			{"id":"key_3","name":"admin","keyPrefix":"bm_live_3","isActive":true,"isAdmin":true,"allowedSenders":["bob@example.com"]},
			{"id":"key_4","name":"any sender","keyPrefix":"bm_live_4","isActive":true,"isAdmin":false,"allowedSenders":[]}]}`)(w, r)
	})

	keys, err := client.SendingKeys(t.Context())
	if err != nil {
		t.Fatalf("SendingKeys() error = %v", err)
	}
	if len(keys) != 2 || keys[0].ID != "key_1" || !keys[0].Active || keys[1].ID != "key_2" || keys[1].Active {
		t.Errorf("SendingKeys() = %+v, want alice's active and bob's revoked key", keys)
	}

	none := newTestClient(t, answer(http.StatusOK, "application/json", `{"success":true,"data":[]}`))
	if keys, err := none.SendingKeys(t.Context()); err != nil || len(keys) != 0 {
		t.Errorf("SendingKeys() = %v, %v, want none", keys, err)
	}
}

func TestRevokeSendingKey(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method = %s", r.Method)
		}
		if r.URL.Path != "/api/v1/api-keys/key_1" {
			answer(http.StatusNotFound, "application/json", `{"success":false,"error":"API key not found"}`)(w, r)
			return
		}
		answer(http.StatusOK, "application/json", createdKey)(w, r)
	})
	if err := client.RevokeSendingKey(t.Context(), "key_1"); err != nil {
		t.Errorf("RevokeSendingKey() error = %v", err)
	}
	if err := client.RevokeSendingKey(t.Context(), "key_9"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RevokeSendingKey(unknown) error = %v, want ErrNotFound", err)
	}
}
