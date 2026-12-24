package bunmail

import (
	"context"
	"fmt"
	"net/http"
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
	if message.ID != messageID || message.ReceivedAt.IsZero() {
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
