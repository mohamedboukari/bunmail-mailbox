package db

import (
	"errors"
	"testing"
	"testing/fstest"
)

func TestLoadMigrations(t *testing.T) {
	t.Parallel()

	file := &fstest.MapFile{Data: []byte("SELECT 1;")}

	tests := []struct {
		name    string
		files   fstest.MapFS
		want    []migration
		wantErr error
	}{
		{name: "no files", files: fstest.MapFS{}},
		{
			name: "sorted by version, not by file order",
			files: fstest.MapFS{
				"0010_tenth.sql":  file,
				"0002_second.sql": file,
				"0001_first.sql":  file,
			},
			want: []migration{
				{version: 1, name: "first", file: "0001_first.sql"},
				{version: 2, name: "second", file: "0002_second.sql"},
				{version: 10, name: "tenth", file: "0010_tenth.sql"},
			},
		},
		{
			name: "other files and directories are ignored",
			files: fstest.MapFS{
				"0001_first.sql":     file,
				"migrations.go":      file,
				"README.md":          file,
				"old/0002_inner.sql": file,
			},
			want: []migration{{version: 1, name: "first", file: "0001_first.sql"}},
		},
		{name: "missing number", files: fstest.MapFS{"first.sql": file}, wantErr: ErrMigrationName},
		{name: "short number", files: fstest.MapFS{"001_first.sql": file}, wantErr: ErrMigrationName},
		{name: "uppercase name", files: fstest.MapFS{"0001_First.sql": file}, wantErr: ErrMigrationName},
		{name: "missing name", files: fstest.MapFS{"0001.sql": file}, wantErr: ErrMigrationName},
		{name: "version zero", files: fstest.MapFS{"0000_zero.sql": file}, wantErr: ErrMigrationName},
		{
			name:    "duplicate version",
			files:   fstest.MapFS{"0001_first.sql": file, "0001_other.sql": file},
			wantErr: ErrDuplicateVersion,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := loadMigrations(tt.files)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("loadMigrations() error = %v, want %v", err, tt.wantErr)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("loadMigrations() = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("loadMigrations()[%d] = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestPendingMigrations(t *testing.T) {
	t.Parallel()

	all := []migration{
		{version: 1, name: "first", file: "0001_first.sql"},
		{version: 2, name: "second", file: "0002_second.sql"},
		{version: 3, name: "third", file: "0003_third.sql"},
	}

	tests := []struct {
		name    string
		applied map[int64]bool
		want    []int64
		wantErr error
	}{
		{name: "empty database gets everything", applied: map[int64]bool{}, want: []int64{1, 2, 3}},
		{name: "only the new ones", applied: map[int64]bool{1: true}, want: []int64{2, 3}},
		{name: "nothing to do", applied: map[int64]bool{1: true, 2: true, 3: true}},
		{name: "database is ahead of the binary", applied: map[int64]bool{1: true, 4: true}, wantErr: ErrUnknownMigration},
		{name: "gap below an applied version", applied: map[int64]bool{1: true, 3: true}, wantErr: ErrOutOfOrder},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := pendingMigrations(all, tt.applied)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("pendingMigrations() error = %v, want %v", err, tt.wantErr)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("pendingMigrations() = %+v, want versions %v", got, tt.want)
			}
			for i := range got {
				if got[i].version != tt.want[i] {
					t.Errorf("pendingMigrations()[%d] = version %d, want %d", i, got[i].version, tt.want[i])
				}
			}
		})
	}
}
