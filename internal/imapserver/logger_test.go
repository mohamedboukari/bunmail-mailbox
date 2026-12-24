package imapserver

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestLibraryLogger(t *testing.T) {
	t.Parallel()

	other := errors.New("something else")
	tests := []struct {
		format string
		args   []any
		want   string
	}{
		{"panic handling command: %v\n%s", []any{"nil map", "stack"}, "ERROR"},
		{"handling %v command: %v", []any{"IDLE", other}, "ERROR"},
		{"handling %v command: %v", []any{"IDLE", fmt.Errorf("read: %w", net.ErrClosed)}, "DEBUG"},
		{"handling %v command: %v", []any{"IDLE", io.EOF}, "DEBUG"},
		{"handling %v command: %v", []any{"IDLE", io.ErrUnexpectedEOF}, "DEBUG"},
		{"handling %v command: %v", []any{"IDLE", os.ErrDeadlineExceeded}, "DEBUG"},
		{"handling %v command: %v", []any{"IDLE", &net.OpError{Op: "read", Err: syscall.ECONNRESET}}, "DEBUG"},
		{"failed to write greeting: %v", []any{syscall.EPIPE}, "DEBUG"},
		{"failed to write greeting: %v", []any{other}, "WARN"},
		{"failed to read command: %v", []any{other}, "DEBUG"},
	}
	for _, tt := range tests {
		logs := &syncBuffer{}
		logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		libraryLogger{logger}.Printf(tt.format, tt.args...)
		if !strings.Contains(logs.String(), `"level":"`+tt.want+`"`) {
			t.Errorf("Printf(%q, %v) logged %s, want %s", tt.format, tt.args, logs, tt.want)
		}
	}
}
