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
	"testing"
)

// TestLookupBatchMatchesLookup checks that the memoized batch resolves the same
// answers, including a missing path and a directory.
func TestLookupBatchMatchesLookup(t *testing.T) {
	f := lazyFixture(t, 12)
	volume := f.open(Options{ReadOnly: true})
	t.Cleanup(func() { volume.Close() })

	paths := []string{
		"d00/a.txt", "d00/b.txt", "d05/a.txt", "d07/b.txt",
		"d03", "missing.txt", "d00/missing.txt", "",
	}
	sizes, hashes, ok, err := volume.LookupBatch(paths)
	if err != nil {
		t.Fatalf("LookupBatch: %v", err)
	}
	if len(sizes) != len(paths) || len(hashes) != len(paths) || len(ok) != len(paths) {
		t.Fatalf("batch lengths = %d/%d/%d, want %d", len(sizes), len(hashes), len(ok), len(paths))
	}
	for i, path := range paths {
		wantSize, wantHash, wantOK := volume.Lookup(path)
		if sizes[i] != wantSize || hashes[i] != wantHash.String() || ok[i] != wantOK {
			t.Errorf("%q batch = %d/%s/%v, Lookup = %d/%s/%v",
				path, sizes[i], hashes[i], ok[i], wantSize, wantHash, wantOK)
		}
	}
}

// TestSetRetentionBatchMatchesSingular checks that batching changes neither the
// retained digest set nor the per-path error positions.
func TestSetRetentionBatchMatchesSingular(t *testing.T) {
	f := lazyFixture(t, 6)
	single := f.open(Options{ReadOnly: true})
	batch := f.open(Options{ReadOnly: true})
	t.Cleanup(func() { single.Close(); batch.Close() })

	paths := []string{"d00/a.txt", "d01/b.txt", "d02/a.txt", "missing.txt", "d03"}
	for _, path := range paths {
		_ = single.SetRetention(context.Background(), path, 2)
	}
	errs := batch.SetRetentionBatch(context.Background(), paths, 2)
	if len(errs) != len(paths) {
		t.Fatalf("errors = %d, want %d", len(errs), len(paths))
	}
	if errs[3] == nil || errs[4] == nil {
		t.Fatalf("missing path and directory must report errors, got %v", errs)
	}
	for i := range 3 {
		if errs[i] != nil {
			t.Fatalf("%q: %v", paths[i], errs[i])
		}
	}

	single.retainedMu.Lock()
	singleSet := len(single.retained)
	single.retainedMu.Unlock()
	batch.retainedMu.Lock()
	batchSet := len(batch.retained)
	batch.retainedMu.Unlock()
	if singleSet != batchSet || singleSet == 0 {
		t.Fatalf("retained digests: singular=%d batch=%d", singleSet, batchSet)
	}

	// Grade 0 releases the same files.
	if errs := batch.SetRetentionBatch(context.Background(), paths[:3], 0); errs[0] != nil {
		t.Fatalf("release batch: %v", errs[0])
	}
	batch.retainedMu.Lock()
	after := len(batch.retained)
	batch.retainedMu.Unlock()
	if after != 0 {
		t.Fatalf("retained after release = %d, want 0", after)
	}
}

// TestLookupBatchFollowsATerminalSymlink covers the batch's fallback: a link in
// the last component is resolved, so the batch reports the target's size and
// digest. A symlink to a directory still reports no file, as Lookup does.
func TestLookupBatchFollowsATerminalSymlink(t *testing.T) {
	f := lazyFixture(t, 3)
	f.symlink("file-link", "d00/a.txt")
	f.build()
	volume := f.open(Options{ReadOnly: true})
	t.Cleanup(func() { volume.Close() })

	paths := []string{"file-link", "link", "d00/a.txt"}
	sizes, hashes, ok, err := volume.LookupBatch(paths)
	if err != nil {
		t.Fatalf("LookupBatch: %v", err)
	}
	wantSize, wantHash, wantOK := volume.Lookup("d00/a.txt")
	if !wantOK {
		t.Fatal("Lookup(d00/a.txt) did not resolve")
	}
	if !ok[0] || sizes[0] != wantSize || hashes[0] != wantHash.String() {
		t.Fatalf("terminal symlink = (%d, %q, %v), want the target (%d, %q)",
			sizes[0], hashes[0], ok[0], wantSize, wantHash)
	}
	if ok[1] {
		t.Fatalf("symlink to a directory resolved as a file of %d bytes", sizes[1])
	}
	if !ok[2] || sizes[2] != wantSize || hashes[2] != wantHash.String() {
		t.Fatalf("direct path = (%d, %q, %v), want (%d, %q)", sizes[2], hashes[2], ok[2], wantSize, wantHash)
	}
}

// TestReadDirBatchMatchesReadDir checks the batched listing returns the same
// entries as the single-directory call and reports a missing directory in place.
func TestReadDirBatchMatchesReadDir(t *testing.T) {
	f := lazyFixture(t, 5)
	volume := f.open(Options{ReadOnly: true})
	t.Cleanup(func() { volume.Close() })
	dirs := []string{"d00", "d02", "missing", "d01"}

	batched, errs := volume.ReadDirBatch(context.Background(), dirs)
	if len(batched) != len(dirs) || len(errs) != len(dirs) {
		t.Fatalf("batch lengths = %d/%d, want %d", len(batched), len(errs), len(dirs))
	}
	if errs[2] == nil {
		t.Fatal("missing directory reported no error")
	}
	for i, dir := range dirs {
		if i == 2 {
			continue
		}
		want, err := volume.ReadDir(context.Background(), dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		if len(batched[i]) != len(want) {
			t.Fatalf("%s batch entries = %d, ReadDir = %d", dir, len(batched[i]), len(want))
		}
		for j := range want {
			if batched[i][j].Name != want[j].Name || batched[i][j].Attr.Size != want[j].Attr.Size {
				t.Fatalf("%s entry %d differs", dir, j)
			}
		}
	}
}
