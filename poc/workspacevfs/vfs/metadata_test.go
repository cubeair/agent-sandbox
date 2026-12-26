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
	"testing"
	"time"
)

// TestSymlinkSurvivesSnapshotAndRestore creates a link in the overlay, checks
// that lookup does not follow it, then snapshots and restores. A tool that
// writes a symlink must find the same link after the round trip.
func TestSymlinkSurvivesSnapshotAndRestore(t *testing.T) {
	f := newFixture(t)
	f.write("target.txt", "hello")
	f.build()
	ctx := context.Background()
	fs := f.open(Options{SpoolDir: t.TempDir()})

	if err := fs.Symlink(ctx, "link", "target.txt"); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	target, err := fs.Readlink(ctx, "link")
	if err != nil {
		t.Fatalf("Readlink: %v", err)
	}
	if target != "target.txt" {
		t.Fatalf("target = %q", target)
	}
	attr, err := fs.Lstat(ctx, "link")
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if attr.Kind != KindSymlink || attr.LinkTarget != "target.txt" {
		t.Fatalf("lstat = %+v", attr)
	}
	if _, err := fs.Lstat(ctx, "link"); err != nil {
		t.Fatalf("Lstat does not follow but must succeed: %v", err)
	}
	// Stat follows the link, so it reports the file.
	if followed, err := fs.Stat(ctx, "link"); err != nil || followed.Kind != KindFile {
		t.Fatalf("Stat through link = %+v, %v", followed, err)
	}

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.Stats.Symlinks != 1 {
		t.Fatalf("snapshot stats = %+v", result.Stats)
	}
	targetDir := t.TempDir()
	if _, err := Restore(ctx, f.snaps, f.openCache(), result.ID, RestoreOptions{Target: targetDir}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	info, err := os.Lstat(filepath.Join(targetDir, "link"))
	if err != nil {
		t.Fatalf("Lstat restored link: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("restored entry is %v, want a symlink", info.Mode())
	}
	restoredTarget, err := os.Readlink(filepath.Join(targetDir, "link"))
	if err != nil {
		t.Fatalf("Readlink restored link: %v", err)
	}
	if restoredTarget != "target.txt" {
		t.Fatalf("restored target = %q", restoredTarget)
	}

	// Reopening the new snapshot must show the link too, not a file.
	reopened := f.open(Options{ID: result.ID, SpoolDir: t.TempDir()})
	attr, err = reopened.Lstat(ctx, "link")
	if err != nil {
		t.Fatalf("Lstat on the new snapshot: %v", err)
	}
	if attr.Kind != KindSymlink {
		t.Fatalf("reopened entry = %+v", attr)
	}
}

// TestChmodPersistsThroughSnapshot checks that a mode change in the overlay is
// visible to getattr and survives a snapshot and a reopen.
func TestChmodPersistsThroughSnapshot(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "x")
	f.build()
	ctx := context.Background()
	fs := f.open(Options{SpoolDir: t.TempDir()})

	if err := fs.Chmod(ctx, "a.txt", 0o600); err != nil {
		t.Fatalf("Chmod 600: %v", err)
	}
	if attr, err := fs.Lstat(ctx, "a.txt"); err != nil || attr.Mode != 0o600 {
		t.Fatalf("mode after chmod 600 = %o, %v", attr.Mode, err)
	}
	if err := fs.Chmod(ctx, "a.txt", 0o644); err != nil {
		t.Fatalf("Chmod 644: %v", err)
	}
	if attr, err := fs.Lstat(ctx, "a.txt"); err != nil || attr.Mode != 0o644 {
		t.Fatalf("mode after chmod 644 = %o, %v", attr.Mode, err)
	}

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	reopened := f.open(Options{ID: result.ID, SpoolDir: t.TempDir()})
	if attr, err := reopened.Lstat(ctx, "a.txt"); err != nil || attr.Mode != 0o644 {
		t.Fatalf("mode after reopen = %o, %v", attr.Mode, err)
	}
	targetDir := t.TempDir()
	if _, err := Restore(ctx, f.snaps, f.openCache(), result.ID, RestoreOptions{Target: targetDir}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	info, err := os.Stat(filepath.Join(targetDir, "a.txt"))
	if err != nil {
		t.Fatalf("Stat restored file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("restored mode = %o, want 644", got)
	}
}

// TestChmodReadOnlyIsEROFS checks the read-only volume refuses the change with
// the error a mount would translate to EROFS.
func TestChmodReadOnlyIsEROFS(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "x")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir(), ReadOnly: true})
	if err := fs.Chmod(context.Background(), "a.txt", 0o600); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("chmod on a read-only volume = %v, want ErrReadOnly", err)
	}
}

// TestChtimesPersistsThroughSnapshot checks that a modification time changed in
// the overlay is visible to stat, survives a snapshot and a reopen, and is
// written when the snapshot is restored to a directory.
func TestChtimesPersistsThroughSnapshot(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "x")
	f.build()
	ctx := context.Background()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	want := time.Unix(1700000123, 0)

	if err := fs.Chtimes(ctx, "a.txt", want, want); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	if attr, err := fs.Lstat(ctx, "a.txt"); err != nil || !attr.ModTime.Equal(want) {
		t.Fatalf("mtime after Chtimes = %v, %v; want %v", attr.ModTime, err, want)
	}

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	reopened := f.open(Options{ID: result.ID, SpoolDir: t.TempDir()})
	if attr, err := reopened.Lstat(ctx, "a.txt"); err != nil || !attr.ModTime.Equal(want) {
		t.Fatalf("mtime after reopen = %v, %v; want %v", attr.ModTime, err, want)
	}
	targetDir := t.TempDir()
	if _, err := Restore(ctx, f.snaps, f.openCache(), result.ID, RestoreOptions{Target: targetDir}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	info, err := os.Stat(filepath.Join(targetDir, "a.txt"))
	if err != nil {
		t.Fatalf("Stat restored file: %v", err)
	}
	if got := info.ModTime().Unix(); got != want.Unix() {
		t.Fatalf("restored mtime = %d, want %d", got, want.Unix())
	}
}

// TestChtimesReadOnlyIsEROFS checks the read-only volume refuses time changes
// with the error a mount would translate to EROFS.
func TestChtimesReadOnlyIsEROFS(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "x")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir(), ReadOnly: true})
	if err := fs.Chtimes(context.Background(), "a.txt", time.Unix(1, 0), time.Unix(1, 0)); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("chtimes on a read-only volume = %v, want ErrReadOnly", err)
	}
}

// TestHardLinkCopiesContent pins the hard-link contract: a link materializes
// an independent copy of the content, refuses to replace an existing name, and
// does not alias later writes.
func TestHardLinkCopiesContent(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "x")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	if err := fs.Link(ctx, "a.txt", "b.txt"); err != nil {
		t.Fatalf("Link = %v, want success", err)
	}
	if got := readAll(t, fs, "a.txt"); got != "x" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := readAll(t, fs, "b.txt"); got != "x" {
		t.Fatalf("b.txt = %q", got)
	}
	if err := fs.Link(ctx, "a.txt", "b.txt"); !errors.Is(err, ErrExists) {
		t.Fatalf("Link over existing = %v, want ErrExists", err)
	}
	h, err := fs.Open(ctx, "b.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open b.txt: %v", err)
	}
	if _, err := h.WriteAt([]byte("y"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := readAll(t, fs, "a.txt"); got != "x" {
		t.Fatalf("a.txt changed after writing b.txt: %q", got)
	}
	if got := readAll(t, fs, "b.txt"); got != "y" {
		t.Fatalf("b.txt = %q, want y", got)
	}
}
