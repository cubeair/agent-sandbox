// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package vfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// spoolFiles returns the files the FS has hydrated or created.
func spoolFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir spool: %v", err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestCreateWriteRead(t *testing.T) {
	f := newFixture(t)
	f.write("base.txt", "base content")
	f.build()
	spool := t.TempDir()
	fs := f.open(Options{SpoolDir: spool})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "new.txt", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("Open create: %v", err)
	}
	if _, err := handle.Write([]byte("hello")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := handle.Seek(0, 0); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	buf := make([]byte, 5)
	if _, err := handle.Read(buf); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(buf) != "hello" {
		t.Fatalf("Read = %q", buf)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	attr, err := fs.Stat(ctx, "new.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if attr.Size != 5 || attr.Kind != KindFile || attr.Mode != 0o600 {
		t.Fatalf("attr = %+v", attr)
	}
	if got := readAll(t, fs, "new.txt"); got != "hello" {
		t.Fatalf("readAll = %q", got)
	}
	// Only the created file is in the spool; the base file stayed virtual.
	if names := spoolFiles(t, spool); len(names) != 1 {
		t.Fatalf("spool holds %v, want one file", names)
	}
	// Opening the same path again without O_TRUNC keeps the content.
	again, err := fs.Open(ctx, "new.txt", os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("Open existing: %v", err)
	}
	defer again.Close()
	if _, err := again.Write([]byte("!")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := readAll(t, fs, "new.txt"); got != "!ello" {
		t.Fatalf("readAll after overwrite = %q", got)
	}
}

func TestUnmodifiedFileStaysVirtual(t *testing.T) {
	f := newFixture(t)
	f.write("base.txt", "unchanged")
	f.build()
	spool := t.TempDir()
	fs := f.open(Options{SpoolDir: spool})
	if got := readAll(t, fs, "base.txt"); got != "unchanged" {
		t.Fatalf("readAll = %q", got)
	}
	if names := spoolFiles(t, spool); len(names) != 0 {
		t.Fatalf("reading materialized %v", names)
	}
}

func TestWriteHydratesWholeFile(t *testing.T) {
	f := newFixture(t)
	f.write("base.txt", "0123456789")
	f.build()
	spool := t.TempDir()
	fs := f.open(Options{SpoolDir: spool})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "base.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	if _, err := handle.WriteAt([]byte("XY"), 2); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	attr, err := handle.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if attr.Size != 10 {
		t.Fatalf("size = %d, want 10", attr.Size)
	}
	if names := spoolFiles(t, spool); len(names) != 1 {
		t.Fatalf("spool holds %v, want the hydrated file", names)
	}
	if got := readAll(t, fs, "base.txt"); got != "01XY456789" {
		t.Fatalf("content = %q", got)
	}
}

func TestTruncateGrowAndShrink(t *testing.T) {
	f := newFixture(t)
	f.write("base.txt", "abcdefgh")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	if err := fs.Truncate(ctx, "base.txt", 3); err != nil {
		t.Fatalf("Truncate down: %v", err)
	}
	if got := readAll(t, fs, "base.txt"); got != "abc" {
		t.Fatalf("after shrink = %q", got)
	}
	if err := fs.Truncate(ctx, "base.txt", 6); err != nil {
		t.Fatalf("Truncate up: %v", err)
	}
	if got := readAll(t, fs, "base.txt"); got != "abc\x00\x00\x00" {
		t.Fatalf("after grow = %q", got)
	}
	if err := fs.Truncate(ctx, "missing.txt", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Truncate missing = %v", err)
	}
}

func TestRenameKeepsOpenHandles(t *testing.T) {
	f := newFixture(t)
	f.write("old.txt", "payload")
	f.mkdir("dir")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "old.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	if err := fs.Rename(ctx, "old.txt", "dir/new.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := fs.Stat(ctx, "old.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after rename = %v", err)
	}
	buf := make([]byte, 7)
	if _, err := handle.ReadAt(buf, 0); err != nil || string(buf) != "payload" {
		t.Fatalf("read through a renamed handle = %q, %v", buf, err)
	}
	if got := readAll(t, fs, "dir/new.txt"); got != "payload" {
		t.Fatalf("content at new path = %q", got)
	}

	// Renaming onto an existing file replaces it.
	f2 := newFixture(t)
	f2.write("a.txt", "a")
	f2.write("b.txt", "b")
	f2.build()
	fs2 := f2.open(Options{SpoolDir: t.TempDir()})
	if err := fs2.Rename(ctx, "a.txt", "b.txt"); err != nil {
		t.Fatalf("Rename over: %v", err)
	}
	if _, err := fs2.Stat(ctx, "a.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("source still exists: %v", err)
	}
	if got := readAll(t, fs2, "b.txt"); got != "a" {
		t.Fatalf("destination = %q", got)
	}
}

func TestRenameIntoOwnSubtreeIsRejected(t *testing.T) {
	f := newFixture(t)
	f.mkdir("dir/sub")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	if err := fs.Rename(context.Background(), "dir", "dir/sub/dir"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Rename into own subtree = %v", err)
	}
}

// TestHandleChmodFollowsRename is the fchmod regression: a handle keeps the node
// it was opened for, so a chmod through it must land on that file even after a
// rename moved the path.
func TestHandleChmodFollowsRename(t *testing.T) {
	f := newFixture(t)
	f.write("old.txt", "payload")
	f.write("other.txt", "other")
	f.mkdir("dir")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "old.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	before, err := fs.Stat(ctx, "other.txt")
	if err != nil {
		t.Fatalf("Stat other: %v", err)
	}
	if err := fs.Rename(ctx, "old.txt", "dir/new.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := handle.Chmod(0o640); err != nil {
		t.Fatalf("Chmod through a renamed handle: %v", err)
	}
	attr, err := fs.Stat(ctx, "dir/new.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if attr.Mode != 0o640 {
		t.Fatalf("mode at the new path = %o, want 640", attr.Mode)
	}
	after, err := fs.Stat(ctx, "other.txt")
	if err != nil {
		t.Fatalf("Stat other after chmod: %v", err)
	}
	if after.Mode != before.Mode {
		t.Fatalf("unrelated file changed from %o to %o", before.Mode, after.Mode)
	}
}

func TestRemoveAndNotEmpty(t *testing.T) {
	f := newFixture(t)
	f.write("dir/file.txt", "x")
	f.write("solo.txt", "y")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	if err := fs.Remove(ctx, "dir"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Remove non-empty directory = %v", err)
	}
	if err := fs.Remove(ctx, "solo.txt"); err != nil {
		t.Fatalf("Remove file: %v", err)
	}
	if _, err := fs.Stat(ctx, "solo.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat after remove = %v", err)
	}
	if err := fs.Remove(ctx, "solo.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Remove = %v", err)
	}
	if err := fs.Remove(ctx, "dir/file.txt"); err != nil {
		t.Fatalf("Remove child: %v", err)
	}
	if err := fs.Remove(ctx, "dir"); err != nil {
		t.Fatalf("Remove empty directory: %v", err)
	}
}

func TestRemoveKeepsOpenHandleReadable(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "still here")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	handle, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	if err := fs.Remove(ctx, "a.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	buf := make([]byte, 10)
	if _, err := handle.ReadAt(buf, 0); err != nil || string(buf) != "still here" {
		t.Fatalf("read through removed handle = %q, %v", buf, err)
	}
}

func TestMkdirAndEmptyDirectorySurvivesSnapshot(t *testing.T) {
	f := newFixture(t)
	f.build()
	spool := t.TempDir()
	fs := f.open(Options{SpoolDir: spool})
	ctx := context.Background()
	if err := fs.Mkdir(ctx, "empty", 0o750); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := fs.Mkdir(ctx, "empty", 0o750); !errors.Is(err, ErrExists) {
		t.Fatalf("second Mkdir = %v", err)
	}
	if err := fs.Mkdir(ctx, "no/parent", 0o750); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Mkdir with a missing parent = %v", err)
	}
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.Stats.Dirs != 2 {
		t.Fatalf("snapshot dirs = %d", result.Stats.Dirs)
	}
}

func TestReadOnlyVolumeRejectsWrites(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "x")
	f.build()
	fs := f.open(Options{ReadOnly: true})
	ctx := context.Background()
	if _, err := fs.Open(ctx, "a.txt", os.O_WRONLY, 0); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Open for write = %v", err)
	}
	// O_CREATE only fails when it would create: POSIX treats O_CREAT without
	// O_EXCL on an existing file as an ordinary open, and that works here too.
	if _, err := fs.Open(ctx, "new.txt", os.O_RDONLY|os.O_CREATE, 0o644); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("O_CREATE for a missing file on a read-only volume = %v, want ErrReadOnly", err)
	}
	existing, err := fs.Open(ctx, "a.txt", os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("O_CREATE for an existing file on a read-only volume = %v, want success", err)
	}
	defer existing.Close()
	buf := make([]byte, 1)
	if _, err := existing.ReadAt(buf, 0); err != nil || string(buf) != "x" {
		t.Fatalf("read through an open-or-create handle = %q, %v", buf, err)
	}
	if _, err := fs.Open(ctx, "a.txt", os.O_RDONLY|os.O_CREATE|os.O_EXCL, 0o644); !errors.Is(err, ErrExists) {
		t.Fatalf("O_CREATE|O_EXCL for an existing file = %v, want ErrExists", err)
	}
	if err := fs.Mkdir(ctx, "dir", 0o755); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Mkdir = %v", err)
	}
	if err := fs.Remove(ctx, "a.txt"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Remove = %v", err)
	}
	// Reading still works.
	if got := readAll(t, fs, "a.txt"); got != "x" {
		t.Fatalf("readAll = %q", got)
	}
}

func TestAppendWritesAtEnd(t *testing.T) {
	f := newFixture(t)
	f.write("log.txt", "start")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	handle, err := fs.Open(ctx, "log.txt", os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	if _, err := handle.Write([]byte("-more")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := handle.Seek(0, 0); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	buf := make([]byte, 10)
	n, err := handle.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(buf[:n]) != "start-more" {
		t.Fatalf("content = %q", buf[:n])
	}
}

func TestTruncDoNotTouchSpoolForOTrunc(t *testing.T) {
	f := newFixture(t)
	f.write("big.txt", distinctContent(200))
	f.build()
	spool := t.TempDir()
	fs := f.open(Options{SpoolDir: spool})
	ctx := context.Background()
	handle, err := fs.Open(ctx, "big.txt", os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	if _, err := handle.Write([]byte("fresh")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := readAll(t, fs, "big.txt"); got != "fresh" {
		t.Fatalf("content = %q", got)
	}
	names := spoolFiles(t, spool)
	if len(names) != 1 {
		t.Fatalf("spool holds %v", names)
	}
	info, err := os.Stat(filepath.Join(spool, names[0]))
	if err != nil {
		t.Fatalf("Stat spool file: %v", err)
	}
	if info.Size() != 5 {
		t.Fatalf("O_TRUNC hydrated the old content: spool file is %d bytes", info.Size())
	}
}

// TestSnapshotAfterCreateEmptyFile covers the most common agent action there is:
// create a file and snapshot before writing anything to it.
func TestSnapshotAfterCreateEmptyFile(t *testing.T) {
	f := newFixture(t)
	f.write("keep.txt", "keep")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "new.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open(O_CREATE): %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Snapshot reads the spool of every spooled node, so the empty file has to
	// exist on disk even though nothing was written to it.
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot after creating an empty file: %v", err)
	}
	if result.Stats.Files != 2 {
		t.Fatalf("snapshot files = %d, want 2", result.Stats.Files)
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), result.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	restored := f.open(Options{ID: result.ID, ReadOnly: true})
	if got := readAll(t, restored, "new.txt"); got != "" {
		t.Fatalf("new.txt in the new snapshot = %q, want empty", got)
	}
	if got := readAll(t, restored, "keep.txt"); got != "keep" {
		t.Fatalf("keep.txt in the new snapshot = %q", got)
	}
}

// TestSnapshotAfterTruncate snapshots a file that O_TRUNC emptied.
func TestSnapshotAfterTruncate(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "0123456789")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "a.txt", os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("Open(O_TRUNC): %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot after O_TRUNC: %v", err)
	}
	if result.Stats.Bytes != 0 {
		t.Fatalf("snapshot bytes = %d, want 0", result.Stats.Bytes)
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), result.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	restored := f.open(Options{ID: result.ID, ReadOnly: true})
	if got := readAll(t, restored, "a.txt"); got != "" {
		t.Fatalf("a.txt after O_TRUNC = %q, want empty", got)
	}
}

// TestTruncateGrowsWithZerosAndPersists exercises explicit truncation in both
// directions and checks that a snapshot, a reopen, and a restore all report the
// same size and bytes.
func TestTruncateGrowsWithZerosAndPersists(t *testing.T) {
	f := newFixture(t)
	original := strings.Repeat("x", 100)
	f.write("a.txt", original)
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	if err := fs.Truncate(ctx, "a.txt", 600); err != nil {
		t.Fatalf("Truncate up: %v", err)
	}
	attr, err := fs.Stat(ctx, "a.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if attr.Size != 600 {
		t.Fatalf("size after grow = %d, want 600", attr.Size)
	}
	grown := readAll(t, fs, "a.txt")
	if len(grown) != 600 {
		t.Fatalf("read after grow = %d bytes, want 600", len(grown))
	}
	if grown[:100] != original {
		t.Fatal("growing rewrote the original bytes")
	}
	for i := 100; i < 600; i++ {
		if grown[i] != 0 {
			t.Fatalf("byte %d after grow = %q, want zero", i, grown[i])
		}
	}

	if err := fs.Truncate(ctx, "a.txt", 100); err != nil {
		t.Fatalf("Truncate down: %v", err)
	}
	if got := readAll(t, fs, "a.txt"); got != original {
		t.Fatalf("read after shrink = %q, want the original 100 bytes", got)
	}

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.Stats.Bytes != 100 {
		t.Fatalf("snapshot bytes = %d, want 100", result.Stats.Bytes)
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), result.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	reopened := f.open(Options{ID: result.ID, SpoolDir: t.TempDir()})
	attr, err = reopened.Stat(ctx, "a.txt")
	if err != nil {
		t.Fatalf("Stat reopened: %v", err)
	}
	if attr.Size != 100 {
		t.Fatalf("reopened size = %d, want 100", attr.Size)
	}
	if got := readAll(t, reopened, "a.txt"); got != original {
		t.Fatalf("reopened content = %q, want the original 100 bytes", got)
	}

	target := filepath.Join(t.TempDir(), "restore")
	if _, err := Restore(ctx, f.snaps, f.openCache(), result.ID, RestoreOptions{Target: target}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := os.ReadFile(filepath.Join(target, "a.txt"))
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if string(restored) != original {
		t.Fatalf("restored content = %q, want the original 100 bytes", restored)
	}
}

// TestOTruncAndTruncateAgree pins that opening with O_TRUNC and calling
// Truncate(0) leave a file in the same state.
func TestOTruncAndTruncateAgree(t *testing.T) {
	f := newFixture(t)
	f.write("open.txt", strings.Repeat("a", 600))
	f.write("explicit.txt", strings.Repeat("b", 600))
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "open.txt", os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("Open(O_TRUNC): %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := fs.Truncate(ctx, "explicit.txt", 0); err != nil {
		t.Fatalf("Truncate(0): %v", err)
	}
	for _, name := range []string{"open.txt", "explicit.txt"} {
		attr, err := fs.Stat(ctx, name)
		if err != nil {
			t.Fatalf("Stat %s: %v", name, err)
		}
		if attr.Size != 0 {
			t.Fatalf("%s size = %d, want 0", name, attr.Size)
		}
		if got := readAll(t, fs, name); got != "" {
			t.Fatalf("%s content = %q, want empty", name, got)
		}
	}
}

// TestSharedSpoolDirKeepsVolumesSeparate checks that two volumes pointed at one
// spool directory cannot overwrite each other's files. Sequence numbers restart
// in every volume, so the names need a per-volume prefix.
func TestSharedSpoolDirKeepsVolumesSeparate(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "0123456789")
	f.build()
	spool := t.TempDir()
	ctx := context.Background()

	first := f.open(Options{SpoolDir: spool})
	firstHandle, err := first.Open(ctx, "a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open first: %v", err)
	}
	defer firstHandle.Close()
	if _, err := firstHandle.WriteAt([]byte("AAA"), 0); err != nil {
		t.Fatalf("first write: %v", err)
	}

	second := f.open(Options{SpoolDir: spool})
	secondHandle, err := second.Open(ctx, "a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open second: %v", err)
	}
	defer secondHandle.Close()
	if _, err := secondHandle.WriteAt([]byte("BBB"), 0); err != nil {
		t.Fatalf("second write: %v", err)
	}

	if got := readAll(t, first, "a.txt"); got != "AAA3456789" {
		t.Fatalf("first volume reads %q after the second volume wrote, want %q", got, "AAA3456789")
	}
	if got := readAll(t, second, "a.txt"); got != "BBB3456789" {
		t.Fatalf("second volume reads %q, want %q", got, "BBB3456789")
	}
	if names := spoolFiles(t, spool); len(names) != 2 {
		t.Fatalf("spool holds %v, want one file per volume", names)
	}
}
