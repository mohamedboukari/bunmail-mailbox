package spam

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	// timeout covers one whole check. rspamd itself gives up on slow lookups
	// after 8 seconds and answers with what it has.
	timeout = 10 * time.Second
	// maxResponseBytes is far over a real answer. rspamd lists the links of a
	// message in it, but only up to a number of its own.
	maxResponseBytes = 8 << 20
	// maxRules is how many rule names a Verdict has.
	maxRules = 20
	// maxRecipients keeps the headers of the request small.
	maxRecipients = 100
	// unknownSender stands for a sending server that BunMail did not name.
	// Without an address rspamd takes one from the Received headers, and the
	// sender writes those. For a local address it skips the checks of the
	// sender and only looks at the content.
	unknownSender = "127.0.0.1"
)

// Actions of rspamd, by what they mean for a mailbox that already has the
// message. Refusing it is no longer possible.
var (
	spamActions = []string{"add header", "rewrite subject", "reject", "quarantine", "discard"}
	hamActions  = []string{"no action", "greylist"}
)

// softReject asks to send the message again later, for example because its
// sender is new. That says nothing about spam, so the score has to.
const softReject = "soft reject"

// Rspamd checks messages with the HTTP API of an rspamd scan worker. It is safe
// for concurrent use.
type Rspamd struct {
	endpoint string
	http     *http.Client
}

// NewRspamd returns an Rspamd for the scan worker at baseURL, checked by
// internal/config.
func NewRspamd(baseURL string) (*Rspamd, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		return nil, errors.New("rspamd url is not usable")
	}
	return &Rspamd{
		endpoint: parsed.JoinPath("checkv2").String(),
		http: &http.Client{
			Timeout: timeout,
			// rspamd never redirects, and the request is somebody's mail.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// answer is the part of rspamd's answer that is used. The rest repeats parts of
// the message, such as its links and addresses.
type answer struct {
	Action     string             `json:"action"`
	Score      *float64           `json:"score"`
	Thresholds map[string]float64 `json:"thresholds"`
	Symbols    map[string]struct {
		Score float64 `json:"score"`
	} `json:"symbols"`
}

// Check asks rspamd about one message. An error means that there is no opinion,
// and never repeats anything of the message.
func (r *Rspamd) Check(ctx context.Context, message *Message) (Verdict, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(message.Raw))
	if err != nil {
		return Verdict{}, fmt.Errorf("build request: %w", err)
	}
	setHeaders(req.Header, message)

	resp, err := r.http.Do(req)
	if err != nil {
		return Verdict{}, fmt.Errorf("call rspamd: %w", err)
	}
	defer func() {
		// The answer was read, or is not wanted.
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return Verdict{}, &StatusError{StatusCode: resp.StatusCode}
	}
	if got, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || got != "application/json" {
		return Verdict{}, fmt.Errorf("content type is not json: %w", ErrBadResponse)
	}

	// A longer answer is cut off, and then it is not valid JSON.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Verdict{}, fmt.Errorf("read rspamd response: %w", err)
	}
	var result answer
	if err := json.Unmarshal(body, &result); err != nil {
		// A JSON error can quote the input, so only its kind is kept.
		return Verdict{}, fmt.Errorf("body is not the expected json: %w", ErrBadResponse)
	}
	return result.verdict()
}

// setHeaders says what is known about the message besides its content.
func setHeaders(header http.Header, message *Message) {
	ip := unknownSender
	if address, err := netip.ParseAddr(message.RemoteIP); err == nil {
		ip = address.String()
	}
	header.Set("IP", ip)
	header.Set("User-Agent", "bunmail-mailbox")
	header.Set("Queue-Id", message.ID)
	for name, value := range map[string]string{"Helo": message.Helo, "From": message.EnvelopeFrom} {
		if usable(value) {
			header.Set(name, value)
		}
	}
	for _, recipient := range message.Recipients[:min(len(message.Recipients), maxRecipients)] {
		if usable(recipient) {
			header.Add("Rcpt", recipient)
		}
	}
}

// usable reports whether a value can be sent as a header. The sender chose it,
// and one bad character would make the whole request fail: a way around the
// check.
func usable(value string) bool {
	return value != "" && !strings.ContainsFunc(value, unicode.IsControl)
}

// verdict turns the answer into a Verdict.
func (a *answer) verdict() (Verdict, error) {
	if a.Score == nil {
		return Verdict{}, fmt.Errorf("body has no score: %w", ErrBadResponse)
	}
	result := Verdict{Score: *a.Score, Rules: a.rules()}
	switch {
	case slices.Contains(spamActions, a.Action):
		result.Spam = true
	case slices.Contains(hamActions, a.Action):
	case a.Action == softReject:
		limit, ok := a.Thresholds["add header"]
		result.Spam = ok && result.Score >= limit
	default:
		return Verdict{}, fmt.Errorf("action is unknown: %w", ErrBadResponse)
	}
	return result, nil
}

// rules returns the names of the rules that changed the score.
func (a *answer) rules() []string {
	names := slices.DeleteFunc(slices.Collect(maps.Keys(a.Symbols)), func(name string) bool { return a.Symbols[name].Score == 0 })
	slices.SortFunc(names, func(x, y string) int {
		return cmp.Or(cmp.Compare(math.Abs(a.Symbols[y].Score), math.Abs(a.Symbols[x].Score)), strings.Compare(x, y))
	})
	return names[:min(len(names), maxRules)]
}
