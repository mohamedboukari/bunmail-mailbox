// Package rfc822 finds the parts of a raw message (RFC 5322, MIME) for IMAP. It
// only says where they are, so that they can be sent as they were received.
//
// No message is an error. One that breaks the rules is common, and its owner
// must be able to read it: what cannot be taken apart is plain text.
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

const (
	// maxDepth limits parts inside of parts, and maxParts their number. A part
	// that would exceed them is not opened. Real mail stays far below.
	maxDepth = 50
	maxParts = 1000
	// maxHeaders is how much of all headers together is looked at.
	maxHeaders = 1 << 20
	// bufferSize is how much of the message is in memory.
	bufferSize = 64 << 10
)

// Part is a message or a part of one. Its header begins at Start, its body at
// Body, and it ends before End.
type Part struct {
	Start, Body, End int64
	// Lines counts the line ends in the body.
	Lines int64

	// Type and Subtype are the media type, in lower case.
	Type, Subtype string
	Params        map[string]string
	ID            string
	Description   string
	// Encoding is the transfer encoding, in lower case.
	Encoding string
	// Disposition is empty when the part has none.
	Disposition       string
	DispositionParams map[string]string
	Language          []string
	Location          string

	// Parts are the parts of a multipart, at least one.
	Parts []*Part
	// Message is the message in a message/rfc822.
	Message *Part
	// Envelope is only set for that message.
	Envelope *Envelope
}

// Find returns the part with an IMAP part number such as 2.1, or nil.
func (p *Part) Find(number []int) *Part {
	// The content of a message that is not a multipart is its part 1.
	isMessage := true
	for i, n := range number {
		if i > 0 {
			if isMessage = p.Message != nil; isMessage {
				p = p.Message
			}
		}
		switch {
		case n >= 1 && n <= len(p.Parts):
			p = p.Parts[n-1]
		case n == 1 && isMessage:
		default:
			return nil
		}
	}
	return p
}

// open is a part whose end was not seen yet.
type open struct {
	*Part
	// header is what was read of it, while inHeader.
	header   []byte
	inHeader bool
	// boundary separates the parts, until the last one ended.
	boundary string
	// inDigest is set for a part of a multipart/digest, which is a message
	// unless it says something else.
	inDigest bool
	// isMessage is set for the message in a message/rfc822.
	isMessage bool
	// firstLine is the number of line ends before the body.
	firstLine int64
}

// scanner goes through a message once.
type scanner struct {
	// open are the parts that the current line is in, the innermost one last.
	open       []*open
	parts      int
	headerLeft int

	// offset and lines count what was read so far.
	offset, lines int64
	// lineEnd is the length of the last line end, or 0 in the middle of a line.
	lineEnd int64
	last    byte
}

// Parse finds the parts of a message. The only errors are those of r.
func Parse(r io.Reader) (*Part, error) {
	in := bufio.NewReaderSize(r, bufferSize)
	message := &Part{}
	s := scanner{headerLeft: maxHeaders}
	s.begin(&open{Part: message})
	for {
		piece, err := in.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read message: %w", err)
		}
		if len(piece) > 0 {
			s.next(piece)
		}
		if errors.Is(err, io.EOF) {
			s.lineEnd = 0 // It belongs to the last part.
			s.endFrom(0)
			return message, nil
		}
	}
}

// next takes a line, or a piece of one that is longer than the buffer.
func (s *scanner) next(piece []byte) {
	lineStart := s.offset == 0 || s.lineEnd > 0
	if lineStart && bytes.HasPrefix(piece, []byte("--")) {
		i, final := s.findBoundary(piece)
		if i >= 0 && (final || s.parts < maxParts) {
			s.endFrom(i + 1)
			s.advance(piece)
			if final {
				s.open[i].boundary = ""
			} else {
				part := &Part{}
				s.open[i].Parts = append(s.open[i].Parts, part)
				s.begin(&open{Part: part, inDigest: s.open[i].Subtype == "digest"})
			}
			return
		}
	}

	s.advance(piece)
	if part := s.open[len(s.open)-1]; part.inHeader {
		before := len(part.header)
		part.header = appendLimited(part.header, piece, min(maxHeader, before+s.headerLeft))
		s.headerLeft -= len(part.header) - before
		if lineStart && isBlank(piece) {
			s.beginBody(part)
		}
	}
}

// advance counts a piece as read.
func (s *scanner) advance(piece []byte) {
	s.offset += int64(len(piece))
	if len(piece) > 1 {
		s.last = piece[len(piece)-2]
	}
	s.lineEnd = 0
	if piece[len(piece)-1] == '\n' {
		s.lines++
		s.lineEnd = 1
		if s.last == '\r' {
			s.lineEnd = 2
		}
	}
	s.last = piece[len(piece)-1]
}

// findBoundary returns which open part a line separates, or -1, and whether it
// is the end of the last part.
func (s *scanner) findBoundary(line []byte) (index int, final bool) {
	text := bytes.TrimRight(line[2:], " \t\r\n")
	for i, part := range slices.Backward(s.open) {
		// The length first, because there may be millions of lines to look at.
		behind := len(text) - len(part.boundary)
		if part.boundary == "" || behind != 0 && behind != 2 || string(text[:len(part.boundary)]) != part.boundary {
			continue
		}
		if behind == 0 || string(text[len(text)-2:]) == "--" {
			return i, behind > 0
		}
	}
	return -1, false
}

// begin opens a part at the current offset.
func (s *scanner) begin(part *open) {
	part.Start = s.offset
	part.inHeader = true
	s.open = append(s.open, part)
	s.parts++
}

// beginBody is called after the empty line behind a header.
func (s *scanner) beginBody(part *open) {
	part.endHeader()
	part.Body = s.offset
	part.firstLine = s.lines
	if part.encoded() || len(s.open) >= maxDepth {
		return
	}
	switch {
	case part.Type == "multipart":
		part.boundary = strings.TrimSpace(part.Params["boundary"])
	case part.isRFC822() && s.parts < maxParts:
		part.Message = &Part{}
		s.begin(&open{Part: part.Message, isMessage: true})
	}
}

// endFrom ends the open parts from an index on. The last line end is not a part
// of them.
func (s *scanner) endFrom(index int) {
	end := s.offset - s.lineEnd
	for _, part := range s.open[index:] {
		if part.inHeader {
			part.endHeader()
			part.Body = end
			part.firstLine = s.lines
		}
		part.End = end
		// Without a body, that line end was the empty line, or even the one of
		// the boundary in front of the part.
		part.Body = min(part.Body, end)
		part.Start = min(part.Start, end)
		part.Lines = s.lines - part.firstLine
		if s.lineEnd > 0 && part.Lines > 0 {
			part.Lines--
		}
		if part.Type == "multipart" && len(part.Parts) == 0 || part.isRFC822() && part.Message == nil {
			part.asPlain()
		}
	}
	s.open = s.open[:index]
}

// endHeader reads what the header says about the part.
func (o *open) endHeader() {
	header := parseHeader(o.header)
	o.header, o.inHeader = nil, false
	if o.isMessage {
		o.Envelope = header.Envelope()
	}

	contentType := header.get("content-type")
	mediaType, params := parseValue(contentType)
	o.Type, o.Subtype, _ = strings.Cut(mediaType, "/")
	o.Params = params
	if !isToken(o.Type) || !isToken(o.Subtype) {
		o.Type, o.Subtype = "text", "plain"
		if o.inDigest && contentType == "" {
			o.Type, o.Subtype = "message", "rfc822"
		}
	}
	o.Encoding = strings.ToLower(word(header.get("content-transfer-encoding")))
	if !isToken(o.Encoding) {
		o.Encoding = "7bit"
	}
	o.ID = header.get("content-id")
	o.Description = header.get("content-description")
	o.Disposition, o.DispositionParams = parseValue(header.get("content-disposition"))
	for language := range strings.SplitSeq(header.get("content-language"), ",") {
		if language = strings.TrimSpace(language); language != "" {
			o.Language = append(o.Language, language)
		}
	}
	o.Location = strings.ReplaceAll(header.get("content-location"), " ", "")
}

func (p *Part) isRFC822() bool {
	return p.Type == "message" && p.Subtype == "rfc822"
}

// encoded reports whether the body is not there as it is. This is forbidden for
// parts that contain others.
func (p *Part) encoded() bool {
	return p.Encoding != "7bit" && p.Encoding != "8bit" && p.Encoding != "binary"
}

// asPlain describes a part that was not taken apart as one without parts.
func (p *Part) asPlain() {
	p.Type, p.Subtype = "text", "plain"
	if p.encoded() {
		p.Type, p.Subtype = "application", "octet-stream"
	}
	delete(p.Params, "boundary")
}
