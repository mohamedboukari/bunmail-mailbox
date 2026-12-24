package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	t.Parallel()

	validEnv := map[string]string{
		"IMAP_TLS_CERT_FILE": "/certs/fullchain.pem",
		"IMAP_TLS_KEY_FILE":  "/certs/privkey.pem",
		// Nothing listens on port 1, so the connection is refused at once and
		// the test never leaves localhost. The path with a live database is
		// covered by the integration tests in internal/db.
		"DATABASE_URL": "postgres://mailbox:pw@127.0.0.1:1/mailbox?sslmode=disable",
		// Long enough for the length check, and plainly not a real secret.
		"BUNMAIL_WEBHOOK_SECRET": "test-webhook-secret-not-a-real-one-0000",
		"BUNMAIL_URL":            "http://127.0.0.1:1",
		"BUNMAIL_API_KEY":        "test-bunmail-key-not-a-real-one-0000000",
		"BLOB_DIR":               "/data/blobs",
	}

	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStdout string
	}{
		{name: "version flag", args: []string{"-version"}, wantCode: 0, wantStdout: "dev\n"},
		{name: "unknown flag", args: []string{"-nope"}, wantCode: 2},
		{name: "unreachable database fails", env: validEnv, wantCode: 1, wantStdout: `"msg":"database unavailable"`},
		{name: "invalid config fails", env: map[string]string{}, wantCode: 1, wantStdout: `"msg":"invalid configuration"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			lookup := func(key string) (string, bool) {
				value, ok := tt.env[key]
				return value, ok
			}
			var stdout, stderr bytes.Buffer

			code := run(t.Context(), tt.args, lookup, &stdout, &stderr)
			if code != tt.wantCode {
				t.Errorf("run() = %d, want %d (stderr: %s)", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("run() stdout = %q, want it to contain %q", stdout.String(), tt.wantStdout)
			}
		})
	}
}
