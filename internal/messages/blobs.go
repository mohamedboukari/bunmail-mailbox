package messages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Permissions of the blob store: private mail, readable by this service only.
const (
	blobDirMode  fs.FileMode = 0o700
	blobFileMode fs.FileMode = 0o600
)

// tempDir holds the files being written, inside the blob directory so that
// moving one into place stays on the same file system.
const tempDir = "tmp"

// DiskBlobs keeps each raw message in a file named by its sha256, so the same
// message is one file however many users have it.
type DiskBlobs struct {
	root string
}

// NewDiskBlobs returns the store in directory root and creates it if needed.
// It writes and removes a file, so a directory this service cannot write to
// stops the start instead of losing the first message.
func NewDiskBlobs(root string) (*DiskBlobs, error) {
	b := &DiskBlobs{root: root}
	if err := os.MkdirAll(filepath.Join(root, tempDir), blobDirMode); err != nil {
		return nil, fmt.Errorf("create blob directory: %w", err)
	}
	probe, err := b.writeTemp([]byte("probe"))
	if err != nil {
		return nil, fmt.Errorf("blob directory is not writable: %w", err)
	}
	if err := os.Remove(probe); err != nil {
		return nil, fmt.Errorf("blob directory is not writable: %w", err)
	}
	return b, nil
}

// blobKey is where a blob lives, relative to the root: the first two hex
// digits as a folder, so no folder grows too large.
func blobKey(digest [sha256.Size]byte) string {
	name := hex.EncodeToString(digest[:])
	return name[:2] + "/" + name[2:]
}

// Put stores raw exactly as it is and returns its digest and key. When it
// returns, the bytes are on disk and survive a crash. A blob that is already
// there is left alone.
func (b *DiskBlobs) Put(ctx context.Context, raw []byte) (digest [sha256.Size]byte, key string, err error) {
	digest = sha256.Sum256(raw)
	key = blobKey(digest)
	if err := ctx.Err(); err != nil {
		return digest, "", fmt.Errorf("store blob: %w", err)
	}

	path := filepath.Join(b.root, filepath.FromSlash(key))
	info, err := os.Stat(path)
	switch {
	case err == nil && info.Mode().IsRegular() && info.Size() == int64(len(raw)):
		return digest, key, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return digest, "", fmt.Errorf("store blob: %w", err)
	}
	// A file of another size is damaged. It is replaced below.

	if err := b.write(path, raw); err != nil {
		return digest, "", fmt.Errorf("store blob: %w", err)
	}
	return digest, key, nil
}

// Open returns the file of a blob and its length.
func (b *DiskBlobs) Open(ctx context.Context, key string) (raw Raw, size int64, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Errorf("open blob: %w", err)
	}
	file, err := os.OpenInRoot(b.root, filepath.FromSlash(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, fmt.Errorf("open blob: %w: %w", ErrDamaged, err)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("open blob: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, 0, errors.Join(fmt.Errorf("open blob: %w", err), file.Close())
	}
	return file, info.Size(), nil
}

// write puts the bytes in a temporary file, flushes them to disk and only then
// moves the file to path. A crash at any point leaves path complete or absent,
// never half written.
func (b *DiskBlobs) write(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, blobDirMode); err != nil {
		return err
	}
	temp, err := b.writeTemp(raw)
	if err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return errors.Join(err, os.Remove(temp))
	}
	// The new name, and the folder it may have created, are only safe once
	// the directories that list them are flushed too.
	return errors.Join(syncDir(dir), syncDir(b.root))
}

// writeTemp writes and flushes a new temporary file and returns its path. It
// leaves nothing behind when it fails.
func (b *DiskBlobs) writeTemp(raw []byte) (path string, err error) {
	file, err := os.CreateTemp(filepath.Join(b.root, tempDir), "blob-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(file.Name()))
		}
	}()

	_, writeErr := file.Write(raw)
	if err := errors.Join(writeErr, file.Chmod(blobFileMode), file.Sync(), file.Close()); err != nil {
		return "", err
	}
	return file.Name(), nil
}

// syncDir flushes a directory, so a file created or renamed in it is still
// there after a power loss.
func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
