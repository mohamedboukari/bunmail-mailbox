package messages

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// inboxWith gives a user an INBOX with a number of messages.
func inboxWith(t *testing.T, store *Store, pool *pgxpool.Pool, address string, count int) (userID, inbox int64) {
	t.Helper()
	userID = addUserWithInbox(t, pool, address)
	for i := range count {
		mustAdd(t, store, delivery(userID, fmt.Sprintf("inb_%d", i)), true)
	}
	if err := pool.QueryRow(t.Context(), "SELECT id FROM mailboxes WHERE user_id = $1", userID).Scan(&inbox); err != nil {
		t.Fatalf("read the inbox: %v", err)
	}
	return userID, inbox
}

func TestChangeFlags(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	service := NewService(store, nil)
	alice, inbox := inboxWith(t, store, pool, "alice@example.com", 3)
	bob, _ := inboxWith(t, store, pool, "bob@example.com", 1)
	mustExec(t, pool, "INSERT INTO mailboxes (user_id, name, uid_validity) VALUES ($1, 'Other', 1)", alice)
	mustExec(t, pool, `INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq)
		SELECT user_id, id, 1, $2, 1, now(), 1 FROM mailboxes WHERE user_id = $1 AND name = 'Other'`, alice, testBlob[:])
	others := func() (state string) {
		const query = `SELECT string_agg(b.highest_modseq || ' ' || m.modseq || ' ' || m.flags::text, ', ' ORDER BY b.id)
			FROM mailboxes b JOIN messages m ON m.mailbox_id = b.id WHERE b.id <> $1`
		if err := pool.QueryRow(t.Context(), query, inbox).Scan(&state); err != nil {
			t.Fatalf("read the other folders: %v", err)
		}
		return state
	}
	untouched := others()

	// The folder begins at 1, and each message is a change.
	steps := []struct {
		uids   []uint32
		op     FlagOp
		flags  []string
		before int64
		after  int64
		want   []MessageFlags
	}{
		{[]uint32{3, 1, 99}, AddFlags, []string{`\seen`, "Work", "work"}, 4, 5, []MessageFlags{{1, []string{`\Seen`, "Work"}}, {3, []string{`\Seen`, "Work"}}}},
		{[]uint32{1}, AddFlags, []string{"WORK", `\Seen`}, 5, 5, []MessageFlags{{1, []string{`\Seen`, "Work"}}}},
		{[]uint32{1, 2}, AddFlags, []string{`\Flagged`}, 5, 6, []MessageFlags{{1, []string{`\Seen`, "Work", `\Flagged`}}, {2, []string{`\Flagged`}}}},
		{[]uint32{1, 2, 3}, RemoveFlags, []string{"work", `\FLAGGED`}, 6, 7, []MessageFlags{{1, []string{`\Seen`}}, {2, []string{}}, {3, []string{`\Seen`}}}},
		{[]uint32{2}, RemoveFlags, []string{`\Seen`}, 7, 7, []MessageFlags{{2, []string{}}}},
		{[]uint32{1}, SetFlags, []string{`\Draft`, `\Answered`, `\Deleted`}, 7, 8, []MessageFlags{{1, []string{`\Draft`, `\Answered`, `\Deleted`}}}},
		{[]uint32{1}, SetFlags, []string{`\Deleted`, `\Draft`, `\Answered`}, 8, 8, []MessageFlags{{1, []string{`\Draft`, `\Answered`, `\Deleted`}}}},
		{[]uint32{1}, SetFlags, nil, 8, 9, []MessageFlags{{1, []string{}}}},
		{[]uint32{99}, SetFlags, []string{`\Seen`}, 9, 9, nil},
		{nil, SetFlags, []string{`\Seen`}, 9, 9, nil},
	}
	for i, step := range steps {
		got, err := service.ChangeFlags(t.Context(), alice, inbox, step.uids, FlagChange{step.op, step.flags})
		if err != nil {
			t.Fatalf("step %d: ChangeFlags() error = %v", i, err)
		}
		if got.Before != step.before || got.After != step.after || !slices.EqualFunc(got.Messages, step.want, equalFlags) {
			t.Errorf("step %d: ChangeFlags() = %+v, want %+v", i, got, step)
		}
		// What is stored is what was returned.
		stored, err := service.Get(t.Context(), alice, inbox, step.uids)
		if err != nil || !slices.EqualFunc(stored, step.want, func(m Message, want MessageFlags) bool { return equalFlags(MessageFlags{m.UID, m.Flags}, want) }) {
			t.Errorf("step %d: stored %+v, %v, want %+v", i, stored, err, step.want)
		}
	}

	// Another folder of Alice and the one of Bob have a message 1 too.
	if got := others(); got != untouched {
		t.Errorf("other folders = %s, want still %s", got, untouched)
	}

	// Who has seen everything up to a moment gets what came after it.
	for since, want := range map[int64][]MessageFlags{
		0: {{1, []string{}}, {2, []string{}}, {3, []string{`\Seen`}}},
		6: {{1, []string{}}, {2, []string{}}, {3, []string{`\Seen`}}},
		7: {{1, []string{}}},
		9: nil,
	} {
		modseq, got, err := service.Changes(t.Context(), alice, inbox, since)
		if err != nil || modseq != 9 || !slices.EqualFunc(got, want, equalFlags) {
			t.Errorf("Changes(%d) = %d, %+v, %v, want 9, %+v", since, modseq, got, err, want)
		}
	}
	// The change is known although its message is gone.
	mustExec(t, pool, "DELETE FROM messages WHERE user_id = $1 AND uid = 1", alice)
	if modseq, got, err := service.Changes(t.Context(), alice, inbox, 7); err != nil || modseq != 9 || len(got) != 0 {
		t.Errorf("Changes() = %d, %+v, %v, want only 9", modseq, got, err)
	}

	// Bob knows the number of the folder, and can neither change nor see it.
	if _, err := service.ChangeFlags(t.Context(), bob, inbox, []uint32{2, 3}, FlagChange{SetFlags, []string{"bob"}}); err == nil {
		t.Error("Bob changed the folder of Alice")
	}
	if modseq, got, err := service.Changes(t.Context(), bob, inbox, 0); err != nil || modseq != 0 || len(got) != 0 {
		t.Errorf("Changes(bob) = %d, %+v, %v, want nothing", modseq, got, err)
	}
	if modseq, _, err := service.Changes(t.Context(), alice, inbox, 0); err != nil || modseq != 9 {
		t.Errorf("Changes() = %d, %v, want still 9", modseq, err)
	}
}

func equalFlags(a, b MessageFlags) bool {
	return a.UID == b.UID && slices.Equal(a.Flags, b.Flags)
}

func TestFlagLimits(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	service := NewService(store, nil)
	alice, inbox := inboxWith(t, store, pool, "alice@example.com", 2)
	labels := func(from, count int) (list []string) {
		for i := range count {
			list = append(list, fmt.Sprintf("label%d", from+i))
		}
		return list
	}
	change := func(op FlagOp, flags ...string) error {
		_, err := service.ChangeFlags(t.Context(), alice, inbox, []uint32{1, 2}, FlagChange{op, flags})
		return err
	}

	for _, flag := range []string{"", `\Recent`, `\*`, `\`, `\Seen `, "a b", "a\"", "a\\", "(", ")", "{", "%", "*", "]", "a\x00", "a\r\n", "é", "\x7f", "\xff"} {
		if err := change(AddFlags, flag); !errors.Is(err, ErrBadFlag) {
			t.Errorf("flag %q: error = %v, want ErrBadFlag", flag, err)
		}
	}
	if err := change(AddFlags, strings.Repeat("x", maxKeywordLength+1)); !errors.Is(err, ErrFlagLimit) {
		t.Errorf("long keyword: error = %v", err)
	}
	if err := change(AddFlags, append(labels(0, maxKeywords+1), `\Seen`)...); !errors.Is(err, ErrFlagLimit) {
		t.Errorf("many keywords: error = %v", err)
	}

	if err := change(RemoveFlags, labels(0, maxKeywords+1)...); !errors.Is(err, ErrFlagLimit) {
		t.Errorf("many keywords to remove: error = %v", err)
	}
	if err := change(AddFlags, slices.Repeat([]string{"same"}, maxKeywords+1)...); err != nil {
		t.Errorf("one keyword many times: error = %v", err)
	}

	// The most that is allowed, with every system flag.
	most := slices.Concat(systemFlags, labels(0, maxKeywords-1), []string{"$" + strings.Repeat("x", maxKeywordLength-1)})
	if err := change(SetFlags, most...); err != nil {
		t.Fatalf("ChangeFlags() error = %v", err)
	}
	// One more fits only on the second message, so neither gets it.
	if _, err := service.ChangeFlags(t.Context(), alice, inbox, []uint32{2}, FlagChange{RemoveFlags, []string{"label0"}}); err != nil {
		t.Fatalf("ChangeFlags() error = %v", err)
	}
	if err := change(AddFlags, "another"); !errors.Is(err, ErrFlagLimit) {
		t.Errorf("one keyword too many: error = %v", err)
	}
	stored, err := service.Get(t.Context(), alice, inbox, []uint32{1, 2})
	if err != nil || !slices.Equal(stored[0].Flags, most) || slices.Contains(stored[1].Flags, "another") {
		t.Errorf("stored %+v, %v", stored, err)
	}
}

func TestAddFlagsKeepsTheOthers(t *testing.T) {
	t.Parallel()

	change := FlagChange{AddFlags, []string{"work", `\Draft`}}
	got, changed, err := change.apply([]string{"Work", `\Seen`})
	if want := []string{"Work", `\Seen`, `\Draft`}; !slices.Equal(got, want) || !changed || err != nil {
		t.Errorf("apply() = %q, %t, %v, want %q", got, changed, err, want)
	}
}

// TestChangesFromManySides changes flags while mail arrives. A session that
// asks for changes all the time must end up with what is stored.
func TestChangesFromManySides(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	service := NewService(store, nil)
	alice, inbox := inboxWith(t, store, pool, "alice@example.com", 5)

	var writers sync.WaitGroup
	for side := range 4 {
		writers.Go(func() {
			for i := range 25 {
				change := FlagChange{FlagOp(i%2 + 1), []string{fmt.Sprintf("side%d", side)}}
				if _, err := service.ChangeFlags(t.Context(), alice, inbox, []uint32{uint32(i%5 + 1), 1}, change); err != nil {
					t.Errorf("ChangeFlags() error = %v", err)
				}
			}
		})
	}
	writers.Go(func() {
		for i := range 25 {
			if _, err := store.AddToInbox(t.Context(), delivery(alice, fmt.Sprintf("new_%d", i))); err != nil {
				t.Errorf("AddToInbox() error = %v", err)
			}
		}
	})
	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()

	seen := map[uint32][]string{}
	var modseq int64
	for finished := false; !finished; {
		select {
		case <-done:
			finished = true // One last look.
		default:
		}
		now, changed, err := service.Changes(t.Context(), alice, inbox, modseq)
		if err != nil || now < modseq {
			t.Fatalf("Changes(%d) = %d, %v", modseq, now, err)
		}
		modseq = now
		for _, message := range changed {
			seen[message.UID] = message.Flags
		}
	}

	uids, err := service.UIDs(t.Context(), alice, inbox)
	if err != nil || len(uids) != 30 {
		t.Fatalf("UIDs() = %v, %v, want 30", uids, err)
	}
	stored, err := service.Get(t.Context(), alice, inbox, uids)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	want := map[uint32][]string{}
	for _, message := range stored {
		want[message.UID] = message.Flags
	}
	if !reflect.DeepEqual(seen, want) {
		t.Errorf("seen %v, want %v", seen, want)
	}
}
