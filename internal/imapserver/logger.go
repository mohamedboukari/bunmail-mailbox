package imapserver

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"syscall"
)

// libraryLogger puts what the library reports at the level it deserves.
type libraryLogger struct {
	logger *slog.Logger
}

// Printf logs one report. The session logs its own failures, so an error that
// reaches the library is a bug, and a client that goes away is nothing.
func (l libraryLogger) Printf(format string, args ...any) {
	report := l.logger.Warn
	switch {
	case clientLeft(args):
		report = l.logger.Debug
	case strings.HasPrefix(format, "panic "), strings.HasPrefix(format, "handling "):
		report = l.logger.Error
	case strings.HasPrefix(format, "failed to read command"):
		// Any scanner that does not speak IMAP causes this one.
		report = l.logger.Debug
	}
	report("imap library report", "report", fmt.Sprintf(format, args...))
}

// clientLeft reports whether one of args is the error of a connection that
// ended or went silent.
func clientLeft(args []any) bool {
	for _, arg := range args {
		err, ok := arg.(error)
		if !ok {
			continue
		}
		for _, end := range []error{net.ErrClosed, io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE} {
			if errors.Is(err, end) {
				return true
			}
		}
		if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
			return true
		}
	}
	return false
}
