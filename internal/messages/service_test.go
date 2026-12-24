package messages

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func newTestBlobs(t *testing.T) (*DiskBlobs, string) {
	t.Helper()
	// A directory that does not exist yet, as on the first start.
	root := filepath.Join(t.TempDir(), "mail", "blobs")
	blobs, err := NewDiskBlobs(root)
	if err != nil {
		t.Fatalf("NewDiskBlobs() error = %v", err)
	}
	return blobs, root
}

// files lists every file under root, relative to it.
func files(t *testing.T, root string) []string {
	t.Helper()
	var list []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(root, path)
		list = append(list, filepath.ToSlash(name))
		return err
	})
	if err != nil {
		t.Fatalf("list files: %v", err)
	}
	return list
}

func TestDiskBlobsPut(t *testing.T) {
	t.Parallel()

	blobs, root := newTestBlobs(t)
	for _, raw := range [][]byte{{}, []byte("a\r\nb\n\x00\xff"), bytes.Repeat([]byte("x"), 1<<20)} {
		digest, key, err := blobs.Put(t.Context(), raw)
		if err != nil {
			t.Fatalf("Put() error = %v", err)
		}
		if digest != sha256.Sum256(raw) {
			t.Errorf("digest = %x, want the sha256", digest)
		}
		if name := hex.EncodeToString(digest[:]); key != name[:2]+"/"+name[2:] {
			t.Errorf("key = %q for %s", key, name)
		}
		path := filepath.Join(root, key)
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, raw) {
			t.Errorf("read back %d bytes, %v, want %d", len(got), err, len(raw))
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v, want only the owner to read it", info.Mode())
		}

		// The same bytes again: same place, file untouched.
		if _, again, err := blobs.Put(t.Context(), raw); err != nil || again != key {
			t.Errorf("second Put() = %q, %v, want %q", again, err, key)
		}
		if after, err := os.Stat(path); err != nil || !os.SameFile(info, after) {
			t.Errorf("the file was replaced (%v)", err)
		}
	}
	if got := files(t, root); len(got) != 3 {
		t.Errorf("files = %v, want 3 blobs and no temporary file", got)
	}
}

func TestDiskBlobsReplacesADamagedFile(t *testing.T) {
	t.Parallel()

	blobs, root := newTestBlobs(t)
	raw := []byte("the whole message")
	_, key, err := blobs.Put(t.Context(), raw)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	path := filepath.Join(root, key)
	if err := os.WriteFile(path, raw[:5], 0o600); err != nil {
		t.Fatalf("damage the file: %v", err)
	}
	if _, _, err := blobs.Put(t.Context(), raw); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("file = %q, %v, want it repaired", got, err)
	}
}

func TestDiskBlobsConcurrently(t *testing.T) {
	t.Parallel()

	blobs, root := newTestBlobs(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, _, err := blobs.Put(t.Context(), []byte("same")); err != nil {
				t.Errorf("Put() error = %v", err)
			}
		})
	}
	wg.Wait()
	if got := files(t, root); len(got) != 1 {
		t.Errorf("files = %v, want one blob", got)
	}
}

func TestDiskBlobsFailures(t *testing.T) {
	t.Parallel()

	// A file where the directory should be.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := NewDiskBlobs(file); err == nil {
		t.Error("NewDiskBlobs() on a file error = nil")
	}

	// A directory that exists and cannot be written to.
	readOnly := t.TempDir()
	if err := os.MkdirAll(filepath.Join(readOnly, tempDir), 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if os.Geteuid() != 0 { // root writes anywhere
		if _, err := NewDiskBlobs(readOnly); err == nil {
			t.Error("NewDiskBlobs() on a read only directory error = nil")
		}
	}

	blobs, root := newTestBlobs(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := blobs.Put(ctx, []byte("a")); !errors.Is(err, context.Canceled) {
		t.Errorf("Put() with a cancelled context error = %v", err)
	}
	if got := files(t, root); len(got) != 0 {
		t.Errorf("files = %v, want none", got)
	}
}

func TestReceive(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	blobs, root := newTestBlobs(t)
	service := NewService(store, blobs)
	alice := addUserWithInbox(t, pool, "alice@example.com")
	noInbox := addUser(t, pool, "carol@example.com")
	bob := addUserWithInbox(t, pool, "bob@example.com")
	everyone := []int64{alice, noInbox, bob}
	raw := []byte("Subject: hi\r\n\r\n")

	// One user cannot receive it. The others, before and after, still do.
	stored, err := service.Receive(t.Context(), "inb_1", receivedAt, raw, everyone)
	if stored != 2 || !errors.Is(err, ErrNoInbox) {
		t.Errorf("Receive() = %d, %v, want 2 and ErrNoInbox", stored, err)
	}
	if missing, err := service.NotIngested(t.Context(), "inb_1", everyone); err != nil || !slices.Equal(missing, []int64{noInbox}) {
		t.Errorf("NotIngested() = %v, %v, want only carol", missing, err)
	}
	if missing, err := service.NotIngested(t.Context(), "inb_2", everyone); err != nil || !slices.Equal(missing, everyone) {
		t.Errorf("NotIngested(new) = %v, %v, want everyone", missing, err)
	}
	if missing, err := service.NotIngested(t.Context(), "inb_1", nil); err != nil || len(missing) != 0 {
		t.Errorf("NotIngested(nobody) = %v, %v, want none", missing, err)
	}

	// Again, and the same bytes as another message: no second file or blob.
	if stored, err := service.Receive(t.Context(), "inb_1", receivedAt, raw, []int64{alice, bob}); stored != 0 || err != nil {
		t.Errorf("second Receive() = %d, %v, want 0, nil", stored, err)
	}
	if stored, err := service.Receive(t.Context(), "inb_2", receivedAt, raw, []int64{alice}); stored != 1 || err != nil {
		t.Errorf("Receive(inb_2) = %d, %v, want 1, nil", stored, err)
	}
	if got := files(t, root); len(got) != 1 {
		t.Errorf("files = %v, want one", got)
	}
}

// failingBlobs is a full disk.
type failingBlobs struct{}

func (failingBlobs) Put(context.Context, []byte) ([sha256.Size]byte, string, error) {
	return [sha256.Size]byte{}, "", fs.ErrPermission
}

func (failingBlobs) Open(context.Context, string) (Raw, int64, error) {
	return nil, 0, fs.ErrPermission
}

func TestReceiveStoresNoRowWithoutItsBytes(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	alice := addUserWithInbox(t, pool, "alice@example.com")
	stored, err := NewService(store, failingBlobs{}).Receive(t.Context(), "inb_1", receivedAt, []byte("a"), []int64{alice})
	if stored != 0 || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Receive() = %d, %v, want 0 and the disk's error", stored, err)
	}
	for _, table := range []string{"messages", "ingested_messages"} {
		if got := count(t, pool, table, alice); got != 0 {
			t.Errorf("%s rows = %d, want 0", table, got)
		}
	}
}

func TestRead(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	blobs, root := newTestBlobs(t)
	service := NewService(store, blobs)
	alice, bob := addUserWithInbox(t, pool, "alice@example.com"), addUserWithInbox(t, pool, "bob@example.com")
	raw := []byte("Subject: hi\n\r\n\x00\xff")
	for _, id := range []string{"inb_1", "inb_2", "inb_3"} {
		if _, err := service.Receive(t.Context(), id, receivedAt, raw, []int64{alice}); err != nil {
			t.Fatalf("Receive() error = %v", err)
		}
	}
	mustExec(t, pool, `UPDATE messages SET flags = '{"\\Seen",work}' WHERE uid = 3`)
	var inbox int64
	if err := pool.QueryRow(t.Context(), "SELECT id FROM mailboxes WHERE user_id = $1", alice).Scan(&inbox); err != nil {
		t.Fatalf("read the inbox: %v", err)
	}

	if got, err := service.UIDs(t.Context(), alice, inbox); err != nil || !slices.Equal(got, []uint32{1, 2, 3}) {
		t.Errorf("UIDs() = %v, %v, want 1 to 3", got, err)
	}
	found, err := service.Get(t.Context(), alice, inbox, []uint32{3, 99, 1})
	if err != nil || len(found) != 2 || found[0].UID != 1 || found[1].UID != 3 {
		t.Fatalf("Get() = %+v, %v, want the messages 1 and 3", found, err)
	}
	if got := found[1]; got.Size != int64(len(raw)) || !got.InternalDate.Equal(receivedAt) || !slices.Equal(got.Flags, []string{`\Seen`, "work"}) {
		t.Errorf("message = %+v", got)
	}

	// Another folder of Alice does not have it.
	if got, err := service.Get(t.Context(), alice, inbox+1000, []uint32{1}); err != nil || len(got) != 0 {
		t.Errorf("Get(other folder) = %v, %v, want none", got, err)
	}
	// Bob knows the number of the folder, and gets nothing.
	if got, err := service.UIDs(t.Context(), bob, inbox); err != nil || len(got) != 0 {
		t.Errorf("UIDs(bob) = %v, %v, want none", got, err)
	}
	if got, err := service.Get(t.Context(), bob, inbox, []uint32{1}); err != nil || len(got) != 0 {
		t.Errorf("Get(bob) = %v, %v, want none", got, err)
	}

	opened, err := service.Open(t.Context(), &found[0])
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	got := make([]byte, len(raw))
	if _, err := opened.ReadAt(got, 0); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("raw = %q, %v, want %q", got, err, raw)
	}
	if err := opened.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := service.Open(cancelled, &found[0]); !errors.Is(err, context.Canceled) {
		t.Errorf("Open() with a cancelled context error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(root), "secret"), nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := service.Open(t.Context(), &Message{blobKey: "../secret"}); err == nil {
		t.Error("Open() left the directory")
	}
	path := filepath.Join(root, found[0].blobKey)
	if err := os.WriteFile(path, raw[:5], 0o600); err != nil {
		t.Fatalf("damage the file: %v", err)
	}
	if _, err := service.Open(t.Context(), &found[0]); !errors.Is(err, ErrDamaged) {
		t.Errorf("Open(cut file) error = %v, want ErrDamaged", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove the file: %v", err)
	}
	if _, err := service.Open(t.Context(), &found[0]); !errors.Is(err, ErrDamaged) {
		t.Errorf("Open(no file) error = %v, want ErrDamaged", err)
	}
	if _, err := NewService(store, failingBlobs{}).Open(t.Context(), &found[0]); err == nil || errors.Is(err, ErrDamaged) {
		t.Errorf("Open(unreadable file) error = %v, want one that may pass", err)
	}
}

func TestReadWithoutADatabase(t *testing.T) {
	t.Parallel()

	store, pool := newTestStore(t)
	pool.Close()
	if _, err := store.uids(t.Context(), 1, 1); err == nil {
		t.Error("uids() error = nil")
	}
	if _, err := store.get(t.Context(), 1, 1, []uint32{1}); err == nil {
		t.Error("get() error = nil")
	}
	if _, err := store.changes(t.Context(), 1, 1, 0); err == nil {
		t.Error("changes() error = nil")
	}
	if _, err := store.changeFlags(t.Context(), 1, 1, []uint32{1}, FlagChange{}); err == nil {
		t.Error("changeFlags() error = nil")
	}
	if _, err := store.deleted(t.Context(), 1, 1); err == nil {
		t.Error("deleted() error = nil")
	}
	if _, err := store.expunge(t.Context(), 1, 1, []uint32{1}); err == nil {
		t.Error("expunge() error = nil")
	}
}
