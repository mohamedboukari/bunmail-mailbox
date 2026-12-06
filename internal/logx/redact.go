// Package logx holds logging helpers shared by several packages, such as
// redaction of personal data before it reaches a log line.
package logx

import (
	"strings"
	"unicode/utf8"
)

// redactedLocal replaces the hidden part of an address.
const redactedLocal = "***"

// RedactEmail hides the local part of an email address for logging, keeping
// only its first character and the domain: "alice@example.com" becomes
// "a***@example.com". The domain stays visible because it is what an operator
// needs when debugging delivery. Input without an "@" is fully hidden, since it
// may be a mistyped address or something that is not an address at all.
func RedactEmail(addr string) string {
	// Split on the last "@": a quoted local part may itself contain one.
	local, domain, found := strings.CutLast(addr, "@")
	if !found {
		if addr == "" {
			return ""
		}
		return redactedLocal
	}
	if local == "" {
		return redactedLocal + "@" + domain
	}
	first, _ := utf8.DecodeRuneInString(local)
	return string(first) + redactedLocal + "@" + domain
}
