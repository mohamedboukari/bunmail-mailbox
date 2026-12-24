package bunmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// Limits on every call. The sizes are copied into each Client, so tests can
// lower them.
const (
	// defaultTimeout covers one whole request, the body included.
	defaultTimeout = 60 * time.Second
	// defaultMaxRawBytes is well over BunMail's own limit on a received
	// message (10 MiB).
	defaultMaxRawBytes = 32 << 20
	// defaultMaxJSONBytes counts what is left once shortStrings has dropped the
	// parsed bodies: ids, addresses and names.
	defaultMaxJSONBytes = 8 << 20
	// maxErrorBytes is how much of an error answer is read, only to find its
	// code.
	maxErrorBytes = 64 << 10
	// maxRetryAfterSeconds caps what an answer may ask to wait.
	maxRetryAfterSeconds = 3600
)

// Media types of the two kinds of answers.
const (
	contentTypeJSON    = "application/json"
	contentTypeMessage = "message/rfc822"
)

// Client calls the BunMail API with one admin key. It is safe for concurrent
// use.
type Client struct {
	baseURL      *url.URL
	apiKey       Secret
	http         *http.Client
	maxRawBytes  int64
	maxJSONBytes int64
}

// New returns a Client for the BunMail at baseURL (without /api/v1), checked
// by internal/config.
func New(baseURL, apiKey string) (*Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		// The cause repeats the URL, so it is dropped.
		return nil, errors.New("bunmail base url is not usable")
	}
	return &Client{
		baseURL: parsed,
		apiKey:  Secret(apiKey),
		http: &http.Client{
			Timeout: defaultTimeout,
			// BunMail's API never redirects. Following one could send the
			// admin key somewhere else, for example from https to http.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		maxRawBytes:  defaultMaxRawBytes,
		maxJSONBytes: defaultMaxJSONBytes,
	}, nil
}

// String keeps fmt from printing the fields, the API key among them: fmt does
// not ask an unexported field how it wants to be printed.
func (Client) String() string { return "bunmail.Client" }

// GoString does the same for %#v.
func (Client) GoString() string { return "bunmail.Client" }

// id is the shape of a BunMail id. It becomes part of the request path, so
// slashes, dots and everything else is refused.
var id = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// request describes one call.
type request struct {
	method string
	// path is what follows /api/v1.
	path []string
	// query is added to the path when it is not empty.
	query url.Values
	// body is sent as JSON when it is not nil.
	body any
	// accept is the media type the answer must have.
	accept string
	// maxBytes is the size limit of the answer.
	maxBytes int64
}

// do makes one call and returns the whole answer. Its errors name the cause,
// and never the API key, the request body or the response body.
func (c *Client) do(ctx context.Context, r *request) ([]byte, error) {
	var body io.Reader = http.NoBody
	if r.body != nil {
		encoded, err := json.Marshal(r.body)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}

	target := c.baseURL.JoinPath(append([]string{"api", "v1"}, r.path...)...)
	target.RawQuery = r.query.Encode()
	req, err := http.NewRequestWithContext(ctx, r.method, target.String(), body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey.Reveal())
	req.Header.Set("Accept", r.accept)
	req.Header.Set("User-Agent", "bunmail-mailbox")
	if r.body != nil {
		req.Header.Set("Content-Type", contentTypeJSON)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call bunmail: %w", err)
	}
	defer func() {
		// The answer was read, or is not wanted. A failed close changes
		// nothing for the caller.
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	// A proxy in between can answer 200 with a page of its own. Without this
	// check that page would be stored as the user's mail.
	if got, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || got != r.accept {
		return nil, fmt.Errorf("content type is not %s: %w", r.accept, ErrBadResponse)
	}
	if r.accept == contentTypeJSON {
		return readLimited(&shortStrings{source: resp.Body}, r.maxBytes)
	}
	return readLimited(resp.Body, r.maxBytes)
}

// readLimited reads the whole body, or fails when it is over the limit. An
// answer cut short by the network is an error too, never a shorter result.
func readLimited(body io.Reader, limit int64) ([]byte, error) {
	// One byte over the limit is enough to know.
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read bunmail response: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, nil
}

// errorCode is the shape of BunMail's error codes. Anything else in that
// field is dropped, so no text from outside reaches a log line.
var errorCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// statusError turns an error answer into a StatusError.
func statusError(resp *http.Response) error {
	result := &StatusError{StatusCode: resp.StatusCode}

	// The code is a help, not a promise: an answer without one, or one that
	// is not JSON, is still the same error.
	var body struct {
		Code string `json:"code"`
	}
	if data, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes)); err == nil &&
		json.Unmarshal(data, &body) == nil && errorCode.MatchString(body.Code) {
		result.Code = body.Code
	}

	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		result.RetryAfter = time.Duration(min(seconds, maxRetryAfterSeconds)) * time.Second
	}
	return result
}

// envelope is what BunMail puts around every JSON answer.
type envelope[T any] struct {
	Success bool `json:"success"`
	Data    *T   `json:"data"`
	// Pagination is only there for lists.
	Pagination struct {
		// NextAfter is kept as it is, to tell null from a missing field.
		NextAfter json.RawMessage `json:"nextAfter"`
	} `json:"pagination"`
}

// callJSON makes one call and decodes the data field of the answer into T.
func callJSON[T any](ctx context.Context, c *Client, r *request) (T, error) {
	full, err := callAnswer[T](ctx, c, r)
	if err != nil {
		var zero T
		return zero, err
	}
	return *full.Data, nil
}

// callAnswer makes one call and decodes the whole answer. Its Data is never
// nil.
func callAnswer[T any](ctx context.Context, c *Client, r *request) (envelope[T], error) {
	limited := *r
	limited.accept, limited.maxBytes = contentTypeJSON, c.maxJSONBytes

	raw, err := c.do(ctx, &limited)
	if err != nil {
		return envelope[T]{}, err
	}
	var full envelope[T]
	if err := json.Unmarshal(raw, &full); err != nil {
		// A JSON error can quote the input, so only its kind is kept.
		return envelope[T]{}, fmt.Errorf("body is not the expected json: %w", ErrBadResponse)
	}
	if !full.Success || full.Data == nil {
		return envelope[T]{}, fmt.Errorf("body has no data: %w", ErrBadResponse)
	}
	return full, nil
}
