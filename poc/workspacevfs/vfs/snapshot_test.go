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
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

func TestSnapshotFromOverlay(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "alpha")
	f.write("b.txt", "beta")
	f.write("dir/c.txt", "gamma")
	f.build()
	base := f.id
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	edited, err := fs.Open(ctx, "a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := edited.WriteAt([]byte("ALPHA"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	edited.Close()
	if err := fs.Remove(ctx, "b.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := fs.Mkdir(ctx, "newdir", 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	created, err := fs.Open(ctx, "newdir/new.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := created.Write([]byte("delta")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	created.Close()

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.Stats.Files != 3 || result.Stats.Dirs != 3 {
		t.Fatalf("stats = %+v", result.Stats)
	}
	if result.ReusedObjects == 0 {
		t.Fatal("snapshot reused no objects")
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), result.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	diff, err := Diff(ctx, f.snaps, f.openCache(), base, result.ID)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if want := []string{"a.txt"}; !equalStrings(diff.Modified, want) {
		t.Fatalf("modified = %v, want %v", diff.Modified, want)
	}
	if want := []string{"b.txt"}; !equalStrings(diff.Removed, want) {
		t.Fatalf("removed = %v, want %v", diff.Removed, want)
	}
	if want := []string{"newdir", "newdir/new.txt"}; !equalStrings(diff.Added, want) {
		t.Fatalf("added = %v, want %v", diff.Added, want)
	}
	if len(diff.TypeChanged) != 0 {
		t.Fatalf("typeChanged = %v", diff.TypeChanged)
	}

	target := t.TempDir()
	restore, err := Restore(ctx, f.snaps, f.openCache(), result.ID, RestoreOptions{Target: target})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if restore.Files != 3 || restore.Dirs != 3 {
		t.Fatalf("restore = %+v", restore)
	}
	if got := readRestored(t, target, "a.txt"); got != "ALPHA" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := readRestored(t, target, "newdir/new.txt"); got != "delta" {
		t.Fatalf("newdir/new.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(target, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("removed file came back: %v", err)
	}
}

func TestRestoreRoundTrip(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello")
	f.write("nested/deep/b.bin", distinctContent(300))
	f.mkdir("empty")
	f.symlink("link", "nested/deep/b.bin")
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(filepath.Join(f.src, "a.txt"), stamp, stamp); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	if err := os.Chmod(filepath.Join(f.src, "a.txt"), 0o640); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	f.build()

	fresh := newFixture(t)
	fresh.id = f.id
	fresh.snaps = f.snaps
	fresh.objects = f.objects
	target := t.TempDir()
	result, err := Restore(context.Background(), f.snaps, f.openCache(), f.id, RestoreOptions{Target: target})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if result.Files != 2 || result.Symlinks != 1 || result.Dirs != 4 {
		t.Fatalf("restore = %+v", result)
	}
	// Compare the restored tree with the source tree.
	err = filepath.WalkDir(f.src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(f.src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		restored := filepath.Join(target, rel)
		mirror, err := os.Lstat(restored)
		if err != nil {
			return err
		}
		if info.Mode().Type() != mirror.Mode().Type() {
			return errors.New("type mismatch at " + rel)
		}
		switch {
		case info.IsDir():
			if info.Mode().Perm() != mirror.Mode().Perm() {
				return errors.New("mode mismatch at " + rel)
			}
		case info.Mode()&os.ModeSymlink != 0:
			want, _ := os.Readlink(path)
			got, _ := os.Readlink(restored)
			if want != got {
				return errors.New("symlink target mismatch at " + rel)
			}
		default:
			want, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			got, err := os.ReadFile(restored)
			if err != nil {
				return err
			}
			if string(want) != string(got) {
				return errors.New("content mismatch at " + rel)
			}
			if delta := mirror.ModTime().Sub(info.ModTime()); delta > time.Second || delta < -time.Second {
				return errors.New("mtime mismatch at " + rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("restored tree: %v", err)
	}
	if _, err := Verify(context.Background(), f.snaps, f.openCache(), f.id); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestSnapshotSharesUnchangedContent(t *testing.T) {
	f := newFixture(t)
	for i := range 10 {
		f.write(filepath.ToSlash(filepath.Join("dir", string(rune('a'+i))+".txt")), distinctContent(100))
	}
	base := f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	handle, err := fs.Open(ctx, "dir/a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := handle.WriteAt([]byte("X"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	handle.Close()

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.ID == base {
		t.Fatal("snapshot after an edit has the base ID")
	}
	diff, err := Diff(ctx, f.snaps, f.openCache(), base, result.ID)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if len(diff.Modified) != 1 || len(diff.Added) != 0 || len(diff.Removed) != 0 {
		t.Fatalf("diff = %+v", diff)
	}
	// One changed chunk plus one file object plus the two tree objects on the
	// path. Everything else is shared.
	if result.NewObjects > 4 {
		t.Fatalf("an edit wrote %d new objects (%d bytes)", result.NewObjects, result.NewBytes)
	}
}

func TestSequentialOverlaySnapshotsKeepEarlierPacksAndContent(t *testing.T) {
	f := newFixture(t)
	f.write("seed.txt", "seed")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	write := func(name, content string) {
		h, err := fs.Open(ctx, name, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := h.Write([]byte(content)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		h.Close()
	}
	write("a.txt", "alpha")
	write("b.txt", "beta")
	first, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("first Snapshot: %v", err)
	}
	edit, err := fs.Open(ctx, "a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open a.txt: %v", err)
	}
	if _, err := edit.WriteAt([]byte("ALPHA"), 0); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	edit.Close()
	second, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("second Snapshot: %v", err)
	}
	firstSnap, err := f.snaps.LoadSnapshot(ctx, first.ID)
	if err != nil {
		t.Fatalf("load first snapshot: %v", err)
	}
	secondSnap, err := f.snaps.LoadSnapshot(ctx, second.ID)
	if err != nil {
		t.Fatalf("load second snapshot: %v", err)
	}
	// The second snapshot must carry every pack the first one wrote as well as
	// its own, otherwise reusing an unchanged file digest loses its objects.
	for _, pack := range firstSnap.Packs {
		found := false
		for _, candidate := range secondSnap.Packs {
			if candidate == pack {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("second snapshot packs %v dropped first snapshot pack %s", secondSnap.Packs, pack)
		}
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), second.ID); err != nil {
		t.Fatalf("Verify second snapshot: %v", err)
	}
	reopened := f.open(Options{ID: second.ID, SpoolDir: t.TempDir()})
	read := func(name string, want string) {
		h, err := reopened.Open(ctx, name, os.O_RDONLY, 0)
		if err != nil {
			t.Fatalf("reopen %s: %v", name, err)
		}
		defer h.Close()
		buf := make([]byte, len(want))
		if n, err := h.ReadAt(buf, 0); err != nil && n != len(want) {
			t.Fatalf("read %s: n=%d err=%v", name, n, err)
		}
		if got := string(buf); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	read("a.txt", "ALPHA")
	read("b.txt", "beta")
}

func TestDiffTypeChanged(t *testing.T) {
	f := newFixture(t)
	f.write("thing", "file")
	base := f.build()

	second := newFixture(t)
	second.snaps = f.snaps
	second.objects = f.objects
	second.id = base
	// Remove the file and create the directory through the overlay, so the
	// snapshot records the type change.
	live := second.open(Options{ID: base, Writes: f.objects})
	ctx := context.Background()
	if err := live.Remove(ctx, "thing"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := live.Mkdir(ctx, "thing", 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	handle, err := live.Open(ctx, "thing/inner", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := handle.Write([]byte("now a directory")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	handle.Close()
	result, err := live.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	diff, err := Diff(ctx, f.snaps, f.openCache(), base, result.ID)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if want := []string{"thing"}; !equalStrings(diff.TypeChanged, want) {
		t.Fatalf("typeChanged = %v, want %v", diff.TypeChanged, want)
	}
	if want := []string{"thing", "thing/inner"}; !equalStrings(diff.Added, want) {
		t.Fatalf("added = %v, want %v", diff.Added, want)
	}
	if want := []string{"thing"}; !equalStrings(diff.Removed, want) {
		t.Fatalf("removed = %v, want %v", diff.Removed, want)
	}
}

func TestVerifyRejectsInconsistentStats(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello")
	f.build()
	ctx := context.Background()
	snapshot, err := f.snaps.LoadSnapshot(ctx, f.id)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	tampered := *snapshot
	tampered.Stats.Bytes = snapshot.Stats.Bytes + 1
	id, _, err := f.snaps.SaveSnapshot(ctx, &tampered, store.SnapshotMeta{})
	if err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), id); !errors.Is(err, ErrCorruptManifest) {
		t.Fatalf("Verify = %v, want ErrCorruptManifest", err)
	}
}

func TestVerifyDetectsMissingChunk(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello world")
	f.build()
	ctx := context.Background()
	snapshot, err := f.snaps.LoadSnapshot(ctx, f.id)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	tree, err := loadTreeObject(ctx, f.openCache(), snapshot.Root)
	if err != nil {
		t.Fatalf("loadTreeObject: %v", err)
	}
	entry := tree.Entries[0]
	data, err := f.objects.Get(ctx, entry.Digest)
	if err != nil {
		t.Fatalf("Get file object: %v", err)
	}
	object, err := format.DecodeFileObject(data, f.layout)
	if err != nil {
		t.Fatalf("DecodeFileObject: %v", err)
	}
	f.objects.Delete(object.Chunks[0].Digest)
	if _, err := Verify(ctx, f.snaps, f.openCache(), f.id); !errors.Is(err, ErrChunkMissing) {
		t.Fatalf("Verify = %v, want ErrChunkMissing", err)
	}
}

// readRestored reads a file below dir.
func readRestored(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

// equalStrings reports whether two string slices are equal.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSnapshotOfEmptyWorkspace covers the zero-file case, where the chunk
// statistics and the root tree object have no entries.
func TestSnapshotOfEmptyWorkspace(t *testing.T) {
	f := newFixture(t)
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	result, err := fs.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.Stats.Files != 0 || result.Stats.Dirs != 1 || result.Stats.Chunks != 0 {
		t.Fatalf("stats = %+v", result.Stats)
	}
	target := t.TempDir()
	if _, err := Restore(context.Background(), f.snaps, f.openCache(), result.ID, RestoreOptions{Target: target}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("restored empty workspace with %v", entries)
	}
}

// TestSnapshotExcludeAndIgnoreMTime covers the build options the CLI exposes.
func TestSnapshotExcludeAndIgnoreMTime(t *testing.T) {
	f := newFixture(t)
	f.write("keep.txt", "keep")
	f.write("skip.txt", "skip")
	f.write("cache/data", "cache")
	result, err := Build(context.Background(), f.snaps, f.objects, f.src, BuildOptions{
		Layout:      f.layout,
		IgnoreMTime: true,
		Exclude:     []string{"skip.txt", "cache"},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if result.Stats.Files != 1 {
		t.Fatalf("stats = %+v", result.Stats)
	}
	result.ID = unpackSnapshotForTest(t, f.snaps, f.objects, result.ID)
	snapshot, err := f.snaps.LoadSnapshot(context.Background(), result.ID)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	tree, err := loadTreeObject(context.Background(), f.openCache(), snapshot.Root)
	if err != nil {
		t.Fatalf("loadTreeObject: %v", err)
	}
	if len(tree.Entries) != 1 || tree.Entries[0].Name != "keep.txt" {
		t.Fatalf("tree = %+v", tree.Entries)
	}
	if tree.Entries[0].ModTimeNs != 0 {
		t.Fatalf("mtime = %d, want 0", tree.Entries[0].ModTimeNs)
	}
}

// TestBuildMetadataBytesExcludeContent checks that the reported metadata size is
// the serialized tree and file objects, not the chunks behind them.
func TestBuildMetadataBytesExcludeContent(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello")
	f.write("nested/b.bin", distinctContent(300))
	f.mkdir("empty")
	result, err := Build(context.Background(), f.snaps, f.objects, f.src, BuildOptions{Layout: f.layout})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if result.MetaBytes == 0 {
		t.Fatal("metadata bytes = 0")
	}
	// New bytes cover every chunk and metadata object plus the JSON header
	// line each pack adds.
	if want := result.Stats.ChunkBytes + result.MetaBytes; result.NewBytes < want {
		t.Fatalf("new bytes = %d, want at least chunks %d + metadata %d = %d",
			result.NewBytes, result.Stats.ChunkBytes, result.MetaBytes, want)
	} else if overhead := result.NewBytes - want; overhead >= want {
		t.Fatalf("pack headers added %d bytes to %d payload bytes", overhead, want)
	}
	if result.MetaBytes >= result.NewBytes {
		t.Fatalf("metadata %d swallows the content of %d new bytes", result.MetaBytes, result.NewBytes)
	}
}

// A snapshot skip drops entries from what the volume writes without hiding them
// from the live tree: the session keeps using its git metadata and caches while
// the snapshot it saves carries only the workspace.
func TestSnapshotSkipDropsEntriesFromTheSnapshotOnly(t *testing.T) {
	f := newFixture(t)
	f.write("keep.txt", "keep")
	f.write(".git/HEAD", "ref: refs/heads/main")
	f.write("cache/data", "cache")
	base := f.build()
	skip := func(rel string, _ bool) bool {
		return rel == ".git" || rel == "cache"
	}
	live := f.open(Options{SpoolDir: t.TempDir(), SnapshotSkip: skip})
	ctx := context.Background()
	if _, err := live.Stat(ctx, "cache/data"); err != nil {
		t.Fatalf("skipped entry is not visible in the live tree: %v", err)
	}
	handle, err := live.Open(ctx, "keep.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := handle.WriteAt([]byte("K"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	handle.Close()
	result, err := live.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.ID == base {
		t.Fatal("the edited keep.txt did not change the snapshot")
	}
	check := f.open(Options{ID: result.ID, ReadOnly: true})
	entries, err := check.ReadDir(ctx, ".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	if len(names) != 1 || names[0] != "keep.txt" {
		t.Fatalf("snapshot root = %v, want only keep.txt", names)
	}
}
