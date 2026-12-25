package messages

import (
	"slices"
	"testing"
)

func TestExpunge(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	service := NewService(store, nil)
	alice, inbox := inboxWith(t, store, pool, "alice@example.com", 5)
	bob, bobsInbox := inboxWith(t, store, pool, "bob@example.com", 2)
	mustExec(t, pool, "INSERT INTO mailboxes (user_id, name, uid_validity) VALUES ($1, 'Other', 1)", alice)
	mustExec(t, pool, `INSERT INTO messages (user_id, mailbox_id, uid, blob_id, size, internal_date, modseq)
		SELECT user_id, id, 1, $2, 1, now(), 1 FROM mailboxes WHERE user_id = $1 AND name = 'Other'`, alice, testBlob[:])
	mustExec(t, pool, `UPDATE messages SET flags = '{"\\Seen","\\Deleted"}' WHERE uid <> 3`)

	deleted := func(userID, folder int64, want ...uint32) {
		t.Helper()
		if got, err := service.Deleted(t.Context(), userID, folder); err != nil || !slices.Equal(got, want) {
			t.Errorf("Deleted() = %v, %v, want %v", got, err, want)
		}
	}
	deleted(alice, inbox, 1, 2, 4, 5)
	deleted(bob, inbox)

	// The folder begins at 1, and each message is a change.
	for i, step := range []struct {
		uids, want []uint32
		modseq     int64
	}{
		{[]uint32{4, 3, 1, 99}, []uint32{1, 4}, 7},
		{[]uint32{4, 3, 1}, nil, 7},
		{nil, nil, 7},
		{[]uint32{5}, []uint32{5}, 8},
	} {
		got, err := service.Expunge(t.Context(), alice, inbox, step.uids)
		if err != nil || !slices.Equal(got, step.want) {
			t.Errorf("step %d: Expunge() = %v, %v, want %v", i, got, err, step.want)
		}
		if changes, err := service.Changes(t.Context(), alice, inbox, 0); err != nil || changes.ModSeq != step.modseq {
			t.Errorf("step %d: MODSEQ = %d, %v, want %d", i, changes.ModSeq, err, step.modseq)
		}
	}
	deleted(alice, inbox, 2)

	// Whoever knew all five learns that some are gone, but nothing else.
	for since, want := range map[int64]Changes{6: {ModSeq: 8, Count: 2}, 8: {ModSeq: 8}} {
		if got, err := service.Changes(t.Context(), alice, inbox, since); err != nil || got.ModSeq != want.ModSeq || got.Count != want.Count || len(got.Messages) != 0 {
			t.Errorf("Changes(%d) = %+v, %v, want %+v", since, got, err, want)
		}
	}

	// A removed message does not come back, and its number is not used again.
	mustAdd(t, store, delivery(alice, "inb_0"), false)
	mustAdd(t, store, delivery(alice, "inb_new"), true)
	if uids, err := service.UIDs(t.Context(), alice, inbox); err != nil || !slices.Equal(uids, []uint32{2, 3, 6}) {
		t.Errorf("UIDs() = %v, %v, want 2, 3 and 6", uids, err)
	}

	// Bob knows the number of the folder, and can remove nothing from it. His
	// own messages and the other folder of Alice are still there.
	if got, err := service.Expunge(t.Context(), bob, inbox, []uint32{2, 3, 6}); err == nil {
		t.Errorf("Bob removed %v from the folder of Alice", got)
	}
	deleted(alice, inbox, 2)
	deleted(bob, bobsInbox, 1, 2)
	var others int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM messages WHERE mailbox_id <> $1", inbox).Scan(&others); err != nil || others != 3 {
		t.Errorf("%d messages in other folders, %v, want 3", others, err)
	}
}
