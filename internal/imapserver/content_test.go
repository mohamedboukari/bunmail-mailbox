package imapserver

import (
	"bytes"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/mohamedboukari/bunmail-mailbox/internal/messages"
)

// lines joins with proper line ends.
func lines(line ...string) string { return strings.Join(line, "\r\n") }

// forwarded has a text, a picture and a whole message inside.
var forwarded = lines(
	"From: =?windows-1252?Q?Jos=E9?= <jose@example.com>",
	"To: Alice <alice@example.com>, team: bob@example.com;",
	"Subject: =?utf-8?Q?caf=C3=A9?=",
	" again",
	"Date: Thu, 24 Dec 2026 10:00:00 +0100",
	"Message-ID: <1@example.com>",
	"In-Reply-To: <0@example.com>",
	"Content-Type: multipart/mixed; boundary=\"b\"",
	"",
	"--b",
	"Content-Type: text/plain; charset=utf-8",
	"Content-Transfer-Encoding: 8bit",
	"",
	"h\xc3\xa9",
	"bye",
	"--b",
	"Content-Type: image/png; name=a.png",
	"Content-Transfer-Encoding: base64",
	"Content-Disposition: attachment; filename=\"a \\\"b\\\".png\"",
	"Content-ID: <p1>",
	"Content-Language: en, de",
	"",
	"QUJD",
	"--b",
	"Content-Type: message/rfc822",
	"",
	"From: bob@example.com",
	"Subject: inner",
	"",
	"hello",
	"--b--",
	"",
)

func TestFetchDetails(t *testing.T) {
	t.Parallel()

	mail := startMail(t)
	mail.receive(t, "inb_1", forwarded, time.Now(), mail.aliceID)
	mail.receive(t, "inb_2", "Subject: plain\r\n\r\none\r\ntwo", time.Now(), mail.aliceID)
	mail.alice("SELECT INBOX")

	const (
		jose     = `(("=?windows-1252?Q?Jos=E9?=" NIL "jose" "example.com"))`
		bob      = `((NIL NIL "bob" "example.com"))`
		envelope = `("Thu, 24 Dec 2026 10:00:00 +0100" "=?utf-8?Q?caf=C3=A9?= again" ` + jose + " " + jose + " " + jose +
			` (("Alice" NIL "alice" "example.com") (NIL NIL "team" NIL) (NIL NIL "bob" "example.com") (NIL NIL NIL NIL)) NIL NIL "<0@example.com>" "<1@example.com>")`
		inner = `(NIL "inner" ` + bob + " " + bob + " " + bob + " NIL NIL NIL NIL NIL)"
	)
	header, _, _ := strings.Cut(forwarded, "\r\n\r\n")
	headerLines := strings.Split(header+"\r\n\r\n)", "\r\n")
	// section is the answer for one part of the message.
	section := func(name, content string) []string {
		first := "* 5 FETCH (" + name + " {" + strconv.Itoa(len(content)) + "}"
		return append(append([]string{first}, strings.Split(content+")", "\r\n")...), fetched)
	}
	check(t, mail.alice, []exchange{
		{"FETCH 5 ENVELOPE", []string{"* 5 FETCH (ENVELOPE " + envelope + ")", fetched}},
		{"FETCH 5 BODY", []string{
			`* 5 FETCH (BODY (("text" "plain" ("charset" "utf-8") NIL NIL "8bit" 8 1)` +
				`("image" "png" ("name" "a.png") "<p1>" NIL "base64" 4)` +
				`("message" "rfc822" NIL NIL NIL "7bit" 46 ` + inner + ` ("text" "plain" NIL NIL NIL "7bit" 5 0) 3) "mixed"))`, fetched,
		}},
		{"FETCH 5 BODYSTRUCTURE", []string{
			`* 5 FETCH (BODYSTRUCTURE (("text" "plain" ("charset" "utf-8") NIL NIL "8bit" 8 1 NIL NIL NIL NIL)` +
				`("image" "png" ("name" "a.png") "<p1>" NIL "base64" 4 NIL ("attachment" ("filename" "a \"b\".png")) ("en" "de") NIL)` +
				`("message" "rfc822" NIL NIL NIL "7bit" 46 ` + inner + ` ("text" "plain" NIL NIL NIL "7bit" 5 0 NIL NIL NIL NIL) 3 NIL NIL NIL NIL) "mixed" ("boundary" "b") NIL NIL NIL))`, fetched,
		}},

		{"FETCH 5 BODY.PEEK[HEADER]", append(append([]string{"* 5 FETCH (BODY[HEADER] {" + strconv.Itoa(len(header)+4) + "}"}, headerLines...), fetched)},
		{"FETCH 5 RFC822.HEADER", append(append([]string{"* 5 FETCH (RFC822.HEADER {" + strconv.Itoa(len(header)+4) + "}"}, headerLines...), fetched)},
		{"FETCH 5 BODY.PEEK[TEXT]<0.12>", section("BODY[TEXT]<0>", "--b\r\nContent")},
		{"FETCH 5 BODY.PEEK[HEADER.FIELDS (SUBJECT message-id Missing)]", section(`BODY[HEADER.FIELDS ("SUBJECT" "message-id" "Missing")]`,
			"Subject: =?utf-8?Q?caf=C3=A9?=\r\n again\r\nMessage-ID: <1@example.com>\r\n\r\n")},
		{"FETCH 5 BODY.PEEK[HEADER.FIELDS.NOT (From To Date Message-ID In-Reply-To Content-Type)]", section(
			`BODY[HEADER.FIELDS.NOT ("From" "To" "Date" "Message-ID" "In-Reply-To" "Content-Type")]`, "Subject: =?utf-8?Q?caf=C3=A9?=\r\n again\r\n\r\n")},

		{"FETCH 5 BODY.PEEK[1]", section("BODY[1]", "h\xc3\xa9\r\nbye")},
		{"FETCH 5 BODY.PEEK[1.MIME]", section("BODY[1.MIME]", "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")},
		{"FETCH 5 BODY.PEEK[2]<1.2>", section("BODY[2]<1>", "UJ")},
		{"FETCH 5 BODY.PEEK[3]", section("BODY[3]", "From: bob@example.com\r\nSubject: inner\r\n\r\nhello")},
		{"FETCH 5 BODY.PEEK[3.HEADER]", section("BODY[3.HEADER]", "From: bob@example.com\r\nSubject: inner\r\n\r\n")},
		{"FETCH 5 BODY.PEEK[3.HEADER.FIELDS (Subject)]", section(`BODY[3.HEADER.FIELDS ("Subject")]`, "Subject: inner\r\n\r\n")},
		{"FETCH 5 BODY.PEEK[3.TEXT]", section("BODY[3.TEXT]", "hello")},
		{"FETCH 5 BODY.PEEK[3.1]", section("BODY[3.1]", "hello")},
		{"FETCH 5 (BODY.PEEK[2] BODY.PEEK[3.1])", []string{"* 5 FETCH (BODY[2] {4}", "QUJD BODY[3.1] {5}", "hello)", fetched}},

		// What does not exist is empty.
		{"FETCH 5 BODY.PEEK[4]", section("BODY[4]", "")},
		{"FETCH 5 BODY.PEEK[1.1]", section("BODY[1.1]", "")},
		{"FETCH 5 BODY.PEEK[1.HEADER]", section("BODY[1.HEADER]", "")},
		{"FETCH 5 BODY.PEEK[MIME]", section("BODY[MIME]", "")},

		{"FETCH 6 BODY.PEEK[1]", []string{"* 6 FETCH (BODY[1] {8}", "one", "two)", fetched}},
		{"FETCH 6 RFC822.TEXT", []string{`* 6 FETCH (FLAGS (\Seen) RFC822.TEXT {8}`, "one", "two)", fetched}},
		{"FETCH 6 (ENVELOPE BODYSTRUCTURE)", []string{
			`* 6 FETCH (ENVELOPE (NIL "plain" NIL NIL NIL NIL NIL NIL NIL NIL) BODYSTRUCTURE ("text" "plain" NIL NIL NIL "7bit" 8 1 NIL NIL NIL NIL))`, fetched,
		}},
		{"FETCH 1 ENVELOPE", []string{corrupted}},
		{"FETCH 1 BODYSTRUCTURE", []string{corrupted}},
	})
	if got := mail.alice("FETCH 5 FULL")[0]; !strings.HasPrefix(got, "* 5 FETCH (FLAGS () INTERNALDATE ") || !strings.Contains(got, " ENVELOPE (") || !strings.Contains(got, " BODY (") {
		t.Errorf("FULL = %q", got)
	}
}

// TestBrokenMessages reads messages that break the rules, with the client of
// the library, which has to understand every answer.
func TestBrokenMessages(t *testing.T) {
	t.Parallel()

	const multipart = "Content-Type: multipart/mixed; boundary=b"
	nested := strings.Repeat("Content-Type: message/rfc822\r\n\r\n", 5000)
	attachment := make([]byte, 0, 1<<16)
	for i := range 1 << 16 {
		attachment = append(attachment, byte(i*i>>8+i))
	}
	tests := []struct {
		name, raw string
		// want is the content of a part.
		part      []int
		mediaType string
		want      string
	}{
		{"broken line in the header", "From x\r\nnonsense\r\nSubject: s\r\nContent-Type: text/html\r\n\r\nbody", []int{1}, "text/html", "body"},
		{"bare line ends", "Subject: s\n" + multipart + "\n\n--b\n\na\nb\r\n--b\n\nc\n--b--\n", []int{1}, "text/plain", "a\nb"},
		{"multipart without parts", "Subject: s\r\n" + multipart + "\r\n\r\nbody\r\n", []int{1}, "text/plain", "body\r\n"},
		{"multipart without boundary", "Subject: s\r\nContent-Type: multipart/mixed\r\n\r\nbody\r\n", []int{1}, "text/plain", "body\r\n"},
		{"deep nesting", "Subject: s\r\n" + nested + "end", []int{1}, "message/rfc822", nested[32:] + "end"},
		{"8-bit attachment", "Subject: s\r\n" + multipart + "\r\n\r\n--b\r\nContent-Type: application/zip\r\nContent-Transfer-Encoding: binary\r\n\r\n" + string(attachment) + "\r\n--b--", []int{1}, "application/zip", string(attachment)},
		{"other characters in the names", "Subject: s\r\nFrom: \x01caf\xe9 \"<a\xe9@b>\r\nContent-Type: a/b; name=\"caf\xe9\x02\"\r\nContent-Disposition: x; a=\"\"\r\n\r\nbody", []int{1}, "a/b", "body"},
		{"nothing but a subject", "Subject: s", []int{1}, "text/plain", ""},
	}

	mail := startMail(t)
	for i, tt := range tests {
		mail.receive(t, "inb_"+strconv.Itoa(i), tt.raw, time.Now(), mail.aliceID)
	}
	client := dial(t, mail.address)
	if err := client.Login("alice@example.com", mail.passwords["alice@example.com"]).Wait(); err != nil {
		t.Fatalf("log in: %v", err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("select: %v", err)
	}
	for i, tt := range tests {
		whole, part := &imap.FetchItemBodySection{}, &imap.FetchItemBodySection{Part: tt.part}
		answer, err := client.Fetch(imap.SeqSetNum(uint32(i+5)), &imap.FetchOptions{
			Envelope: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}, BodySection: []*imap.FetchItemBodySection{whole, part},
		}).Collect()
		if err != nil || len(answer) != 1 {
			t.Fatalf("%s: %d answers, %v", tt.name, len(answer), err)
		}
		got := answer[0]
		if got.Envelope.Subject != "s" {
			t.Errorf("%s: subject = %q", tt.name, got.Envelope.Subject)
		}
		mediaType := ""
		got.BodyStructure.Walk(func(path []int, found imap.BodyStructure) bool {
			if slices.Equal(path, tt.part) {
				mediaType = found.MediaType()
			}
			return true
		})
		if mediaType != tt.mediaType {
			t.Errorf("%s: part %v is %q, want %q", tt.name, tt.part, mediaType, tt.mediaType)
		}
		if !bytes.Equal(got.FindBodySection(whole), []byte(tt.raw)) || string(got.FindBodySection(part)) != tt.want {
			t.Errorf("%s: other bytes: %.100q", tt.name, got.FindBodySection(part))
		}
	}
	mail.noProblems(t)
}

// brokenDisk fails when it is read.
type brokenDisk struct{}

func (brokenDisk) ReadAt([]byte, int64) (int, error) { return 0, errors.New("disk is broken") }

func (brokenDisk) Close() error { return nil }

// counted counts what is read of a message.
type counted struct {
	messages.Raw
	read int64
}

func (c *counted) ReadAt(p []byte, offset int64) (int, error) {
	n, err := c.Raw.ReadAt(p, offset)
	c.read += int64(n)
	return n, err
}

func TestDetailsFromTheDisk(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_, stored := startFake(t, listener, 1<<20, brokenDisk{})
	send := talk(t, listener.Addr().String(), testAddress, testPassword)
	send("SELECT INBOX")
	for _, item := range []string{"ENVELOPE", "BODYSTRUCTURE", "BODY[HEADER]", "BODY[1]"} {
		if got := send("FETCH 1 " + item); len(got) != 1 || !strings.HasPrefix(got[0], "a NO [UNAVAILABLE] ") {
			t.Errorf("%s = %q, want UNAVAILABLE", item, got)
		}
	}

	// A list of messages needs only the beginning of each.
	raw := &counted{Raw: headerThen{endless{t, 1 << 20}}}
	stored.set(func(f *fakeMessages) { f.raw = raw })
	if got := send("FETCH 1 (ENVELOPE BODY.PEEK[HEADER.FIELDS (Subject)])"); !strings.Contains(got[0], `"hi"`) {
		t.Errorf("FETCH = %q", got)
	}
	if raw.read > 10_000 {
		t.Errorf("read %d bytes for a header", raw.read)
	}
}

// headerThen has a short header in front of an endless body.
type headerThen struct{ endless }

func (h headerThen) ReadAt(p []byte, offset int64) (int, error) {
	const header = "Subject: hi\r\n\r\n"
	n, err := h.endless.ReadAt(p, offset)
	if offset < int64(len(header)) {
		copy(p[:n], header[offset:])
	}
	return n, err
}
