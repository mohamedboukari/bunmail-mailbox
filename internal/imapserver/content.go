package imapserver

import (
	"bytes"
	"io"
	"math"

	"github.com/emersion/go-imap/v2"

	"github.com/mohamedboukari/bunmail-mailbox/internal/rfc822"
)

// maxHeaderText is how much text from headers is kept in memory for one message.
// Everything else is read from the disk while it is sent.
const maxHeaderText = 1 << 20

// errTooMuchHeader answers a FETCH that asks for more than maxHeaderText.
var errTooMuchHeader = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeLimit,
	Text: "Too many header fields in one command, please ask for less",
}

// content is what a FETCH needs from the raw bytes of a message. Our own parser
// finds it, because the one of the library fails on broken mail, which is
// common, and takes gigabytes for some messages made for it.
type content struct {
	envelope  *imap.Envelope
	structure imap.BodyStructure
	// sections are the ones that were asked for, in the same order.
	sections []*io.SectionReader
}

// readContent looks into a message. It reads all of it only when its parts
// matter, which a list of messages does not need.
func readContent(raw io.ReaderAt, size int64, options *imap.FetchOptions) (content, error) {
	message := io.NewSectionReader(raw, 0, size)
	var header *rfc822.Header
	var parts *rfc822.Part
	var err error
	if options.Envelope || needsHeader(options.BodySection) {
		if header, err = rfc822.ReadHeader(io.NewSectionReader(message, 0, size)); err != nil {
			return content{}, err
		}
	}
	if options.BodyStructure != nil || needsParts(options.BodySection) {
		if parts, err = rfc822.Parse(io.NewSectionReader(message, 0, size)); err != nil {
			return content{}, err
		}
	}

	var found content
	if options.Envelope {
		found.envelope = envelope(header.Envelope())
	}
	if options.BodyStructure != nil {
		found.structure = structure(parts)
	}
	left := int64(maxHeaderText)
	for _, section := range options.BodySection {
		reader := message
		switch {
		case len(section.Part) > 0:
			reader, err = partSection(message, parts.Find(section.Part), section)
		case section.Specifier != imap.PartSpecifierNone:
			reader = textSection(message, header, section)
		}
		if err != nil {
			return content{}, err
		}
		if len(section.HeaderFields)+len(section.HeaderFieldsNot) > 0 {
			if left -= reader.Size(); left < 0 {
				return content{}, errTooMuchHeader
			}
		}
		found.sections = append(found.sections, reader)
	}
	return found, nil
}

func needsHeader(sections []*imap.FetchItemBodySection) bool {
	for _, section := range sections {
		if len(section.Part) == 0 && section.Specifier != imap.PartSpecifierNone {
			return true
		}
	}
	return false
}

func needsParts(sections []*imap.FetchItemBodySection) bool {
	for _, section := range sections {
		if len(section.Part) > 0 {
			return true
		}
	}
	return false
}

// partSection returns a section with a part number, such as BODY[2] or
// BODY[2.HEADER]. One that does not exist is empty.
func partSection(message *io.SectionReader, part *rfc822.Part, section *imap.FetchItemBodySection) (*io.SectionReader, error) {
	switch {
	case part == nil:
	case section.Specifier == imap.PartSpecifierNone:
		return between(message, part.Body, part.End), nil
	case section.Specifier == imap.PartSpecifierMIME:
		return between(message, part.Start, part.Body), nil
	case part.Message != nil:
		inner := between(message, part.Message.Start, part.Message.End)
		header, err := rfc822.ReadHeader(between(inner, 0, inner.Size()))
		if err != nil {
			return nil, err
		}
		return textSection(inner, header, section), nil
	}
	return between(message, 0, 0), nil
}

// textSection returns the header of a message, some fields of it, or the body.
func textSection(message *io.SectionReader, header *rfc822.Header, section *imap.FetchItemBodySection) *io.SectionReader {
	switch {
	case section.Specifier == imap.PartSpecifierText:
		return between(message, header.Size, message.Size())
	case len(section.HeaderFields) > 0:
		return inMemory(header.Select(section.HeaderFields, false))
	case len(section.HeaderFieldsNot) > 0:
		return inMemory(header.Select(section.HeaderFieldsNot, true))
	case section.Specifier == imap.PartSpecifierHeader:
		return between(message, 0, header.Size)
	default: // MIME belongs to a part.
		return between(message, 0, 0)
	}
}

func between(message io.ReaderAt, start, end int64) *io.SectionReader {
	return io.NewSectionReader(message, start, end-start)
}

func inMemory(text []byte) *io.SectionReader {
	return io.NewSectionReader(bytes.NewReader(text), 0, int64(len(text)))
}

// structure describes a part for the library, which expects every field that is
// set here: it panics for a multipart without parts or without Extended.
func structure(part *rfc822.Part) imap.BodyStructure {
	var disposition *imap.BodyStructureDisposition
	if part.Disposition != "" {
		disposition = &imap.BodyStructureDisposition{Value: part.Disposition, Params: part.DispositionParams}
	}
	if len(part.Parts) > 0 {
		multipart := &imap.BodyStructureMultiPart{Subtype: part.Subtype, Extended: &imap.BodyStructureMultiPartExt{
			Params: part.Params, Disposition: disposition, Language: part.Language, Location: part.Location,
		}}
		for _, child := range part.Parts {
			multipart.Children = append(multipart.Children, structure(child))
		}
		return multipart
	}

	single := &imap.BodyStructureSinglePart{
		Type: part.Type, Subtype: part.Subtype, Params: part.Params,
		ID: part.ID, Description: part.Description, Encoding: part.Encoding,
		Size:     uint32(min(part.End-part.Body, math.MaxUint32)), //nolint:gosec // It is never negative.
		Extended: &imap.BodyStructureSinglePartExt{Disposition: disposition, Language: part.Language, Location: part.Location},
	}
	switch {
	case part.Message != nil:
		single.MessageRFC822 = &imap.BodyStructureMessageRFC822{
			Envelope: envelope(part.Message.Envelope), BodyStructure: structure(part.Message), NumLines: part.Lines,
		}
	case part.Type == "text":
		single.Text = &imap.BodyStructureText{NumLines: part.Lines}
	}
	return single
}

func envelope(from *rfc822.Envelope) *imap.Envelope {
	return &imap.Envelope{
		Date: from.Date, Subject: from.Subject, InReplyTo: from.InReplyTo, MessageID: from.MessageID,
		From: addresses(from.From), Sender: addresses(from.Sender), ReplyTo: addresses(from.ReplyTo),
		To: addresses(from.To), Cc: addresses(from.Cc), Bcc: addresses(from.Bcc),
	}
}

// addresses returns nil for none, which the library needs to put the sender in
// for a missing Sender and Reply-To.
func addresses(from []rfc822.Address) []imap.Address {
	var list []imap.Address
	for _, address := range from {
		list = append(list, imap.Address(address))
	}
	return list
}
