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
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

func TestDiffFilesReportsFileChanges(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "alpha")
	f.write("b.txt", "beta")
	f.write("dir/c.txt", "gamma")
	f.write("swap", "was-file")
	f.symlink("link", "a.txt")
	f.build()
	base := f.id
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	edited, err := fs.Open(ctx, "a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open a.txt: %v", err)
	}
	if _, err := edited.WriteAt([]byte("ALPHA"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	edited.Close()
	if err := fs.Remove(ctx, "b.txt"); err != nil {
		t.Fatalf("Remove b.txt: %v", err)
	}
	if err := fs.Mkdir(ctx, "newdir", 0o755); err != nil {
		t.Fatalf("Mkdir newdir: %v", err)
	}
	created, err := fs.Open(ctx, "newdir/new.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create newdir/new.txt: %v", err)
	}
	if _, err := created.Write([]byte("delta")); err != nil {
		t.Fatalf("write newdir/new.txt: %v", err)
	}
	created.Close()
	if err := fs.Remove(ctx, "link"); err != nil {
		t.Fatalf("Remove link: %v", err)
	}
	if err := fs.Symlink(ctx, "link", "dir/c.txt"); err != nil {
		t.Fatalf("Symlink link: %v", err)
	}
	if err := fs.Remove(ctx, "swap"); err != nil {
		t.Fatalf("Remove swap: %v", err)
	}
	if err := fs.Mkdir(ctx, "swap", 0o755); err != nil {
		t.Fatalf("Mkdir swap: %v", err)
	}
	nested, err := fs.Open(ctx, "swap/in.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create swap/in.txt: %v", err)
	}
	if _, err := nested.Write([]byte("nested")); err != nil {
		t.Fatalf("write swap/in.txt: %v", err)
	}
	nested.Close()

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	changes, err := DiffFiles(ctx, f.snaps, f.openCache(), base, result.ID)
	if err != nil {
		t.Fatalf("DiffFiles: %v", err)
	}
	want := []FileChange{
		{Path: "a.txt", Status: "M"},
		{Path: "b.txt", Status: "D"},
		{Path: "link", Status: "M"},
		{Path: "newdir/new.txt", Status: "A"},
		{Path: "swap", Status: "D"},
		{Path: "swap/in.txt", Status: "A"},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %+v, want %+v", changes, want)
	}
	same, err := DiffFiles(ctx, f.snaps, f.openCache(), result.ID, result.ID)
	if err != nil {
		t.Fatalf("DiffFiles same snapshot: %v", err)
	}
	if len(same) != 0 {
		t.Fatalf("same snapshot yielded changes: %+v", same)
	}
}

func TestDiffFilesSameDigestShortCircuits(t *testing.T) {
	f := newFixture(t)
	unknown := format.Digest(strings.Repeat("0", 64))
	changes, err := DiffFiles(context.Background(), f.snaps, f.openCache(), unknown, unknown)
	if err != nil {
		t.Fatalf("DiffFiles same digest: %v", err)
	}
	if changes == nil || len(changes) != 0 {
		t.Fatalf("changes = %#v, want empty non-nil slice", changes)
	}
}

func TestDiffFilesAgainstEmptySnapshot(t *testing.T) {
	f := newFixture(t)
	base := f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	created, err := fs.Open(ctx, "a.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create a.txt: %v", err)
	}
	if _, err := created.Write([]byte("alpha")); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	created.Close()
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	changes, err := DiffFiles(ctx, f.snaps, f.openCache(), base, result.ID)
	if err != nil {
		t.Fatalf("DiffFiles: %v", err)
	}
	want := []FileChange{{Path: "a.txt", Status: "A"}}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %+v, want %+v", changes, want)
	}
}

func TestDiffFilesExpandsDirectories(t *testing.T) {
	f := newFixture(t)
	f.write("gone/a.txt", "a")
	f.write("gone/sub/b.txt", "b")
	f.write("stay/keep.txt", "keep")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	for _, path := range []string{"gone/a.txt", "gone/sub/b.txt", "gone/sub", "gone"} {
		if err := fs.Remove(ctx, path); err != nil {
			t.Fatalf("Remove(%s): %v", path, err)
		}
	}
	if err := fs.Mkdir(ctx, "added", 0o755); err != nil {
		t.Fatalf("Mkdir added: %v", err)
	}
	if err := fs.Mkdir(ctx, "added/x", 0o755); err != nil {
		t.Fatalf("Mkdir added/x: %v", err)
	}
	created, err := fs.Open(ctx, "added/x/y.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create added/x/y.txt: %v", err)
	}
	if _, err := created.Write([]byte("new")); err != nil {
		t.Fatalf("write added/x/y.txt: %v", err)
	}
	created.Close()
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	changes, err := DiffFiles(ctx, f.snaps, f.openCache(), f.id, result.ID)
	if err != nil {
		t.Fatalf("DiffFiles: %v", err)
	}
	want := []FileChange{
		{Path: "added/x/y.txt", Status: "A"},
		{Path: "gone/a.txt", Status: "D"},
		{Path: "gone/sub/b.txt", Status: "D"},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %+v, want %+v", changes, want)
	}
}

func TestDiffFilesTypeChangeBetweenFileAndSymlinkIsOneModification(t *testing.T) {
	f := newFixture(t)
	f.write("target.txt", "target")
	f.write("file-to-link", "was a file")
	f.symlink("link-to-file", "target.txt")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	if err := fs.Remove(ctx, "file-to-link"); err != nil {
		t.Fatalf("Remove file-to-link: %v", err)
	}
	if err := fs.Symlink(ctx, "file-to-link", "target.txt"); err != nil {
		t.Fatalf("Symlink file-to-link: %v", err)
	}
	if err := fs.Remove(ctx, "link-to-file"); err != nil {
		t.Fatalf("Remove link-to-file: %v", err)
	}
	created, err := fs.Open(ctx, "link-to-file", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create link-to-file: %v", err)
	}
	if _, err := created.Write([]byte("now a file")); err != nil {
		t.Fatalf("write link-to-file: %v", err)
	}
	created.Close()
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	changes, err := DiffFiles(ctx, f.snaps, f.openCache(), f.id, result.ID)
	if err != nil {
		t.Fatalf("DiffFiles: %v", err)
	}
	want := []FileChange{
		{Path: "file-to-link", Status: "M"},
		{Path: "link-to-file", Status: "M"},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %+v, want %+v", changes, want)
	}
}

func TestDiffFilesRejectsDifferentChunkLayouts(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "alpha")
	base := f.build()
	other, err := Build(context.Background(), f.snaps, f.objects, f.src, BuildOptions{
		Layout: format.Layout{ChunkSize: 128, SmallFileMax: 16},
	})
	if err != nil {
		t.Fatalf("Build with other layout: %v", err)
	}
	_, err = DiffFiles(context.Background(), f.snaps, f.openCache(), base, other.ID)
	if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "different chunk layouts") {
		t.Fatalf("DiffFiles layout mismatch = %v, want ErrUnsupported with layout message", err)
	}
}

func TestDiffFilesErrorsOnMissingOrCorruptSnapshot(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "alpha")
	base := f.build()
	ctx := context.Background()
	cache := f.openCache()
	missing := format.Digest(strings.Repeat("0", 64))
	if _, err := DiffFiles(ctx, f.snaps, cache, base, missing); err == nil || !strings.Contains(err.Error(), "load next snapshot") {
		t.Fatalf("missing next snapshot error = %v", err)
	}
	if _, err := DiffFiles(ctx, f.snaps, cache, missing, base); err == nil || !strings.Contains(err.Error(), "load base snapshot") {
		t.Fatalf("missing base snapshot error = %v", err)
	}
	snapshot, err := f.snaps.LoadSnapshot(ctx, base)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	corrupt := *snapshot
	corrupt.Root = format.Digest(strings.Repeat("f", 64))
	corruptID, _, err := f.snaps.SaveSnapshot(ctx, &corrupt, store.SnapshotMeta{})
	if err != nil {
		t.Fatalf("SaveSnapshot corrupt: %v", err)
	}
	if _, err := DiffFiles(ctx, f.snaps, cache, corruptID, base); !errors.Is(err, ErrCorruptManifest) {
		t.Fatalf("corrupt base error = %v, want ErrCorruptManifest", err)
	}
}
