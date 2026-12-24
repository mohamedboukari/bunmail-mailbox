package users

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/argon2"
)

func TestNewAppPassword(t *testing.T) {
	t.Parallel()

	shape := regexp.MustCompile(`^([0-9a-hjkmnp-tv-z]{4}-){4}[0-9a-hjkmnp-tv-z]{4}$`)
	seen := map[string]bool{}
	letters := map[rune]bool{}
	for range 1000 {
		label, secret := newAppPassword()
		password := formatAppPassword(label, secret)
		if !shape.MatchString(password) || seen[secret] {
			t.Fatalf("app password %q is malformed or repeated", password)
		}
		seen[secret] = true
		for _, letter := range secret {
			letters[letter] = true
		}
		if l, s, ok := parseAppPassword(password); !ok || l != label || s != secret {
			t.Fatalf("parseAppPassword(%q) = %q, %q, %t", password, l, s, ok)
		}
	}
	if len(letters) != len(alphabet) {
		t.Errorf("%d different characters in 1000 secrets, want %d", len(letters), len(alphabet))
	}
}

func TestParseAppPassword(t *testing.T) {
	t.Parallel()

	const label, secret = "k7q0", "2xvd1hfatr31c5ne"
	tests := []struct {
		name, typed string
		ok          bool
	}{
		{"as shown", "k7q0-2xvd-1hfa-tr31-c5ne", true},
		{"without dashes", "k7q02xvd1hfatr31c5ne", true},
		{"spaces and capitals", " K7Q0 2XVD 1HFA TR31 C5NE ", true},
		{"letters that look like digits", "k7qO-2xvd-lhfa-tr3I-c5ne", true},
		{"one short", "k7q0-2xvd-1hfa-tr31-c5n", false},
		{"one long", "k7q0-2xvd-1hfa-tr31-c5nee", false},
		{"u is not in the alphabet", "k7q0-2xvd-1hfa-tr31-c5nu", false},
		{"other character", "k7q0_2xvd-1hfa-tr31-c5ne", false},
		{"empty", "", false},
		{"too many separators", "k7q0-2xvd-1hfa-tr31-c5ne" + strings.Repeat(" ", 50), false},
	}
	for _, tt := range tests {
		gotLabel, gotSecret, ok := parseAppPassword(tt.typed)
		if ok != tt.ok || ok && (gotLabel != label || gotSecret != secret) || !ok && gotLabel+gotSecret != "" {
			t.Errorf("%s: parseAppPassword() = %q, %q, %t", tt.name, gotLabel, gotSecret, ok)
		}
	}
}

func TestHash(t *testing.T) {
	t.Parallel()

	h := newHasher(argon2.IDKey)
	first, err := h.hash(t.Context(), "secret")
	if err != nil {
		t.Fatalf("hash() error = %v", err)
	}
	second, err := h.hash(t.Context(), "secret")
	if err != nil {
		t.Fatalf("hash() error = %v", err)
	}
	if !strings.HasPrefix(first, "$argon2id$v=19$m=19456,t=2,p=1$") || first == second {
		t.Errorf("hash() = %s and %s, want the costs and two salts", first, second)
	}

	tests := []struct {
		name, secret, encoded string
		want                  bool
	}{
		{"right", "secret", first, true},
		{"wrong", "Secret", first, false},
		{"no hash", "", "", false},
		// Made with argon2.IDKey and other costs than today's.
		{"older costs", "secret", encodeWith(hashParams{memoryKiB: 64, passes: 3, threads: 2}, "secret"), true},
	}
	for _, tt := range tests {
		if got, err := h.matches(t.Context(), tt.secret, tt.encoded); err != nil || got != tt.want {
			t.Errorf("%s: matches() = %t, %v, want %t", tt.name, got, err, tt.want)
		}
	}
}

// encodeWith writes a hash with the given costs and a fixed salt.
func encodeWith(p hashParams, secret string) string {
	h := newHasher(func(password, salt []byte, _, _ uint32, _ uint8, length uint32) []byte {
		return argon2.IDKey(password, salt, p.passes, p.memoryKiB, p.threads, length)
	})
	encoded, err := h.hash(context.Background(), secret)
	if err != nil {
		panic(err)
	}
	return strings.Replace(encoded, "m=19456,t=2,p=1", "m=64,t=3,p=2", 1)
}

func TestMalformedHash(t *testing.T) {
	t.Parallel()

	const salt, key = "AAAAAAAAAAAAAAAAAAAAAA", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if _, _, _, err := decodeHash("$argon2id$v=19$m=64,t=1,p=1$" + salt + "$" + key); err != nil {
		t.Fatalf("decodeHash() of a good hash error = %v", err)
	}
	h := newHasher(argon2.IDKey)
	for _, encoded := range []string{
		"hash",
		"$" + key,
		"$argon2i$v=19$m=64,t=1,p=1$" + salt + "$" + key,
		"$argon2id$v=16$m=64,t=1,p=1$" + salt + "$" + key,
		"$argon2id$v=19$m=64,t=0,p=1$" + salt + "$" + key,
		"$argon2id$v=19$m=64,t=1,p=0$" + salt + "$" + key,
		"$argon2id$v=19$m=64,t=1,p=256$" + salt + "$" + key,
		"$argon2id$v=19$m=64,t=1,p=1$" + salt + "$",
		"$argon2id$v=19$m=64,t=1,p=1$" + salt + "$" + key[:20],
		"$argon2id$v=19$m=64,t=1,p=1$!$" + key,
	} {
		if ok, err := h.matches(t.Context(), "secret", encoded); ok || !errors.Is(err, errBadHash) {
			t.Errorf("matches() with %q = %t, %v, want errBadHash", encoded, ok, err)
		}
	}
}

func TestHashesAreLimited(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var running, most, done atomic.Int32
		h := newHasher(func([]byte, []byte, uint32, uint32, uint8, uint32) []byte {
			most.Store(max(most.Load(), running.Add(1)))
			time.Sleep(time.Second)
			running.Add(-1)
			done.Add(1)
			return make([]byte, hashLength)
		})
		started := time.Now()
		for range 3 * maxHashes {
			go func() {
				if _, err := h.hash(t.Context(), "secret"); err != nil {
					t.Errorf("hash() error = %v", err)
				}
			}()
		}

		// One that gives up while it waits does not hash.
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if _, err := h.matches(ctx, "secret", ""); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("matches() error = %v, want the deadline", err)
		}

		time.Sleep(3*time.Second - time.Since(started))
		synctest.Wait()
		if most.Load() != maxHashes || done.Load() != 3*maxHashes {
			t.Errorf("%d at once and %d in 3 seconds, want %d and %d", most.Load(), done.Load(), maxHashes, 3*maxHashes)
		}
	})
}
