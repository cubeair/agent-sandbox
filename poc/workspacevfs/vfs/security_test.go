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
	"runtime"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

func TestNormalize(t *testing.T) {
	good := map[string]string{
		"":            "",
		".":           "",
		"a":           "a",
		"a/b":         "a/b",
		"a/./b":       "a/b",
		"a//b":        "a/b",
		"a/b/../c":    "a/c",
		"dir/":        "dir",
		"./a":         "a",
		"a/b/../../c": "c",
	}
	for input, want := range good {
		got, err := Normalize(input)
		if err != nil {
			t.Errorf("Normalize(%q) = %v", input, err)
			continue
		}
		if got != want {
			t.Errorf("Normalize(%q) = %q, want %q", input, got, want)
		}
	}
	bad := []string{"/etc/passwd", "../x", "a/../../b", "..", "//server/share", "a\x00b"}
	for _, input := range bad {
		if got, err := Normalize(input); !errors.Is(err, ErrPathEscapes) {
			t.Errorf("Normalize(%q) = %q, %v, want ErrPathEscapes", input, got, err)
		}
	}
}

func TestSymlinkInsideWorkspaceResolves(t *testing.T) {
	f := newFixture(t)
	f.write("dir/file.txt", "target content")
	f.symlink("link.txt", "dir/file.txt")
	f.symlink("relative", "./dir/../dir/file.txt")
	f.build()
	fs := f.open(Options{})
	ctx := context.Background()

	if got := readAll(t, fs, "link.txt"); got != "target content" {
		t.Fatalf("read through symlink = %q", got)
	}
	if got := readAll(t, fs, "relative"); got != "target content" {
		t.Fatalf("read through relative symlink = %q", got)
	}
	attr, err := fs.Stat(ctx, "link.txt")
	if err != nil {
		t.Fatalf("Stat through symlink: %v", err)
	}
	if attr.Kind != KindFile || attr.Size != 14 {
		t.Fatalf("attr = %+v", attr)
	}
	entries, err := fs.ReadDir(ctx, "")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var sawLink bool
	for _, entry := range entries {
		if entry.Name == "link.txt" && entry.Attr.Kind == KindSymlink {
			sawLink = true
			if entry.Attr.LinkTarget != "dir/file.txt" {
				t.Fatalf("link target = %q", entry.Attr.LinkTarget)
			}
		}
	}
	if !sawLink {
		t.Fatal("ReadDir did not report the symlink as a symlink")
	}
}

func TestLstatDoesNotFollowTheFinalSymlink(t *testing.T) {
	f := newFixture(t)
	f.write("dir/file.txt", "target content")
	f.symlink("link.txt", "dir/file.txt")
	f.build()
	fs := f.open(Options{})
	ctx := context.Background()

	attr, err := fs.Lstat(ctx, "link.txt")
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if attr.Kind != KindSymlink || attr.LinkTarget != "dir/file.txt" || attr.Size != int64(len("dir/file.txt")) {
		t.Fatalf("Lstat attr = %+v", attr)
	}
	// Stat still resolves the link.
	attr, err = fs.Stat(ctx, "link.txt")
	if err != nil || attr.Kind != KindFile {
		t.Fatalf("Stat attr = %+v, %v", attr, err)
	}
	// Directories and missing paths behave like Stat.
	if attr, err := fs.Lstat(ctx, "dir"); err != nil || attr.Kind != KindDir {
		t.Fatalf("Lstat dir = %+v, %v", attr, err)
	}
	if _, err := fs.Lstat(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Lstat missing = %v", err)
	}
}

func TestSymlinkEscapesAreRejected(t *testing.T) {
	f := newFixture(t)
	f.write("keep.txt", "keep")
	f.symlink("absolute", "/etc/passwd")
	f.symlink("up", "../../outside")
	f.build()
	fs := f.open(Options{})
	ctx := context.Background()

	for _, path := range []string{"absolute", "up", "absolute/x", "up/x"} {
		if _, err := fs.Stat(ctx, path); !errors.Is(err, ErrPathEscapes) {
			t.Errorf("Stat(%q) = %v, want ErrPathEscapes", path, err)
		}
	}
	if _, err := fs.Open(ctx, "absolute", os.O_RDONLY, 0); !errors.Is(err, ErrPathEscapes) {
		t.Fatalf("Open(absolute) = %v", err)
	}
	if _, err := fs.Open(ctx, "up/new.txt", os.O_CREATE|os.O_RDWR, 0o644); !errors.Is(err, ErrPathEscapes) {
		t.Fatalf("creating through an escaping symlink = %v", err)
	}
	if err := fs.Mkdir(ctx, "up/dir", 0o755); !errors.Is(err, ErrPathEscapes) {
		t.Fatalf("mkdir through an escaping symlink = %v", err)
	}
}

func TestSymlinkLoopIsRejected(t *testing.T) {
	f := newFixture(t)
	f.symlink("a", "b")
	f.symlink("b", "a")
	f.build()
	fs := f.open(Options{})
	if _, err := fs.Stat(context.Background(), "a"); !errors.Is(err, ErrSymlinkLoop) {
		t.Fatalf("Stat of a loop = %v", err)
	}
}

func TestRemoveSymlinkRemovesTheLinkOnly(t *testing.T) {
	f := newFixture(t)
	f.write("target.txt", "content")
	f.symlink("link.txt", "target.txt")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()
	if err := fs.Remove(ctx, "link.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := fs.Stat(ctx, "link.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("link still exists: %v", err)
	}
	if got := readAll(t, fs, "target.txt"); got != "content" {
		t.Fatalf("target content = %q", got)
	}
}

func TestRestoreRefusesHostileTarget(t *testing.T) {
	f := newFixture(t)
	f.write("sub/file.txt", "payload")
	f.build()
	outside := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(target, "sub")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	_, err := Restore(context.Background(), f.snaps, f.openCache(), f.id, RestoreOptions{Target: target})
	if err == nil {
		t.Fatal("Restore wrote into a directory whose subpath is a symlink outside it")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "file.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("restore wrote outside the target: %v", statErr)
	}
}

func TestRestoreRefusesCaseCollisions(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("a case-insensitive volume cannot hold both names, so there is nothing to snapshot")
	}
	f := newFixture(t)
	f.write("Readme.md", "one")
	f.write("README.md", "two")
	f.build()
	_, err := Restore(context.Background(), f.snaps, f.openCache(), f.id, RestoreOptions{Target: t.TempDir()})
	if !errors.Is(err, ErrCaseCollision) {
		t.Fatalf("Restore = %v, want ErrCaseCollision", err)
	}
}

func TestManifestWithEscapeNameIsRejected(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "a")
	f.build()
	// A tree object that names itself from outside must not decode.
	tree := `{"format":"wsvfs-tree/1","entries":[{"name":"../evil","type":"file","mode":420,"size":1,"mtimeNs":0,"digest":"` + string(f.id) + `"}]}`
	if _, err := format.DecodeTree([]byte(tree)); err == nil {
		t.Fatal("a tree entry with an escape pattern was accepted")
	}
}

// testWorkspace creates a small directory to snapshot.
func testWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTreeFile(t, dir, "a.txt", "a")
	return dir
}

func TestCopyOfSnapshotUnderWrongNameIsRejected(t *testing.T) {
	dir := t.TempDir()
	local, err := store.OpenLocal(dir)
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	ctx := context.Background()
	result, err := Build(ctx, local, local, testWorkspace(t), BuildOptions{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	other := "0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := local.LoadSnapshot(ctx, format.Digest(other)); err == nil {
		t.Fatal("a missing snapshot loaded")
	}
	// Copy the header under a different name and load it: the ID must not match.
	source, err := os.ReadFile(local.SnapshotPath(result.ID))
	if err != nil {
		t.Fatalf("read header: %v", err)
	}
	wrong := filepath.Join(dir, "snapshots", other, "snapshot.json")
	if err := os.MkdirAll(filepath.Dir(wrong), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(wrong, source, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := local.LoadSnapshot(ctx, format.Digest(other)); err == nil {
		t.Fatal("a header stored under the wrong ID loaded")
	}
}
