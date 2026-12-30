package messages

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestCopyAndMove(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	service := NewService(store, nil)
	alice, inbox := inboxWith(t, store, pool, "alice@example.com", 5)
	bob, bobsInbox := inboxWith(t, store, pool, "bob@example.com", 2)
	var trash int64
	const folder = "INSERT INTO mailboxes (user_id, name, uid_validity, next_uid, highest_modseq) VALUES ($1, 'Trash', 1, 7, 3) RETURNING id"
	if err := pool.QueryRow(t.Context(), folder, alice).Scan(&trash); err != nil {
		t.Fatalf("add a folder: %v", err)
	}
	mustExec(t, pool, `UPDATE messages SET flags = '{"\\Seen",work}', size = 100 + uid, internal_date = '2026-01-02', spam_score = 7.5 WHERE uid = 2`)

	// state has everything about the messages of a folder that must survive.
	state := func(folder int64) (state string) {
		t.Helper()
		const query = `
			SELECT b.next_uid || ' ' || b.highest_modseq || coalesce(string_agg(format(' %s:%s:%s:%s:%s:%s%s',
				m.uid, m.modseq, coalesce(m.bunmail_inbound_id, '-'), m.size, array_to_string(m.flags, '+'), extract(year FROM m.internal_date), ':spam' || m.spam_score), '' ORDER BY m.uid), '')
			FROM mailboxes b LEFT JOIN messages m ON m.mailbox_id = b.id WHERE b.id = $1 GROUP BY b.id`
		if err := pool.QueryRow(t.Context(), query, folder).Scan(&state); err != nil {
			t.Fatalf("read a folder: %v", err)
		}
		return state
	}
	var size int
	if err := pool.QueryRow(t.Context(), "SELECT size FROM messages WHERE uid = 1 LIMIT 1").Scan(&size); err != nil {
		t.Fatalf("read a size: %v", err)
	}
	year := receivedAt.Year()
	arrived := func(uid, modseq int, inbound string) string {
		return fmt.Sprintf(" %d:%d:%s:%d::%d", uid, modseq, inbound, size, year)
	}
	expect := func(what string, folder int64, want string) {
		t.Helper()
		if got := state(folder); got != want {
			t.Errorf("%s\n got %s\nwant %s", what, got, want)
		}
	}
	bobs := state(bobsInbox)

	got, err := service.Copy(t.Context(), alice, inbox, trash, []uint32{3, 99, 2})
	if err != nil || !slices.Equal(got.Source, []uint32{2, 3}) || !slices.Equal(got.Target, []uint32{7, 8}) {
		t.Errorf("Copy() = %+v, %v", got, err)
	}
	copies := " 7:4:-:102:\\Seen+work:2026:spam7.5" + arrived(8, 4, "-")
	expect("the copies", trash, "9 4"+copies)
	expect("the originals", inbox, "6 7"+arrived(1, 2, "inb_0")+" 2:3:inb_1:102:\\Seen+work:2026:spam7.5"+arrived(3, 4, "inb_2")+arrived(4, 5, "inb_3")+arrived(5, 6, "inb_4"))

	got, err = service.Move(t.Context(), alice, inbox, trash, []uint32{4, 2, 99})
	if err != nil || !slices.Equal(got.Source, []uint32{2, 4}) || !slices.Equal(got.Target, []uint32{9, 10}) {
		t.Errorf("Move() = %+v, %v", got, err)
	}
	moved := copies + " 9:5:inb_1:102:\\Seen+work:2026:spam7.5" + arrived(10, 5, "inb_3")
	expect("the moved ones", trash, "11 5"+moved)
	left := arrived(1, 2, "inb_0") + arrived(3, 4, "inb_2") + arrived(5, 6, "inb_4")
	expect("what is left", inbox, "6 8"+left)
	// BunMail sends a moved message again, and it stays where it is.
	mustAdd(t, store, delivery(alice, "inb_1"), false)

	// Within a folder it is the newest message then.
	got, err = service.Move(t.Context(), alice, inbox, inbox, []uint32{1})
	if err != nil || !slices.Equal(got.Source, []uint32{1}) || !slices.Equal(got.Target, []uint32{6}) {
		t.Errorf("Move() within a folder = %+v, %v", got, err)
	}
	left = arrived(3, 4, "inb_2") + arrived(5, 6, "inb_4") + arrived(6, 9, "inb_0")
	expect("moved within the folder", inbox, "7 9"+left)

	// Nothing to do, nothing changed.
	for _, uids := range [][]uint32{nil, {1, 99}} {
		if got, err := service.Move(t.Context(), alice, inbox, trash, uids); err != nil || len(got.Source)+len(got.Target) != 0 {
			t.Errorf("Move(%v) = %+v, %v, want nothing", uids, got, err)
		}
	}
	// Bob knows the numbers of the folders, and can neither take nor give.
	for _, between := range [][2]int64{{inbox, bobsInbox}, {bobsInbox, inbox}, {inbox, trash}} {
		if got, err := service.Copy(t.Context(), bob, between[0], between[1], []uint32{1, 2, 3}); err == nil || !strings.Contains(err.Error(), "a mailbox is gone") {
			t.Errorf("Bob copied %+v, %v", got, err)
		}
		if got, err := service.Move(t.Context(), bob, between[0], between[1], []uint32{1, 2, 3}); err == nil || !strings.Contains(err.Error(), "a mailbox is gone") {
			t.Errorf("Bob moved %+v, %v", got, err)
		}
	}
	// The second of two messages does not fit, so the first one stays too.
	mustExec(t, pool, "UPDATE mailboxes SET next_uid = 4294967295 WHERE id = $1", trash)
	if got, err := service.Copy(t.Context(), alice, inbox, trash, []uint32{3, 5}); err == nil {
		t.Errorf("Copy() into a full folder = %+v", got)
	}
	if got, err := service.Move(t.Context(), alice, inbox, trash, []uint32{3, 5}); err == nil {
		t.Errorf("Move() into a full folder = %+v", got)
	}
	expect("after the failures", inbox, "7 9"+left)
	expect("after the failures", trash, "4294967295 5"+moved)
	expect("the folder of Bob", bobsInbox, bobs)
}

// TestMoveBothWays moves messages between two folders from many sides, while
// mail arrives. Each message has to be in exactly one of them all the time.
func TestMoveBothWays(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	service := NewService(store, nil)
	const old, arriving = 10, 25
	alice, inbox := inboxWith(t, store, pool, "alice@example.com", old)
	var trash int64
	if err := pool.QueryRow(t.Context(), "INSERT INTO mailboxes (user_id, name, uid_validity) VALUES ($1, 'Trash', 1) RETURNING id", alice).Scan(&trash); err != nil {
		t.Fatalf("add a folder: %v", err)
	}

	var movers sync.WaitGroup
	for side := range 4 {
		source, target := inbox, trash
		if side%2 == 1 {
			source, target = trash, inbox
		}
		movers.Go(func() {
			for range 30 {
				uids, err := service.UIDs(t.Context(), alice, source)
				if err != nil {
					t.Errorf("UIDs() error = %v", err)
				}
				if _, err := service.Move(t.Context(), alice, source, target, uids[len(uids)/2:]); err != nil {
					t.Errorf("Move() error = %v", err)
				}
				var there, different int
				const query = "SELECT count(*), count(DISTINCT bunmail_inbound_id) FROM messages WHERE user_id = $1"
				if err := pool.QueryRow(t.Context(), query, alice).Scan(&there, &different); err != nil || there < old || there != different {
					t.Errorf("%d messages, %d different ones, %v", there, different, err)
				}
			}
		})
	}
	movers.Go(func() {
		for i := range arriving {
			if _, err := store.Deliver(t.Context(), delivery(alice, fmt.Sprintf("new_%d", i))); err != nil {
				t.Errorf("Deliver() error = %v", err)
			}
		}
	})
	movers.Wait()
	if got := count(t, pool, "messages", alice); got != old+arriving {
		t.Errorf("%d messages, want %d", got, old+arriving)
	}
}
