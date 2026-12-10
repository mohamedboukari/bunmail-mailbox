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
		// Long enough for the length check, and plainly not a real secret.
		"BUNMAIL_WEBHOOK_SECRET": "test-webhook-secret-not-a-real-one-0000",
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
		{name: "valid config starts", env: validEnv, wantCode: 0, wantStdout: `"msg":"mailboxd starting"`},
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

			code := run(tt.args, lookup, &stdout, &stderr)
			if code != tt.wantCode {
				t.Errorf("run() = %d, want %d (stderr: %s)", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("run() stdout = %q, want it to contain %q", stdout.String(), tt.wantStdout)
			}
		})
	}
}
