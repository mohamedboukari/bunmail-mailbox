package rfc822

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// lines joins with proper line ends.
func lines(line ...string) string { return strings.Join(line, "\r\n") }

func parse(t testing.TB, raw string) *Part {
	t.Helper()
	message, err := Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	return message
}

// outline writes a part and its parts in one line: the type, the lines, and the
// body of those without parts.
func outline(raw string, p *Part) string {
	text := p.Type + "/" + p.Subtype
	switch {
	case p.Message != nil:
		return text + "{" + outline(raw, p.Message) + "}"
	case len(p.Parts) > 0:
		var parts []string
		for _, part := range p.Parts {
			parts = append(parts, outline(raw, part))
		}
		return text + "[" + strings.Join(parts, " ") + "]"
	default:
		return fmt.Sprintf("%s:%d:%q", text, p.Lines, raw[p.Body:p.End])
	}
}

func TestParse(t *testing.T) {
	t.Parallel()

	const mixed = "Content-Type: multipart/mixed; boundary=b"
	tests := map[string]struct{ raw, want string }{
		"nothing":        {"", `text/plain:0:""`},
		"only a header":  {"Subject: a\r\n", `text/plain:0:""`},
		"only a body":    {"\r\nhello", `text/plain:0:"hello"`},
		"plain":          {lines("Subject: a", "", "one", "two", ""), `text/plain:2:"one\r\ntwo\r\n"`},
		"bare line ends": {"Subject: a\nContent-Type: text/html\n\none\ntwo", `text/html:1:"one\ntwo"`},
		"parts": {
			lines(mixed, "", "preamble", "--b", "Content-Type: text/html", "", "one", "", "--b", "", "two", "--b--", "epilogue", "--b", "", "ignored"),
			`multipart/mixed[text/html:1:"one\r\n" text/plain:0:"two"]`,
		},
		"parts with bare line ends": {
			strings.ReplaceAll(lines(mixed, "", "--b", "", "one", "two", "--b", "", "three", "--b--", ""), "\r\n", "\n"),
			`multipart/mixed[text/plain:1:"one\ntwo" text/plain:0:"three"]`,
		},
		"no end":                {lines(mixed, "", "--b", "", "one", ""), `multipart/mixed[text/plain:1:"one\r\n"]`},
		"spaces after boundary": {lines(mixed, "", "--b \t", "", "one", "--b-- ", ""), `multipart/mixed[text/plain:0:"one"]`},
		"not a boundary": {
			lines(mixed, "", "--b", "", " --b", "--bb", "--b-", "--", "x--b", "--b--"),
			`multipart/mixed[text/plain:4:" --b\r\n--bb\r\n--b-\r\n--\r\nx--b"]`,
		},
		"parts without a body": {
			lines(mixed, "", "--b", "--b", "", "--b", "Content-Type: text/html", "--b", "Content-Type: text/css", "", "--b", "", "", "--b--"),
			`multipart/mixed[text/plain:0:"" text/plain:0:"" text/html:0:"" text/css:0:"" text/plain:0:""]`,
		},
		"multipart in multipart": {
			lines(mixed, "", "--b", "Content-Type: multipart/alternative; boundary=\"b b\"", "", "--b b", "", "1", "--b b", "", "2", "--b b--", "", "--b", "", "3", "--b--"),
			`multipart/mixed[multipart/alternative[text/plain:0:"1" text/plain:0:"2"] text/plain:0:"3"]`,
		},
		"inner part without its end": {
			lines(mixed, "", "--b", "Content-Type: multipart/alternative; boundary=c", "", "--c", "", "1", "--b", "", "2", "--c", "3", "--b--"),
			`multipart/mixed[multipart/alternative[text/plain:0:"1"] text/plain:2:"2\r\n--c\r\n3"]`,
		},
		"the same boundary inside": {
			lines(mixed, "", "--b", mixed, "", "--b", "", "1", "--b--", "--b", "", "2", "--b--"),
			`multipart/mixed[multipart/mixed[text/plain:0:"1"] text/plain:0:"2"]`,
		},
		"message": {
			lines(mixed, "", "--b", "Content-Type: message/rfc822", "", "Subject: x", mixed+"c", "", "--bc", "", "1", "--b", "", "2"),
			`multipart/mixed[message/rfc822{multipart/mixed[text/plain:0:"1"]} text/plain:0:"2"]`,
		},
		"empty message":        {lines(mixed, "", "--b", "Content-Type: message/rfc822", "", "--b--"), `multipart/mixed[message/rfc822{text/plain:0:""}]`},
		"message as a message": {lines("Content-Type: Message/RFC822", "", "Subject: x", "", "1"), `message/rfc822{text/plain:0:"1"}`},
		"digest": {
			lines("Content-Type: multipart/digest; boundary=b", "", "--b", "", "Subject: x", "", "1", "--b", "Content-Type: text/plain", "", "2", "--b--"),
			`multipart/digest[message/rfc822{text/plain:0:"1"} text/plain:0:"2"]`,
		},

		"digest with a broken type": {
			lines("Content-Type: multipart/digest; boundary=b", "", "--b", "Content-Type: x", "", "1"), `multipart/digest[text/plain:0:"1"]`,
		},
		// The second half of the line is not the start of one.
		"boundary in a long line": {
			lines(mixed, "", "--b", "", strings.Repeat("x", bufferSize)+"--b"),
			`multipart/mixed[text/plain:0:"` + strings.Repeat("x", bufferSize) + `--b"]`,
		},

		// What cannot be taken apart is still there to read.
		"multipart without boundary": {lines("Content-Type: multipart/mixed", "", "--b", "", "1"), `text/plain:2:"--b\r\n\r\n1"`},
		"multipart without parts":    {lines(mixed, "", "hello"), `text/plain:0:"hello"`},
		"multipart ended at once":    {lines(mixed, "", "--b--", "hello"), `text/plain:1:"--b--\r\nhello"`},
		"encoded multipart":          {lines(mixed, "Content-Transfer-Encoding: base64", "", "--b", "", "1"), `application/octet-stream:2:"--b\r\n\r\n1"`},
		"encoded message":            {lines("Content-Type: message/rfc822", "Content-Transfer-Encoding: base64", "", "QQ=="), `application/octet-stream:0:"QQ=="`},
		"unknown encoding":           {lines(mixed, "Content-Transfer-Encoding: @", "", "--b", "", "1"), `multipart/mixed[text/plain:0:"1"]`},

		"broken line in the header":    {lines("Received", "Content-Type: text/html", "", "1"), `text/html:0:"1"`},
		"mbox line":                    {lines("From alice@example.com Thu Dec 24 10:00:00 2026", "Content-Type: text/html", "", "1"), `text/html:0:"1"`},
		"continuation at the start":    {lines(" Content-Type: text/css", "Content-Type: text/html", "", "1"), `text/html:0:"1"`},
		"space before the colon":       {lines("Content-Type : text/html", "", "1"), `text/html:0:"1"`},
		"type over two lines":          {lines("content-TYPE:", "\ttext/HTML;", " charset=x", "", "1"), `text/html:0:"1"`},
		"type without subtype":         {lines("Content-Type: text", "", "1"), `text/plain:0:"1"`},
		"type that is none":            {lines("Content-Type: a b/c;", "", "1"), `text/plain:0:"1"`},
		"type with a forbidden letter": {lines("Content-Type: image/\"png\"", "", "1"), `text/plain:0:"1"`},
	}
	for name, tt := range tests {
		message := parse(t, tt.raw)
		if got := outline(tt.raw, message); got != tt.want {
			t.Errorf("%s\n got %s\nwant %s", name, got, tt.want)
		}
		wantValid(t, message, int64(len(tt.raw)))

		// The same with the smallest reads possible.
		slow, err := Parse(iotest.OneByteReader(strings.NewReader(tt.raw)))
		if err != nil || !reflect.DeepEqual(slow, message) {
			t.Errorf("%s: another result when read slowly (%v)", name, err)
		}
	}
}

// wantValid checks what must be true for every message.
func wantValid(t testing.TB, message *Part, size int64) {
	t.Helper()
	count := 0
	var check func(p *Part, from, to int64, depth int)
	check = func(p *Part, from, to int64, depth int) {
		count++
		if p.Start < from || p.Body < p.Start || p.End < p.Body || p.End > to {
			t.Fatalf("part %+v is not in %d:%d", p, from, to)
		}
		if p.Lines < 0 || p.Lines > p.End-p.Body || depth > maxDepth {
			t.Fatalf("part %+v has %d lines at depth %d", p, p.Lines, depth)
		}
		if !isToken(p.Type) || !isToken(p.Subtype) || !isToken(p.Encoding) {
			t.Fatalf("type %q/%q, encoding %q", p.Type, p.Subtype, p.Encoding)
		}
		if (p.Type == "multipart") != (len(p.Parts) > 0) || p.isRFC822() != (p.Message != nil) {
			t.Fatalf("%s/%s with %d parts, message %v", p.Type, p.Subtype, len(p.Parts), p.Message)
		}
		if p.Message != nil {
			if p.Message.Envelope == nil || p.Message.Start != p.Body || p.Message.End != p.End {
				t.Fatalf("message %+v in %+v", p.Message, p)
			}
			check(p.Message, p.Body, p.End, depth+1)
		}
		from = p.Body
		for _, part := range p.Parts {
			check(part, from, p.End, depth+1)
			from = part.End
		}
	}
	check(message, 0, size, 1)
	if message.Start != 0 || message.End != size || count > maxParts {
		t.Fatalf("message = %+v of %d bytes with %d parts", message, size, count)
	}
}

func TestParseDetails(t *testing.T) {
	t.Parallel()

	raw := lines(
		`Content-Type: IMAGE/Png; name=my file (1).png; charset=us-ascii (plain); x="a\"b\\c\d; e" junk; y; =z; name=other; empty=`,
		"Content-Transfer-Encoding: BASE64 (sure)",
		"Content-ID: <1@example.com>",
		"Content-Description: a\tpicture",
		"Content-Disposition: Attachment;\r\n filename*0*=utf-8''%E2%82;\r\n filename*1=\"x.png\"",
		"Content-Language: en, , de",
		"Content-Location: http://example.com/\r\n a.png",
		"", "x")
	got := parse(t, raw)
	want := &Part{
		Body: int64(len(raw) - 1), End: int64(len(raw)), Type: "image", Subtype: "png",
		Params:   map[string]string{"name": "my file (1).png", "charset": "us-ascii", "x": `a"b\c\d; e`, "empty": ""},
		Encoding: "base64", ID: "<1@example.com>", Description: "a picture", Disposition: "attachment",
		DispositionParams: map[string]string{"filename*0*": "utf-8''%E2%82", "filename*1": "x.png"},
		Language:          []string{"en", "de"}, Location: "http://example.com/a.png",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("\n got %+v\nwant %+v", got, want)
	}

	for value, want := range map[string]map[string]string{
		`a/b; name="no end; x=y`:       {"name": "no end; x=y"},
		`a/b; name="x\`:                {"name": `x\`},
		"a/b; name=caf\xe9":            {"name": "café"},
		"a/b; name=café":               {"name": "café"},
		"a/b; name=a\x00b; x = 1 ":     {"name": "ab", "x": "1"},
		"a/b; NAME=x":                  {"name": "x"},
		"multipart/a; boundary=b; x=y": {"x": "y"},
		"a/b;":                         nil,
		"a/b; x":                       nil,
	} {
		if got := parse(t, "Content-Type: "+value+"\n\n"); !maps.Equal(got.Params, want) {
			t.Errorf("%q: params = %q, want %q", value, got.Params, want)
		}
	}
}

func TestFind(t *testing.T) {
	t.Parallel()

	raw := lines(
		"Content-Type: multipart/mixed; boundary=a", "",
		"--a", "", "text",
		"--a", "Content-Type: message/rfc822", "", "Subject: alone", "", "alone",
		"--a", "Content-Type: message/rfc822", "", "Content-Type: multipart/mixed; boundary=b", "", "--b", "", "inner", "--b--",
		"--a", "Content-Type: multipart/mixed; boundary=c", "", "--c", "", "deep", "--c--",
		"--a--")
	tests := []struct {
		raw    string
		number []int
		want   string
	}{
		{raw, []int{1}, "text"},
		{raw, []int{2}, "Subject: alone\r\n\r\nalone"},
		{raw, []int{2, 1}, "alone"},
		{raw, []int{3, 1}, "inner"},
		{raw, []int{4, 1}, "deep"},
		{raw, []int{0}, ""},
		{raw, []int{5}, ""},
		{raw, []int{-1}, ""},
		{raw, []int{1, 1}, ""},
		{raw, []int{2, 2}, ""},
		{raw, []int{2, 1, 1}, ""},
		{raw, []int{3, 2}, ""},
		{"\r\nplain", []int{1}, "plain"},
		{"\r\nplain", []int{2}, ""},
		{"\r\nplain", []int{1, 1}, ""},
		{"Content-Type: message/rfc822\r\n\r\n\r\nx", []int{1}, "\r\nx"},
		{"Content-Type: message/rfc822\r\n\r\n\r\nx", []int{1, 1}, "x"},
	}
	for _, tt := range tests {
		got := ""
		if part := parse(t, tt.raw).Find(tt.number); part != nil {
			got = tt.raw[part.Body:part.End]
		}
		if got != tt.want {
			t.Errorf("Find(%v) = %q, want %q", tt.number, got, tt.want)
		}
	}
	if part := parse(t, raw).Find(nil); part.End != int64(len(raw)) {
		t.Errorf("Find(nil) = %+v, want the message", part)
	}
}

// TestLimits has messages made to be expensive. The time limit is far above what
// a slow machine needs with the race detector, and far below what they take when
// the work grows faster than the message.
func TestLimits(t *testing.T) {
	t.Parallel()

	const size = 1 << 20
	var nested strings.Builder
	for i := range 20_000 {
		fmt.Fprintf(&nested, "Content-Type: multipart/mixed; boundary=b%d\n\n--b%d\n", i, i)
	}
	tests := map[string]string{
		"messages in messages":     strings.Repeat("Content-Type: message/rfc822\n\n", size/30),
		"multiparts in multiparts": nested.String(),
		"many parts":               "Content-Type: multipart/mixed; boundary=b\n\n" + strings.Repeat("--b\n\n", size/5),
		"a digest":                 "Content-Type: multipart/digest; boundary=b\n\n" + strings.Repeat("--b\n\n", size/5),
		"lines like boundaries":    nested.String()[:5000] + "\n\n" + strings.Repeat("--\n", size/3),
		"one long line":            "Content-Type: multipart/mixed; boundary=b\n\n--b\n\n" + strings.Repeat("--b ", size/4),
		"a long header":            strings.Repeat("To: a,\n", size/7),
		"many addresses":           "Content-Type: message/rfc822\n\nTo: " + strings.Repeat("a,", size/2),
		"open quotes":              "Content-Type: message/rfc822\n\nTo: " + strings.Repeat(`"\`, maxHeader/2),
		"open comments":            "Content-Type: message/rfc822\n\nTo: " + strings.Repeat("(", maxHeader),
		"open angles":              "Content-Type: message/rfc822\n\nTo: " + strings.Repeat("<", maxHeader),
		"open groups":              "Content-Type: message/rfc822\n\nTo: " + strings.Repeat("a", 100_000) + "@" + strings.Repeat(":", 150_000),
		"many parameters":          "Content-Type: a/b" + strings.Repeat(";a=\"", size/4),
	}
	for name, raw := range tests {
		begin := time.Now()
		message := parse(t, raw)
		if took := time.Since(begin); took > 20*time.Second {
			t.Errorf("%s took %v", name, took)
		}
		wantValid(t, message, int64(len(raw)))
	}

	// The part that is not opened any more has the rest.
	deepest, depth := parse(t, tests["multiparts in multiparts"]), 1
	for ; len(deepest.Parts) > 0; depth++ {
		deepest = deepest.Parts[0]
	}
	if depth != maxDepth || deepest.End != int64(nested.Len()) || deepest.Type != "text" {
		t.Errorf("depth = %d, deepest = %+v", depth, deepest)
	}
	// Only so much is kept of all headers together.
	long := "--b\nContent-Type: text/html\nX: " + strings.Repeat("x", maxHeader) + "\n\n"
	headers := parse(t, "Content-Type: multipart/mixed; boundary=b\n\n"+strings.Repeat(long, 6))
	if first, last := headers.Parts[0], headers.Parts[5]; first.Subtype != "html" || last.Subtype != "plain" {
		t.Errorf("first part = %s, last = %s", first.Subtype, last.Subtype)
	}
	many := parse(t, tests["many parts"])
	if last := many.Parts[len(many.Parts)-1]; len(many.Parts) != maxParts-1 || last.End != many.End {
		t.Errorf("%d parts, last = %+v", len(many.Parts), last)
	}
}

func TestReadHeader(t *testing.T) {
	t.Parallel()

	const fields = "Subject: a\r\n b\r\nTO: x\r\nbroken\r\n more\r\nSubject : second\nX-Last:"
	raw := fields + " 1\r\n\r\nSubject: body"
	header, err := ReadHeader(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ReadHeader() error = %v", err)
	}
	if want := int64(len(raw) - len("Subject: body")); header.Size != want {
		t.Errorf("Size = %d, want %d", header.Size, want)
	}
	tests := []struct {
		names []string
		not   bool
		want  string
	}{
		{[]string{"SUBJECT", "missing"}, false, "Subject: a\r\n b\r\nSubject : second\n\r\n"},
		{[]string{"x-last", "to"}, false, "TO: x\r\nX-Last: 1\r\n\r\n"},
		{[]string{"missing"}, false, "\r\n"},
		{[]string{"Subject"}, true, "TO: x\r\nbroken\r\n more\r\nX-Last: 1\r\n\r\n"},
	}
	for _, tt := range tests {
		if got := string(header.Select(tt.names, tt.not)); got != tt.want {
			t.Errorf("Select(%q, %t) = %q, want %q", tt.names, tt.not, got, tt.want)
		}
	}

	header, err = ReadHeader(strings.NewReader("two words: 1\n\n"))
	if err != nil {
		t.Fatalf("ReadHeader() error = %v", err)
	}
	if got := string(header.Select([]string{"two words"}, false)); got != "\r\n" {
		t.Errorf("Select() = %q for a line that is no field", got)
	}
	// The end of a line as long as the buffer is not an empty line.
	full := "A: " + strings.Repeat("x", 4096-3) + "\nB: 1\n\n"
	if header, err = ReadHeader(strings.NewReader(full)); err != nil || header.Size != int64(len(full)) {
		t.Errorf("Size = %d, %v, want %d", header.Size, err, len(full))
	}

	// Without an empty line, and cut in the middle of a field.
	header, err = ReadHeader(strings.NewReader(fields))
	if err != nil || header.Size != int64(len(fields)) {
		t.Errorf("ReadHeader() = %+v, %v", header, err)
	}
	if got := string(header.Select([]string{"x-last"}, false)); got != "X-Last:\r\n\r\n" {
		t.Errorf("Select() = %q", got)
	}

	// The size is right even when not all of it is looked at.
	long := "A: " + strings.Repeat("x", 2*maxHeader) + "\r\nB: 1\r\n\r\n"
	header, err = ReadHeader(strings.NewReader(long + "body"))
	if err != nil || header.Size != int64(len(long)) || len(header.raw) != maxHeader {
		t.Errorf("Size = %d, %d bytes kept, %v, want %d and %d", header.Size, len(header.raw), err, len(long), maxHeader)
	}

	// It stops at the end of the header.
	from := strings.NewReader("A: 1\r\n\r\n" + strings.Repeat("x", 1<<20))
	if _, err := ReadHeader(from); err != nil || from.Len() < 1<<20-8192 {
		t.Errorf("read %d bytes of the body, %v", 1<<20-from.Len(), err)
	}
}

func TestReadErrors(t *testing.T) {
	t.Parallel()

	broken := errors.New("disk is broken")
	from := func() io.Reader {
		return io.MultiReader(strings.NewReader("Subject: a\r\n"), iotest.ErrReader(broken))
	}
	if _, err := Parse(from()); !errors.Is(err, broken) {
		t.Errorf("Parse() error = %v", err)
	}
	if _, err := ReadHeader(from()); !errors.Is(err, broken) {
		t.Errorf("ReadHeader() error = %v", err)
	}
}

func TestEnvelope(t *testing.T) {
	t.Parallel()

	header, err := ReadHeader(strings.NewReader(lines(
		"From: Alice <alice@example.com>",
		"Subject: =?windows-1252?Q?caf=E9?=",
		" =?utf-8?Q?x?=",
		"To: a@example.com",
		"To: b@example.com",
		"Date: Thu, 24 Dec 2026 10:00:00 +0100 (CET)",
		"Message-ID: junk <1@example.com> <2@example.com>",
		"In-Reply-To: Your message <a@b> of <> yesterday <c@d> <e",
		"", "")))
	if err != nil {
		t.Fatalf("ReadHeader() error = %v", err)
	}
	got := header.Envelope()
	want := &Envelope{
		Date: got.Date, Subject: "=?windows-1252?Q?caf=E9?= =?utf-8?Q?x?=", MessageID: "1@example.com", InReplyTo: []string{"a@b", "c@d"},
		From: []Address{{"Alice", "alice", "example.com"}}, To: []Address{{"", "a", "example.com"}, {"", "b", "example.com"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("\n got %+v\nwant %+v", got, want)
	}
	if !got.Date.Equal(time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("Date = %v", got.Date)
	}

	header, err = ReadHeader(strings.NewReader("Date: yesterday\nMessage-ID: 1@example.com\nSubject: caf\xe9\n\n"))
	if err != nil {
		t.Fatalf("ReadHeader() error = %v", err)
	}
	if got := header.Envelope(); !reflect.DeepEqual(got, &Envelope{MessageID: "1@example.com", Subject: "café"}) {
		t.Errorf("Envelope() = %+v", got)
	}
}

func TestAddresses(t *testing.T) {
	t.Parallel()

	alice := Address{"", "alice", "example.com"}
	named := Address{"Alice", "alice", "example.com"}
	tests := map[string][]Address{
		"":                              nil,
		" , ,":                          nil,
		"alice@example.com":             {alice},
		"<alice@example.com>":           {alice},
		"Alice <alice@example.com>":     {named},
		`"Alice" <alice@example.com>`:   {named},
		"alice@example.com (Alice)":     {named},
		"Alice < alice @ example.com >": {named},
		"Alice <@relay,@other:alice@example.com>":     {named},
		`"a, \"b\" <c>" <alice@example.com>`:          {{`a, "b" <c>`, "alice", "example.com"}},
		`"a@b" <alice@example.com>`:                   {{"a@b", "alice", "example.com"}},
		`"a@b"@example.com`:                           {{"", "a@b", "example.com"}},
		"alice@example.com, Alice<alice@example.com>": {alice, named},
		"(a (b) c) alice@example.com":                 {{"a (b) c", "alice", "example.com"}},
		"=?utf-8?Q?A?= <alice@example.com>":           {{"=?utf-8?Q?A?=", "alice", "example.com"}},

		"undisclosed-recipients:;":          {{"", "undisclosed-recipients", ""}, {}},
		"Team: alice@example.com, x@y; z@y": {{"", "Team", ""}, alice, {"", "x", "y"}, {}, {"", "z", "y"}},
		"Team: alice@example.com":           {{"", "Team", ""}, alice, {}},
		": alice@example.com;":              {{"", noMailbox, ""}, alice, {}},
		"Team: x: y@z;":                     {{"", "Team", ""}, {"", "x:y", "z"}, {}},
		"a@b:c":                             {{"", "a", "b:c"}},
		"alice@example.com, Team: x@y;":     {alice, {"", "Team", ""}, {"", "x", "y"}, {}},
		"alice@example.com;x@y":             {alice, {"", "x", "y"}},

		// Broken, but somebody wrote it.
		"root":                          {{"", "root", noHost}},
		"Alice Example":                 {{"Alice Example", noMailbox, noHost}},
		"Alice <>":                      {{"Alice", noMailbox, noHost}},
		"Alice <alice>":                 {{"Alice", "alice", noHost}},
		"@example.com":                  {{"", noMailbox, "example.com"}},
		"<alice@>":                      {{"", "alice", noHost}},
		`"Alice <alice@example.com>`:    {{`"Alice`, "alice", "example.com"}},
		"(Alice alice@example.com":      {{"", "(Alicealice", "example.com"}},
		"Alice <alice@example.com, x@y": {{"", "Alice<alice", "example.com"}, {"", "x", "y"}},
	}
	for list, want := range tests {
		if got := parseAddresses(list); !slices.Equal(got, want) {
			t.Errorf("%q\n got %q\nwant %q", list, got, want)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(lines("Content-Type: multipart/mixed; boundary=b", "", "--b", "", "1", "--b", "Content-Type: message/rfc822", "", "To: a:b@c;", "", "2", "--b--", "")))
	f.Add([]byte(lines("From x", "Content-Type: multipart/digest; boundary=\"b\"", " x", "", "--b", "", "From: \"a <b@c>", "", "--b--")))
	f.Add([]byte("Content-Type:message/rfc822\n\nContent-Type:multipart/a;boundary=b\n\n--b\n\n--b\n--b--"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		defer time.AfterFunc(5*time.Second, func() { panic("this message takes too long") }).Stop()
		message, err := Parse(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		wantValid(t, message, int64(len(raw)))
		header, err := ReadHeader(bytes.NewReader(raw))
		if err != nil || header.Size > int64(len(raw)) {
			t.Fatalf("ReadHeader() = %+v, %v", header, err)
		}
		if message.Body != header.Size {
			t.Errorf("the body begins at %d or %d", message.Body, header.Size)
		}
		for _, address := range header.Envelope().To {
			if address.Host == "" && address.Name != "" {
				t.Errorf("address = %q", address)
			}
		}
	})
}
