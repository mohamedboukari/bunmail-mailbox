package rfc822

import (
	"net/mail"
	"strings"
	"time"
)

// Envelope is what a list of messages shows about one. Texts are in UTF-8 or
// hold encoded words.
type Envelope struct {
	// Date is zero when the message has none that can be read.
	Date                               time.Time
	Subject                            string
	From, Sender, ReplyTo, To, Cc, Bcc []Address
	// InReplyTo and MessageID are without angle brackets.
	InReplyTo []string
	MessageID string
}

// Address is a sender or recipient. A group has one with only a Mailbox, its
// name, in front of its members, and an empty one behind them.
type Address struct {
	Name, Mailbox, Host string
}

// What an address without one of its halves gets, because an empty one would
// mean a group. Mail apps know these from other servers.
const (
	noMailbox = "MISSING_MAILBOX"
	noHost    = "MISSING_DOMAIN"
)

// Envelope reads the envelope from the header.
func (h *Header) Envelope() *Envelope {
	addresses := func(name string) []Address {
		return parseAddresses(strings.Join(h.all(name), ", "))
	}
	envelope := &Envelope{
		Subject:   h.get("subject"),
		From:      addresses("from"),
		Sender:    addresses("sender"),
		ReplyTo:   addresses("reply-to"),
		To:        addresses("to"),
		Cc:        addresses("cc"),
		Bcc:       addresses("bcc"),
		InReplyTo: messageIDs(h.get("in-reply-to")),
	}
	if date, err := mail.ParseDate(h.get("date")); err == nil {
		envelope.Date = date
	}
	id := h.get("message-id")
	if ids := messageIDs(id); len(ids) > 0 {
		id = ids[0]
	}
	envelope.MessageID = id
	return envelope
}

// messageIDs returns everything in angle brackets.
func messageIDs(value string) []string {
	var ids []string
	for {
		_, after, _ := strings.Cut(value, "<")
		id, rest, found := strings.Cut(after, ">")
		if !found {
			return ids
		}
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
		value = rest
	}
}

// addressParser reads a list of addresses. It never gives up: whoever wrote a
// broken one should still be seen.
type addressParser struct {
	addresses []Address
	// text is what stands outside of brackets, comment and angle what is in
	// them.
	text           strings.Builder
	comment, angle string
	hasAngle       bool
	hasAt          bool
	inGroup        bool
}

// parseAddresses reads a list like `Alice <alice@example.com>, bob@example.com`.
func parseAddresses(list string) []Address {
	var p addressParser
	// A bracket that is never closed is a character like others, and so are all
	// that follow. Looking for the end of each would take forever.
	open := map[byte]bool{}
	for i := 0; i < len(list); i++ {
		char := list[i]
		if (char == '"' || char == '(' || char == '<') && !open[char] {
			if length := closed(list[i:]); length > 0 {
				p.bracket(list[i : i+length])
				i += length - 1
				continue
			}
			open[char] = true
		}
		switch {
		case char == ',':
			p.finish()
		case char == ';':
			p.finish()
			p.endGroup()
		case char == ':' && !p.inGroup && !p.hasAngle && !p.hasAt:
			p.addresses = append(p.addresses, Address{Mailbox: orElse(strings.TrimSpace(p.text.String()), noMailbox)})
			p.inGroup = true
			p.text.Reset()
		default:
			p.hasAt = p.hasAt || char == '@'
			p.text.WriteByte(char)
		}
	}
	p.finish()
	p.endGroup()
	return p.addresses
}

// closed returns the length of the quoted text, comment or address in angle
// brackets at the beginning, or 0 when it has no end.
func closed(text string) int {
	depth := 0
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] == '\\' && text[0] != '<':
			i++
		case text[0] == '"':
			if i > 0 && text[i] == '"' {
				return i + 1
			}
		case text[0] == '<':
			if text[i] == '>' {
				return i + 1
			}
		case text[i] == '(':
			depth++
		case text[i] == ')':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

// bracket takes quoted text, a comment or an address in angle brackets.
func (p *addressParser) bracket(text string) {
	switch inner := text[1 : len(text)-1]; text[0] {
	case '"':
		unquoted, _ := unquote(text)
		p.text.WriteString(unquoted)
	case '(':
		p.comment = strings.TrimSpace(inner)
	default:
		p.angle, p.hasAngle = inner, true
	}
}

// finish adds the address that ends here.
func (p *addressParser) finish() {
	name, address := strings.TrimSpace(p.text.String()), p.angle
	if !p.hasAngle {
		if strings.Contains(name, "@") || !strings.Contains(name, " ") {
			name, address = p.comment, name
		}
	}
	if name != "" || address != "" {
		// A route in front of the address, "@relay:alice@example.com".
		if _, behind, found := strings.Cut(address, ":"); found && address[0] == '@' {
			address = behind
		}
		address = strings.ReplaceAll(address, " ", "")
		mailbox, host := address, ""
		if at := strings.LastIndexByte(address, '@'); at >= 0 {
			mailbox, host = address[:at], address[at+1:]
		}
		p.addresses = append(p.addresses, Address{Name: name, Mailbox: orElse(mailbox, noMailbox), Host: orElse(host, noHost)})
	}
	p.text.Reset()
	p.comment, p.angle, p.hasAngle, p.hasAt = "", "", false, false
}

func (p *addressParser) endGroup() {
	if p.inGroup {
		p.addresses = append(p.addresses, Address{})
		p.inGroup = false
	}
}

func orElse(text, other string) string {
	if text == "" {
		return other
	}
	return text
}
