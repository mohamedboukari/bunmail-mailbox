package bunmail

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Message returns the envelope recipients and the received time of one
// received message.
func (c *Client) Message(ctx context.Context, messageID string) (Message, error) {
	if !id.MatchString(messageID) {
		return Message{}, fmt.Errorf("get message: %w", ErrInvalidID)
	}

	message, err := callJSON[Message](ctx, c, &request{
		method: http.MethodGet,
		path:   []string{"inbound", messageID},
	})
	if err != nil {
		return Message{}, fmt.Errorf("get message: %w", err)
	}
	if message.ID != messageID || !message.usable() {
		return Message{}, fmt.Errorf("get message: id or received time is wrong: %w", ErrBadResponse)
	}
	return message, nil
}

// RawMessage returns one received message exactly as it arrived, byte for
// byte. The bytes must be stored as they are: signatures cover them.
func (c *Client) RawMessage(ctx context.Context, messageID string) ([]byte, error) {
	if !id.MatchString(messageID) {
		return nil, fmt.Errorf("get raw message: %w", ErrInvalidID)
	}

	raw, err := c.do(ctx, &request{
		method:   http.MethodGet,
		path:     []string{"inbound", messageID, "raw"},
		accept:   contentTypeMessage,
		maxBytes: c.maxRawBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("get raw message: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("get raw message: it is empty: %w", ErrBadResponse)
	}
	return raw, nil
}

// usable reports whether the id and the received time can be worked with.
func (m *Message) usable() bool {
	return id.MatchString(m.ID) && !m.ReceivedAt.IsZero()
}

// sinceFormat is ISO 8601 in UTC, down to the milliseconds BunMail compares.
const sinceFormat = "2006-01-02T15:04:05.000Z"

// ReceivedSince lists the messages received after the given time, oldest
// first, at most limit of them (1 to 100). Trashed messages are left out. A
// message received in the same millisecond may be among them.
func (c *Client) ReceivedSince(ctx context.Context, since time.Time, limit int) (Page, error) {
	return c.received(ctx, url.Values{"since": {since.UTC().Format(sinceFormat)}}, limit)
}

// ReceivedAfter lists the messages received after the one with the given id,
// in the same way. BunMail answers 422 with CURSOR_NOT_FOUND once that message
// is gone for good; start again with ReceivedSince.
func (c *Client) ReceivedAfter(ctx context.Context, messageID string, limit int) (Page, error) {
	if !id.MatchString(messageID) {
		return Page{}, fmt.Errorf("list messages: %w", ErrInvalidID)
	}
	page, err := c.received(ctx, url.Values{"after": {messageID}}, limit)
	if err == nil && page.Next == messageID {
		// Following it would ask for the same page for ever.
		return Page{}, fmt.Errorf("list messages: the page repeats itself: %w", ErrBadResponse)
	}
	return page, err
}

// received asks for one page of the list.
func (c *Client) received(ctx context.Context, query url.Values, limit int) (Page, error) {
	query.Set("limit", strconv.Itoa(limit))
	list, err := callAnswer[[]Message](ctx, c, &request{
		method: http.MethodGet,
		path:   []string{"inbound"},
		query:  query,
	})
	if err != nil {
		return Page{}, fmt.Errorf("list messages: %w", err)
	}

	page := Page{Messages: *list.Data}
	for i := range page.Messages {
		if !page.Messages[i].usable() {
			return Page{}, fmt.Errorf("list messages: id or received time is wrong: %w", ErrBadResponse)
		}
	}
	// A BunMail that does not know the cursor sends the newest messages and no
	// nextAfter. Taking that for a last page would skip mail in silence.
	var next *string
	if err := json.Unmarshal(list.Pagination.NextAfter, &next); err != nil {
		return Page{}, fmt.Errorf("list messages: no cursor: %w", ErrBadResponse)
	}
	if next != nil {
		if len(page.Messages) == 0 || page.Messages[len(page.Messages)-1].ID != *next {
			return Page{}, fmt.Errorf("list messages: the cursor is not the last message: %w", ErrBadResponse)
		}
		page.Next = *next
	}
	return page, nil
}
