package rfc822

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// maxHeader is how much of one header is looked at. Mail servers often accept
// less; fields behind it are ignored.
const maxHeader = 256 << 10

// Header is the header of a message or of a part.
type Header struct {
	// Size is the length of the header with the empty line at its end, in full.
	Size   int64
	raw    []byte
	fields []field
}

// field is a header field with its continuation lines. The offsets are those in
// the raw header.
type field struct {
	// name is in lower case, and empty for a line that is not a field.
	name              string
	start, value, end int
}

// ReadHeader reads the header at the beginning of a message. It reads little
// more than that.
func ReadHeader(r io.Reader) (*Header, error) {
	in := bufio.NewReader(r)
	var raw []byte
	var size int64
	for lineStart := true; ; {
		piece, err := in.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read header: %w", err)
		}
		size += int64(len(piece))
		raw = appendLimited(raw, piece, maxHeader)
		if errors.Is(err, io.EOF) || lineStart && isBlank(piece) {
			break
		}
		lineStart = err == nil
	}
	header := parseHeader(raw)
	header.Size = size
	return header, nil
}

// appendLimited adds what fits.
func appendLimited(to, piece []byte, limit int) []byte {
	return append(to, piece[:max(0, min(len(piece), limit-len(to)))]...)
}

// isBlank reports whether a line is the empty one that ends a header.
func isBlank(line []byte) bool {
	return string(line) == "\n" || string(line) == "\r\n"
}

// parseHeader finds the fields. A line that is no field is kept without a name,
// and does not stop the ones after it from being found.
func parseHeader(raw []byte) *Header {
	header := &Header{raw: raw}
	for start := 0; start < len(raw); {
		end := len(raw)
		if n := bytes.IndexByte(raw[start:], '\n'); n >= 0 {
			end = start + n + 1
		}
		line := raw[start:end]
		if isBlank(line) {
			break
		}
		if last := len(header.fields) - 1; last >= 0 && (line[0] == ' ' || line[0] == '\t') {
			header.fields[last].end = end
		} else {
			name, value := fieldName(line)
			header.fields = append(header.fields, field{name: name, start: start, value: start + value, end: end})
		}
		start = end
	}
	return header
}

// fieldName returns the name of the field in a line and where its value begins.
func fieldName(line []byte) (name string, value int) {
	colon := bytes.IndexByte(line, ':')
	if colon < 0 {
		return "", 0
	}
	raw := bytes.TrimRight(line[:colon], " \t")
	if slices.ContainsFunc(raw, func(char byte) bool { return char <= ' ' || char > '~' }) {
		return "", 0
	}
	return strings.ToLower(string(raw)), colon + 1
}

// all returns the values of every field with a name, which is in lower case.
func (h *Header) all(name string) []string {
	var values []string
	for _, field := range h.fields {
		if field.name == name {
			values = append(values, clean(h.raw[field.value:field.end]))
		}
	}
	return values
}

// get returns the value of the first field with a name, or "".
func (h *Header) get(name string) string {
	for _, field := range h.fields {
		if field.name == name {
			return clean(h.raw[field.value:field.end])
		}
	}
	return ""
}

// Select returns the fields with one of the names, or with not all the others,
// exactly as they are in the message, and an empty line.
func (h *Header) Select(names []string, not bool) []byte {
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[strings.ToLower(name)] = true
	}
	var selected []byte
	for _, field := range h.fields {
		if wanted[field.name] != not {
			selected = append(selected, h.raw[field.start:field.end]...)
		}
	}
	if len(selected) > 0 && selected[len(selected)-1] != '\n' {
		selected = append(selected, "\r\n"...)
	}
	return append(selected, "\r\n"...)
}

// clean returns the value of a field on one line and in UTF-8. Encoded words
// stay as they are: a mail app knows more character sets than we do.
func clean(raw []byte) string {
	value := make([]byte, 0, len(raw))
	for _, char := range raw {
		switch char {
		case 0, '\r', '\n':
		case '\t':
			value = append(value, ' ')
		default:
			value = append(value, char)
		}
	}
	return strings.TrimSpace(toUTF8(value))
}

// toUTF8 takes text that is not UTF-8 for Latin-1. Neither is allowed in a
// header without saying so, and both are found there.
func toUTF8(text []byte) string {
	if valid := string(text); strings.ToValidUTF8(valid, "") == valid {
		return valid
	}
	var converted strings.Builder
	for _, char := range text {
		converted.WriteRune(rune(char))
	}
	return converted.String()
}
