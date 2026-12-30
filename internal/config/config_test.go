package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// mapLookup turns a map into a LookupFunc, so tests never read or change the
// real process environment.
func mapLookup(env map[string]string) LookupFunc {
	return func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
}

// validEnv returns a minimal environment that loads without error.
func validEnv() map[string]string {
	return map[string]string{
		envIMAPTLSCertFile:   "/certs/fullchain.pem",
		envIMAPTLSKeyFile:    "/certs/privkey.pem",
		envDatabaseURL:       "postgres://mailbox:pw@localhost:5432/mailbox",
		envWebhookSigningKey: testWebhookSecret,
		envBunMailURL:        "http://bunmail:3000",
		envBunMailAdminKey:   testBunMailAPIKey,
		envBlobDir:           "/data/blobs",
	}
}

// testWebhookSecret is long enough to pass the length check and plainly not
// a real secret.
const testWebhookSecret = "test-webhook-secret-not-a-real-one-0000"

// testBunMailAPIKey is long enough to pass the length check and plainly not
// a real key.
const testBunMailAPIKey = "test-bunmail-key-not-a-real-one-0000000"

// testManagementSecret is plainly not a real secret.
const testManagementSecret = "test-management-secret-not-a-real-one"

func TestLoadSpam(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]string{"": "", "  ": "", " http://rspamd:11333 ": "http://rspamd:11333", "https://spam.example.com/x": "https://spam.example.com/x"} {
		env := validEnv()
		env[envRspamdURL] = value
		cfg, err := Load(mapLookup(env))
		if err != nil || cfg.Spam.RspamdURL != want {
			t.Errorf("Load() with %q = %q, %v, want %q", value, cfg.Spam.RspamdURL, err, want)
		}
	}
	for _, value := range []string{"rspamd:11333", "ftp://rspamd", "http://:11333", "http://me:pw-marker@rspamd:11333"} {
		env := validEnv()
		env[envRspamdURL] = value
		_, err := Load(mapLookup(env))
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), envRspamdURL) || strings.Contains(err.Error(), "pw-marker") {
			t.Errorf("Load() with %q error = %v, want ErrInvalid for %s", value, err, envRspamdURL)
		}
	}
}

func TestLoad(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		edit    func(env map[string]string)
		want    IMAP
		wantErr []error
		// wantKeys are variable names the error must mention.
		wantKeys []string
	}{
		{
			name: "defaults",
			edit: func(map[string]string) {},
			want: IMAP{ListenAddr: ":993", TLSCertFile: "/certs/fullchain.pem", TLSKeyFile: "/certs/privkey.pem", MaxConnectionsPerIP: 50},
		},
		{
			name: "custom listen address with host",
			edit: func(env map[string]string) { env[envIMAPListenAddr] = "127.0.0.1:1993" },
			want: IMAP{ListenAddr: "127.0.0.1:1993", TLSCertFile: "/certs/fullchain.pem", TLSKeyFile: "/certs/privkey.pem", MaxConnectionsPerIP: 50},
		},
		{
			name: "values are trimmed and blank listen address falls back",
			edit: func(env map[string]string) {
				env[envIMAPListenAddr] = "   "
				env[envIMAPTLSCertFile] = "  /certs/fullchain.pem\n"
			},
			want: IMAP{ListenAddr: ":993", TLSCertFile: "/certs/fullchain.pem", TLSKeyFile: "/certs/privkey.pem", MaxConnectionsPerIP: 50},
		},
		{
			name:     "missing certificate",
			edit:     func(env map[string]string) { delete(env, envIMAPTLSCertFile) },
			wantErr:  []error{ErrMissing},
			wantKeys: []string{envIMAPTLSCertFile},
		},
		{
			name:     "blank key",
			edit:     func(env map[string]string) { env[envIMAPTLSKeyFile] = " " },
			wantErr:  []error{ErrMissing},
			wantKeys: []string{envIMAPTLSKeyFile},
		},
		{
			name:     "listen address without port",
			edit:     func(env map[string]string) { env[envIMAPListenAddr] = "localhost" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envIMAPListenAddr},
		},
		{
			name:     "listen port out of range",
			edit:     func(env map[string]string) { env[envIMAPListenAddr] = ":70000" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envIMAPListenAddr},
		},
		{
			name: "fewer connections per ip",
			edit: func(env map[string]string) { env[envIMAPMaxConnectionsPerIP] = "1" },
			want: IMAP{ListenAddr: ":993", TLSCertFile: "/certs/fullchain.pem", TLSKeyFile: "/certs/privkey.pem", MaxConnectionsPerIP: 1},
		},
		{
			name:     "no connections per ip",
			edit:     func(env map[string]string) { env[envIMAPMaxConnectionsPerIP] = "0" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envIMAPMaxConnectionsPerIP},
		},
		{
			name:     "more connections per ip than in total",
			edit:     func(env map[string]string) { env[envIMAPMaxConnectionsPerIP] = "1001" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envIMAPMaxConnectionsPerIP},
		},
		{
			name:     "missing database url",
			edit:     func(env map[string]string) { delete(env, envDatabaseURL) },
			wantErr:  []error{ErrMissing},
			wantKeys: []string{envDatabaseURL},
		},
		{
			name:     "database url with another scheme",
			edit:     func(env map[string]string) { env[envDatabaseURL] = "mysql://mailbox:pw@localhost/mailbox" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envDatabaseURL},
		},
		{
			name:     "database url in keyword form",
			edit:     func(env map[string]string) { env[envDatabaseURL] = "host=localhost user=mailbox" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envDatabaseURL},
		},
		{
			name:     "database url that does not parse",
			edit:     func(env map[string]string) { env[envDatabaseURL] = "postgres://mailbox:pw@local host/%zz" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envDatabaseURL},
		},
		{
			name:     "missing webhook secret",
			edit:     func(env map[string]string) { delete(env, envWebhookSigningKey) },
			wantErr:  []error{ErrMissing},
			wantKeys: []string{envWebhookSigningKey},
		},
		{
			name:     "short webhook secret",
			edit:     func(env map[string]string) { env[envWebhookSigningKey] = "too-short" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envWebhookSigningKey},
		},
		{
			name:     "webhook listen address without port",
			edit:     func(env map[string]string) { env[envWebhookListenAddr] = "localhost" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envWebhookListenAddr},
		},
		{
			name:     "webhook tolerance below the minimum",
			edit:     func(env map[string]string) { env[envWebhookToleranceSeconds] = "5" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envWebhookToleranceSeconds},
		},
		{
			name:     "webhook tolerance above the maximum",
			edit:     func(env map[string]string) { env[envWebhookToleranceSeconds] = "3600" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envWebhookToleranceSeconds},
		},
		{
			name:     "webhook tolerance not a number",
			edit:     func(env map[string]string) { env[envWebhookToleranceSeconds] = "five" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envWebhookToleranceSeconds},
		},
		{
			name:     "missing bunmail url",
			edit:     func(env map[string]string) { delete(env, envBunMailURL) },
			wantErr:  []error{ErrMissing},
			wantKeys: []string{envBunMailURL},
		},
		{
			name:     "bunmail url without scheme",
			edit:     func(env map[string]string) { env[envBunMailURL] = "bunmail:3000" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailURL},
		},
		{
			name:     "bunmail url with another scheme",
			edit:     func(env map[string]string) { env[envBunMailURL] = "ftp://bunmail" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailURL},
		},
		{
			name:     "bunmail url without host",
			edit:     func(env map[string]string) { env[envBunMailURL] = "http://:3000" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailURL},
		},
		{
			name:     "bunmail url with credentials",
			edit:     func(env map[string]string) { env[envBunMailURL] = "http://me:pw@bunmail:3000" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailURL},
		},
		{
			name:     "bunmail url with a query",
			edit:     func(env map[string]string) { env[envBunMailURL] = "http://bunmail:3000/?a=b" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailURL},
		},
		{
			name:     "bunmail url with a fragment",
			edit:     func(env map[string]string) { env[envBunMailURL] = "http://bunmail:3000/#a" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailURL},
		},
		{
			name:     "missing bunmail api key",
			edit:     func(env map[string]string) { delete(env, envBunMailAdminKey) },
			wantErr:  []error{ErrMissing},
			wantKeys: []string{envBunMailAdminKey},
		},
		{
			name:     "bunmail api key that is only the prefix",
			edit:     func(env map[string]string) { env[envBunMailAdminKey] = "bm_live_a1b2" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailAdminKey},
		},
		{
			name:     "bunmail api key with a line break inside",
			edit:     func(env map[string]string) { env[envBunMailAdminKey] = testBunMailAPIKey + "\n" + testBunMailAPIKey },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBunMailAdminKey},
		},
		{
			name:     "missing blob directory",
			edit:     func(env map[string]string) { delete(env, envBlobDir) },
			wantErr:  []error{ErrMissing},
			wantKeys: []string{envBlobDir},
		},
		{
			name:     "relative blob directory",
			edit:     func(env map[string]string) { env[envBlobDir] = "data/blobs" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envBlobDir},
		},
		{
			name:     "catch-up interval below the minimum",
			edit:     func(env map[string]string) { env[envCatchUpIntervalSeconds] = "59" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envCatchUpIntervalSeconds},
		},
		{
			name:     "catch-up interval above the maximum",
			edit:     func(env map[string]string) { env[envCatchUpIntervalSeconds] = "3601" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envCatchUpIntervalSeconds},
		},
		{
			name:     "catch-all that is not an address",
			edit:     func(env map[string]string) { env[envIngestCatchAll] = "everyone" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envIngestCatchAll},
		},
		{
			name:     "catch-all with a name",
			edit:     func(env map[string]string) { env[envIngestCatchAll] = "Info <info@example.com>" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envIngestCatchAll},
		},
		{
			name:     "short management secret",
			edit:     func(env map[string]string) { env[envManagementKey] = testManagementSecret[:31] },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envManagementKey, "at least 32"},
		},
		{
			name:     "management secret with a space",
			edit:     func(env map[string]string) { env[envManagementKey] = testManagementSecret + " x" },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envManagementKey},
		},
		{
			name:     "management secret that is the webhook secret",
			edit:     func(env map[string]string) { env[envManagementKey] = testWebhookSecret },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envManagementKey, envWebhookSigningKey},
		},
		{
			name:     "management secret that is the bunmail api key",
			edit:     func(env map[string]string) { env[envManagementKey] = " " + testBunMailAPIKey },
			wantErr:  []error{ErrInvalid},
			wantKeys: []string{envManagementKey, envBunMailAdminKey},
		},
		{
			name: "every problem is reported at once",
			edit: func(env map[string]string) {
				env[envIMAPListenAddr] = ":0"
				delete(env, envIMAPTLSCertFile)
				delete(env, envIMAPTLSKeyFile)
				env[envIMAPMaxConnectionsPerIP] = "many"
				delete(env, envDatabaseURL)
				delete(env, envWebhookSigningKey)
				delete(env, envBunMailURL)
				delete(env, envBunMailAdminKey)
				delete(env, envBlobDir)
			},
			wantErr:  []error{ErrInvalid, ErrMissing},
			wantKeys: []string{envIMAPListenAddr, envIMAPTLSCertFile, envIMAPTLSKeyFile, envIMAPMaxConnectionsPerIP, envDatabaseURL, envWebhookSigningKey, envBunMailURL, envBunMailAdminKey, envBlobDir},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := validEnv()
			tt.edit(env)

			got, err := Load(mapLookup(env))
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("Load() error = %v, want nil", err)
				}
				if got.IMAP != tt.want {
					t.Errorf("Load().IMAP = %+v, want %+v", got.IMAP, tt.want)
				}
				if got.Database.URL != env[envDatabaseURL] {
					t.Errorf("Load().Database.URL does not match %s", envDatabaseURL)
				}
				if got.Storage.BlobDir != "/data/blobs" {
					t.Errorf("Load().Storage.BlobDir = %q", got.Storage.BlobDir)
				}
				if want := (BunMail{URL: "http://bunmail:3000", APIKey: testBunMailAPIKey}); got.BunMail != want {
					t.Error("Load().BunMail does not match the environment")
				}
				return
			}

			if err == nil {
				t.Fatalf("Load() error = nil, want %v", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				if !errors.Is(err, want) {
					t.Errorf("Load() error = %v, want it to match %v", err, want)
				}
			}
			for _, key := range tt.wantKeys {
				if !strings.Contains(err.Error(), key) {
					t.Errorf("Load() error = %q, want it to name %s", err, key)
				}
			}
			if got != (Config{}) {
				t.Errorf("Load() config = %+v, want zero value on error", got)
			}
		})
	}
}

func TestLoadManagement(t *testing.T) {
	t.Parallel()

	// Off unless somebody asks for it, also with a line left blank.
	for value, want := range map[string]string{"": "", "  ": "", testManagementSecret + "\n": testManagementSecret, testManagementSecret[:32]: testManagementSecret[:32]} {
		env := validEnv()
		env[envManagementKey] = value
		got, err := Load(mapLookup(env))
		if err != nil || got.Management.Secret != want {
			t.Errorf("Load() with %q = %q, %v, want %q", value, got.Management.Secret, err, want)
		}
	}
}

func TestLoadIngest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		edit func(env map[string]string)
		want Ingest
	}{
		{
			name: "defaults",
			edit: func(map[string]string) {},
			want: Ingest{WebhookListenAddr: ":8080", WebhookSecret: testWebhookSecret, WebhookTolerance: 5 * time.Minute, CatchUpInterval: 5 * time.Minute},
		},
		{
			name: "custom address, tolerance, catch-all and interval",
			edit: func(env map[string]string) {
				env[envWebhookListenAddr] = "127.0.0.1:9000"
				env[envWebhookToleranceSeconds] = " 60 "
				env[envIngestCatchAll] = " Info@Example.com "
				env[envCatchUpIntervalSeconds] = "60"
			},
			want: Ingest{WebhookListenAddr: "127.0.0.1:9000", WebhookSecret: testWebhookSecret, WebhookTolerance: time.Minute, CatchAllAddress: "info@example.com", CatchUpInterval: time.Minute},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := validEnv()
			tt.edit(env)

			got, err := Load(mapLookup(env))
			if err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if got.Ingest != tt.want {
				t.Errorf("Load().Ingest = %+v, want %+v", got.Ingest, tt.want)
			}
		})
	}
}

func TestShortSecretIsNotEchoed(t *testing.T) {
	t.Parallel()

	env := validEnv()
	env[envWebhookSigningKey] = "short-but-secret"

	_, err := Load(mapLookup(env))
	if err == nil {
		t.Fatal("Load() error = nil, want a length error")
	}
	if strings.Contains(err.Error(), "short-but-secret") {
		t.Errorf("Load() error = %q leaks the secret", err)
	}
}

func TestErrorsNeverContainValues(t *testing.T) {
	t.Parallel()

	const secret = "s3cret-value-that-must-not-leak"

	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "listen address", key: envIMAPListenAddr, value: secret},
		{name: "connections per ip", key: envIMAPMaxConnectionsPerIP, value: secret},
		{name: "database url with a bad scheme", key: envDatabaseURL, value: "mysql://mailbox:" + secret + "@localhost/mailbox"},
		{name: "database url that does not parse", key: envDatabaseURL, value: "postgres://mailbox:" + secret + "@local host/%zz"},
		{name: "bunmail url with credentials", key: envBunMailURL, value: "http://me:" + secret + "@bunmail"},
		{name: "bunmail url that does not parse", key: envBunMailURL, value: "http://" + secret + " host/%zz"},
		{name: "short bunmail api key", key: envBunMailAdminKey, value: secret},
		{name: "short management secret", key: envManagementKey, value: secret},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := validEnv()
			env[tt.key] = tt.value

			_, err := Load(mapLookup(env))
			if err == nil {
				t.Fatal("Load() error = nil, want an invalid value error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("Load() error = %q leaks the raw value", err)
			}
		})
	}
}

func TestParseInt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{name: "in range", raw: "42", want: 42},
		{name: "lower bound", raw: "1", want: 1},
		{name: "upper bound", raw: "100", want: 100},
		{name: "surrounding space", raw: " 7 ", want: 7},
		{name: "below range", raw: "0", wantErr: true},
		{name: "above range", raw: "101", wantErr: true},
		{name: "negative", raw: "-5", wantErr: true},
		{name: "not a number", raw: "ten", wantErr: true},
		{name: "empty", raw: "", wantErr: true},
		{name: "float", raw: "1.5", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseInt("TEST_INT", tt.raw, 1, 100)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("parseInt(%q) error = %v, want ErrInvalid", tt.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseInt(%q) error = %v, want nil", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("parseInt(%q) = %d, want %d", tt.raw, got, tt.want)
			}
		})
	}
}

func TestOptionalEnv(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "unset uses fallback", env: map[string]string{}, want: "fallback"},
		{name: "blank uses fallback", env: map[string]string{"KEY": "  "}, want: "fallback"},
		{name: "set value is trimmed", env: map[string]string{"KEY": " value "}, want: "value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := optionalEnv(mapLookup(tt.env), "KEY", "fallback"); got != tt.want {
				t.Errorf("optionalEnv() = %q, want %q", got, tt.want)
			}
		})
	}
}
