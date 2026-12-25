package imapserver

import (
	"time"

	goimap "github.com/emersion/go-imap/v2/imapserver"
)

const (
	// idleTimeout is how long one IDLE may last. RFC 2177 tells clients to start
	// a new one before 30 minutes are over. The library would end the connection
	// without a goodbye a little later.
	idleTimeout = 30 * time.Minute
	// idleLookInterval is how often IDLE looks for changes without a signal.
	idleLookInterval = time.Minute
	// idlePause is the least time between two looks, so that many changes in a
	// row reach a client together.
	idlePause = time.Second
)

// Idle tells the client about changes as they happen, until the client ends it
// or the connection is closed.
func (s *session) Idle(w *goimap.UpdateWriter, stop <-chan struct{}) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	// Before the first look, so that nothing is missed in between.
	changed, unwatch := s.server.services.Messages.Watch(s.login.UserID)
	defer unwatch()
	timeout := time.NewTimer(idleTimeout)
	defer timeout.Stop()
	regular := time.NewTicker(idleLookInterval)
	defer regular.Stop()

	for {
		select {
		case <-stop:
			return nil // It may be over before it began.
		default:
		}
		if err := s.look(w, true); err != nil {
			return err
		}

		// No signal is taken during the pause. It stays in its channel.
		pause := time.After(idlePause)
		var signals <-chan struct{}
		for waiting := true; waiting; {
			select {
			case <-stop:
				return nil
			case <-timeout.C:
				s.end(s.ctx, "Waiting for too long, please reconnect")
				return nil
			case <-pause:
				signals = changed
			case <-signals:
				waiting = false
			case <-regular.C:
				waiting = false
			}
		}
	}
}
