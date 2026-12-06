package logx

import "testing"

func TestRedactEmail(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr string
		want string
	}{
		{name: "regular address", addr: "alice@example.com", want: "a***@example.com"},
		{name: "one character local part", addr: "a@example.com", want: "a***@example.com"},
		{name: "plus address hides the tag", addr: "bob+news@example.com", want: "b***@example.com"},
		{name: "multibyte first character", addr: "élodie@example.fr", want: "é***@example.fr"},
		{name: "last at sign splits", addr: "\"a@b\"@example.com", want: "\"***@example.com"},
		{name: "empty local part", addr: "@example.com", want: "***@example.com"},
		{name: "empty domain", addr: "alice@", want: "a***@"},
		{name: "no at sign is fully hidden", addr: "not-an-address", want: "***"},
		{name: "empty input", addr: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := RedactEmail(tt.addr); got != tt.want {
				t.Errorf("RedactEmail(%q) = %q, want %q", tt.addr, got, tt.want)
			}
		})
	}
}
