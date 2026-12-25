package messages

import "sync"

// watchers are told when the messages of a user change.
//
// A signal has no content, so a watcher that is busy needs only one for all it
// missed. Nothing is said about the folder: looking for changes in one that has
// none is a small query. A change by another process gives no signal, and
// neither does one whose commit was not confirmed, so a watcher also has to
// look from time to time.
type watchers struct {
	mutex sync.Mutex
	users map[int64]map[chan struct{}]struct{}
}

func newWatchers() *watchers {
	return &watchers{users: make(map[int64]map[chan struct{}]struct{})}
}

func (w *watchers) add(userID int64) chan struct{} {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	if w.users[userID] == nil {
		w.users[userID] = make(map[chan struct{}]struct{})
	}
	// One signal waits when nobody listens at the moment.
	signal := make(chan struct{}, 1)
	w.users[userID][signal] = struct{}{}
	return signal
}

func (w *watchers) remove(userID int64, signal chan struct{}) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	delete(w.users[userID], signal)
	if len(w.users[userID]) == 0 {
		delete(w.users, userID)
	}
}

// changed never waits for a watcher.
func (w *watchers) changed(userID int64) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	for signal := range w.users[userID] {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
}

// Watch returns a channel that gets a signal after messages of the user have
// changed, in any folder. Several changes may give one signal. The caller calls
// stop when it no longer listens.
func (s *Service) Watch(userID int64) (changed <-chan struct{}, stop func()) {
	signal := s.watchers.add(userID)
	return signal, func() { s.watchers.remove(userID, signal) }
}
