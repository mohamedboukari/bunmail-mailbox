package users

import (
	"net/mail"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxAddressLength is the longest address SMTP can carry (RFC 5321).
	maxAddressLength = 254
	maxNameLength    = 64
)

// cleanAddress returns the address as it is stored, in lowercase.
//
// Only ASCII is accepted: Go and PostgreSQL do not agree on the lowercase of
// every other letter, and two spellings of one address must never be two users.
func cleanAddress(address string) (string, error) {
	for i := range len(address) {
		if address[i] <= ' ' || address[i] >= utf8.RuneSelf {
			return "", ErrBadAddress
		}
	}
	// ParseAddress also reads "Name <address>" and quoted local parts, which
	// come back in another form than they went in.
	parsed, err := mail.ParseAddress(address)
	if err != nil || parsed.Address != address || len(address) > maxAddressLength {
		return "", ErrBadAddress
	}
	return strings.ToLower(address), nil
}

// cleanName returns the name of an app password without the space around it.
// Names are printed on a terminal, so control characters are refused.
func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxNameLength ||
		strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", ErrBadName
	}
	return name, nil
}
