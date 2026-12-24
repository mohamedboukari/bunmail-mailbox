package bunmail

import "io"

// maxStringLength is how much of one JSON string is kept, in characters or
// escapes. Everything this package reads is far shorter: ids, addresses, names
// and keys.
const maxStringLength = 4 << 10

// shortStrings passes JSON through and drops the rest of every string that is
// longer than maxStringLength. What comes out is still valid JSON.
//
// BunMail returns the parsed body of a message next to its recipients. A
// sender can make that body more than 100 MiB of JSON with one 10 MiB message
// full of characters that need escaping. This service never reads it, so it is
// dropped while it arrives, and no sender decides how much memory an answer
// takes or whether it can be read at all.
type shortStrings struct {
	source io.Reader

	inString bool
	// length counts the characters and escapes of the current string.
	length int
	// escaped is set right after a backslash.
	escaped bool
	// hexDigits is how many digits of a \u escape are still to come.
	hexDigits int
	// dropping tells whether the current character or escape is left out. It
	// changes only between two of them, so no escape is ever cut in half.
	dropping bool
}

// Read implements io.Reader.
func (s *shortStrings) Read(p []byte) (int, error) {
	for {
		n, err := s.source.Read(p)
		kept := p[:0]
		for _, b := range p[:n] {
			if s.keep(b) {
				kept = append(kept, b)
			}
		}
		// Nothing left of this part is not the end: read the next one.
		if len(kept) > 0 || err != nil || len(p) == 0 {
			return len(kept), err
		}
	}
}

// keep takes the next byte and reports whether it is passed on.
func (s *shortStrings) keep(b byte) bool {
	switch {
	case !s.inString:
		if b == '"' {
			s.inString, s.length, s.dropping = true, 0, false
		}
		return true
	case s.hexDigits > 0:
		s.hexDigits--
		return !s.dropping
	case s.escaped:
		s.escaped = false
		if b == 'u' {
			s.hexDigits = 4
		}
		return !s.dropping
	case b == '"':
		s.inString = false
		return true
	}
	// A new character or escape begins.
	s.dropping = s.length >= maxStringLength
	s.length++
	s.escaped = b == '\\'
	return !s.dropping
}
