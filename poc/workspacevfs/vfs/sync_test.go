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
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

func TestPushIncrementalAndPullRoundTrip(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	writeTreeFile(t, src, "a.txt", strings.Repeat("hello world ", 200))
	writeTreeFile(t, src, "dir/b.txt", "small file")

	localDir := t.TempDir()
	local, err := store.OpenLocal(localDir)
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	layout := format.Layout{ChunkSize: 64, SmallFileMax: 16}
	first, err := Build(ctx, local, local, src, BuildOptions{Layout: layout})
	if err != nil {
		t.Fatalf("Build first: %v", err)
	}
	// Change one small file and add a new file; the big file must stay shared.
	writeTreeFile(t, src, "dir/b.txt", "changed small file")
	writeTreeFile(t, src, "c.txt", "new")
	second, err := Build(ctx, local, local, src, BuildOptions{Layout: layout, Parent: first.ID})
	if err != nil {
		t.Fatalf("Build second: %v", err)
	}

	remoteLocal, err := store.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal remote: %v", err)
	}
	server := httptest.NewServer(store.HTTPHandler(remoteLocal))
	defer server.Close()
	remote, err := store.NewHTTPClient(server.URL, server.Client())
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	pushFirst, err := Push(ctx, local, local, remote, remote, first.ID)
	if err != nil {
		t.Fatalf("Push first: %v", err)
	}
	if pushFirst.TransferredObjects != pushFirst.Objects || pushFirst.Objects == 0 {
		t.Fatalf("first push transferred %d of %d objects, want all", pushFirst.TransferredObjects, pushFirst.Objects)
	}
	pushSecond, err := Push(ctx, local, local, remote, remote, second.ID)
	if err != nil {
		t.Fatalf("Push second: %v", err)
	}
	if pushSecond.ReusedObjects == 0 {
		t.Fatal("second push reused no objects; unchanged content was not deduplicated")
	}
	if pushSecond.TransferredObjects >= pushSecond.Objects {
		t.Fatalf("second push transferred %d of %d objects", pushSecond.TransferredObjects, pushSecond.Objects)
	}
	if pushSecond.TransferredBytes >= pushFirst.TransferredBytes {
		t.Fatalf("second push transferred %d bytes, first transferred %d; expected incremental transfer",
			pushSecond.TransferredBytes, pushFirst.TransferredBytes)
	}

	// Pull into a fresh local store and verify the snapshot end to end.
	freshLocal, err := store.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal fresh: %v", err)
	}
	pull, err := Pull(ctx, freshLocal, freshLocal, remote, remote, second.ID)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if pull.TransferredObjects != pull.Objects {
		t.Fatalf("pull transferred %d of %d objects, want all into an empty store", pull.TransferredObjects, pull.Objects)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: freshLocal, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, err := Verify(ctx, freshLocal, cache, second.ID); err != nil {
		t.Fatalf("Verify pulled snapshot: %v", err)
	}
	volume, err := Open(ctx, Options{Snapshots: freshLocal, Objects: cache, ID: second.ID, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open pulled snapshot: %v", err)
	}
	defer volume.Close()
	if got := readAll(t, volume, "dir/b.txt"); got != "changed small file" {
		t.Fatalf("pulled b.txt = %q", got)
	}
	if got := readAll(t, volume, "a.txt"); got != strings.Repeat("hello world ", 200) {
		t.Fatalf("pulled a.txt has %d bytes", len(got))
	}
	meta, err := local.LoadSnapshotMeta(ctx, second.ID)
	if err != nil {
		t.Fatalf("LoadSnapshotMeta: %v", err)
	}
	if meta.Parent != first.ID.String() {
		t.Fatalf("parent meta = %q, want %q", meta.Parent, first.ID)
	}
}

func TestGCKeepsReachableAndRemovesOrphans(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	writeTreeFile(t, src, "keep.txt", "keep this content")
	writeTreeFile(t, src, "shared.txt", strings.Repeat("shared ", 50))
	local, err := store.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	layout := format.Layout{ChunkSize: 64, SmallFileMax: 16}
	first, err := Build(ctx, local, local, src, BuildOptions{Layout: layout})
	if err != nil {
		t.Fatalf("Build first: %v", err)
	}
	writeTreeFile(t, src, "keep.txt", "keep changed content")
	second, err := Build(ctx, local, local, src, BuildOptions{Layout: layout, Parent: first.ID})
	if err != nil {
		t.Fatalf("Build second: %v", err)
	}
	// Add an unreferenced object to simulate an orphan.
	orphan := []byte("orphan object bytes")
	orphanDigest := format.Sum(orphan)
	if _, err := local.Put(ctx, orphanDigest, orphan); err != nil {
		t.Fatalf("Put orphan: %v", err)
	}

	// Keep only the first snapshot: second-only chunk and orphan must go, shared chunks stay.
	result, err := local.GC(ctx, []format.Digest{first.ID})
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if result.RemovedSnapshots != 1 {
		t.Fatalf("removed snapshots = %d, want 1", result.RemovedSnapshots)
	}
	if owner := local.Path(orphanDigest); func() bool { _, err := os.Stat(owner); return err == nil }() {
		t.Fatal("orphan object survived GC")
	}
	if has, _ := local.Has(ctx, orphanDigest); has {
		t.Fatal("orphan still reported present")
	}
	if _, err := local.LoadSnapshot(ctx, second.ID); err == nil {
		t.Fatal("unkept snapshot header survived GC")
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, err := Verify(ctx, local, cache, first.ID); err != nil {
		t.Fatalf("Verify kept snapshot after GC: %v", err)
	}
	if _, err := local.GC(ctx, nil); err == nil {
		t.Fatal("GC with an empty keep list succeeded; it must refuse to wipe the store")
	}
}

func TestCompressedStoreRoundTripAndSaving(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	// Repetitive content compresses well; random-ish content checks correctness.
	writeTreeFile(t, src, "repeat.txt", strings.Repeat("the same line of text\n", 2000))
	writeTreeFile(t, src, "mixed.txt", strings.Repeat("0123456789abcdef", 128))
	layout := format.Layout{ChunkSize: 1024, SmallFileMax: 256}

	plain, err := store.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal plain: %v", err)
	}
	plainResult, err := Build(ctx, plain, plain, src, BuildOptions{Layout: layout})
	if err != nil {
		t.Fatalf("Build plain: %v", err)
	}
	compressed, err := store.OpenLocalWithOptions(t.TempDir(), store.LocalOptions{Compress: true})
	if err != nil {
		t.Fatalf("OpenLocal compressed: %v", err)
	}
	compressedResult, err := Build(ctx, compressed, compressed, src, BuildOptions{Layout: layout})
	if err != nil {
		t.Fatalf("Build compressed: %v", err)
	}
	if plainResult.ID != compressedResult.ID {
		t.Fatalf("compression changed snapshot ID: %s vs %s", plainResult.ID, compressedResult.ID)
	}
	plainBytes, _ := storeDiskBytes(plain.Dir())
	compressedBytes, _ := storeDiskBytes(compressed.Dir())
	if compressedBytes >= plainBytes {
		t.Fatalf("compressed store uses %d bytes, plain uses %d; expected smaller", compressedBytes, plainBytes)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: compressed, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, err := Verify(ctx, compressed, cache, compressedResult.ID); err != nil {
		t.Fatalf("Verify compressed snapshot: %v", err)
	}
	volume, err := Open(ctx, Options{Snapshots: compressed, Objects: cache, ID: compressedResult.ID, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open compressed snapshot: %v", err)
	}
	defer volume.Close()
	if got := readAll(t, volume, "repeat.txt"); got != strings.Repeat("the same line of text\n", 2000) {
		t.Fatalf("repeat.txt content mismatch after compressed round trip")
	}
}

// storeDiskBytes sums the sizes of all files under dir.
func storeDiskBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, ierr := d.Info()
		if ierr == nil {
			total += info.Size()
		}
		return nil
	})
	return total, err
}
