package messages

import (
	"strings"
	"testing"
	"time"
)

// TestWatch makes every kind of change. Each has to give a signal to those who
// watch this user, and one that changes nothing must not.
func TestWatch(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	blobs, _ := newTestBlobs(t)
	service := NewService(store, blobs)
	alice, inbox := inboxWith(t, store, pool, "alice@example.com", 3)
	bob := addUserWithInbox(t, pool, "bob@example.com")
	var archive int64
	const create = "INSERT INTO mailboxes (user_id, name, uid_validity) VALUES ($1, 'Archive', 1) RETURNING id"
	if err := pool.QueryRow(t.Context(), create, alice).Scan(&archive); err != nil {
		t.Fatalf("create folder: %v", err)
	}
	phone, stopPhone := service.Watch(alice)
	laptop, stopLaptop := service.Watch(alice)
	other, stopOther := service.Watch(bob)

	ctx := t.Context()
	receive := func(id string, users ...int64) func() error {
		return func() error {
			_, err := service.Receive(ctx, &Incoming{InboundID: id, ReceivedAt: time.Now(), Raw: []byte("x"), UserIDs: users})
			return err
		}
	}
	mark := func(uid uint32, flag string) func() error {
		return func() error {
			_, err := service.ChangeFlags(ctx, alice, inbox, []uint32{uid}, FlagChange{Op: AddFlags, Flags: []string{flag}})
			return err
		}
	}
	for _, step := range []struct {
		name       string
		change     func() error
		alice, bob bool
	}{
		{"mail for one", receive("inb_a", alice), true, false},
		{"the same mail again", receive("inb_a", alice), false, false},
		{"the same mail for both", receive("inb_a", alice, bob), false, true},
		{"mail for both", receive("inb_b", alice, bob), true, true},
		{"flag", mark(1, `\Deleted`), true, false},
		{"flag that is there", mark(1, `\Deleted`), false, false},
		{"expunge", func() error { _, err := service.Expunge(ctx, alice, inbox, []uint32{1}); return err }, true, false},
		{"expunge of nothing", func() error { _, err := service.Expunge(ctx, alice, inbox, []uint32{1, 2}); return err }, false, false},
		{"copy", func() error { _, err := service.Copy(ctx, alice, inbox, archive, []uint32{2}); return err }, true, false},
		{"copy of nothing", func() error { _, err := service.Copy(ctx, alice, inbox, archive, []uint32{1}); return err }, false, false},
		{"move", func() error { _, err := service.Move(ctx, alice, inbox, archive, []uint32{2}); return err }, true, false},
		{"move of nothing", func() error { _, err := service.Move(ctx, alice, inbox, archive, []uint32{2}); return err }, false, false},
		{"append", func() error {
			blob, err := service.Save(ctx, strings.NewReader("draft"))
			if err != nil {
				return err
			}
			_, err = service.Append(ctx, alice, archive, &Upload{Blob: blob})
			return err
		}, true, false},
	} {
		if err := step.change(); err != nil {
			t.Fatalf("%s: error = %v", step.name, err)
		}
		for name, watcher := range map[string]struct {
			signal <-chan struct{}
			want   bool
		}{"phone": {phone, step.alice}, "laptop": {laptop, step.alice}, "bob": {other, step.bob}} {
			if got := len(watcher.signal) > 0; got != watcher.want {
				t.Errorf("%s: %s got a signal = %t, want %t", step.name, name, got, watcher.want)
			}
			if len(watcher.signal) > 0 {
				<-watcher.signal
			}
		}
	}

	// One that fails gives no signal, and mail for the others still does.
	blob, err := service.Save(ctx, strings.NewReader("draft"))
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if _, err := service.Append(ctx, bob, archive, &Upload{Blob: blob}); err == nil {
		t.Error("Append() to a folder of another user worked")
	}
	if len(other) != 0 {
		t.Error("a failed Append() gave a signal")
	}
	if err := receive("inb_c", 9999, bob)(); err == nil {
		t.Error("Receive() for an unknown user worked")
	}
	if len(phone) != 0 || len(other) != 1 {
		t.Errorf("%d and %d signals after a failure, want 0 and 1", len(phone), len(other))
	}

	stopPhone()
	if err := receive("inb_d", alice)(); err != nil {
		t.Fatalf("Receive() error = %v", err)
	}
	if len(phone) != 0 || len(laptop) != 1 {
		t.Errorf("%d and %d signals after the phone stopped, want 0 and 1", len(phone), len(laptop))
	}
	stopLaptop()
	stopOther()
	if len(service.watchers.users) != 0 {
		t.Errorf("%d users are still watched", len(service.watchers.users))
	}
}
