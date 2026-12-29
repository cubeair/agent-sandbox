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
	"os"
	"reflect"
	"testing"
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
