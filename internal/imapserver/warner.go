package imapserver

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// warningInterval keeps a flood of connections from flooding the log.
const warningInterval = time.Minute

// warner logs warnings that anybody on the internet can cause, each message at
// most once in warningInterval.
type warner struct {
	mutex sync.Mutex
	// last has one item for each message, which must be a constant text.
	last map[string]*warned
}

type warned struct {
	at time.Time
	// leftOut counts the warnings since then.
	leftOut int
}

func newWarner() *warner {
	return &warner{last: make(map[string]*warned)}
}

// warn logs msg, and how many like it were left out before, or leaves it out.
func (w *warner) warn(ctx context.Context, logger *slog.Logger, msg string, args ...any) {
	w.mutex.Lock()
	last, seen := w.last[msg]
	if seen && time.Since(last.at) < warningInterval {
		last.leftOut++
		w.mutex.Unlock()
		return
	}
	w.last[msg] = &warned{at: time.Now()}
	w.mutex.Unlock()

	if seen && last.leftOut > 0 {
		args = append(args, "left_out", last.leftOut)
	}
	logger.WarnContext(ctx, msg, args...)
}
