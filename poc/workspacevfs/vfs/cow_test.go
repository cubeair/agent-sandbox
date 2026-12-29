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
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// countingSource records which digests were fetched from the underlying store.
type countingSource struct {
	inner store.Source
	mu    sync.Mutex
	gets  map[format.Digest]int
}

func (c *countingSource) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	c.mu.Lock()
	c.gets[d]++
	c.mu.Unlock()
	return c.inner.Get(ctx, d)
}

func (c *countingSource) count(d format.Digest) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets[d]
}

// TestCOWWriteFetchesNothingAndRewritesOnlyDirtyChunks pins chunk-level COW:
// opening and overwriting one chunk of a 4-chunk base file fetches no base
// chunk during the write, leaves the spool sparse, and a snapshot rewrites
// only the chunk that changed.
func TestCOWWriteFetchesNothingAndRewritesOnlyDirtyChunks(t *testing.T) {
	f := newFixture(t) // ChunkSize 64, SmallFileMax 16
	content := make([]byte, 200)
	for i := range content {
		content[i] = byte('a' + i%26)
	}
	f.write("big.txt", string(content))
	f.build()

	baseChunks := make([]format.Digest, 0, 4)
	for off := 0; off < len(content); off += 64 {
		end := min(off+64, len(content))
		baseChunks = append(baseChunks, format.Sum(content[off:end]))
	}
	source := &countingSource{inner: f.objects, gets: map[format.Digest]int{}}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	spool := t.TempDir()
	fs := f.open(Options{Objects: cache, SpoolDir: spool})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "big.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Opening a writable handle reads metadata only: no chunk is fetched.
	for i, d := range baseChunks {
		if got := source.count(d); got != 0 {
			t.Fatalf("open fetched base chunk %d %s %d times", i, d, got)
		}
	}
	if _, err := handle.WriteAt([]byte("Z"), 100); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	for i, d := range baseChunks {
		if got := source.count(d); got != 0 {
			t.Fatalf("write fetched base chunk %d %s %d times", i, d, got)
		}
	}
	// The spool is sparse: it ends at the write, not at the file size.
	if names := spoolFiles(t, spool); len(names) != 1 {
		t.Fatalf("spool holds %v, want one file", names)
	} else {
		info, err := os.Stat(spool + "/" + names[0])
		if err != nil {
			t.Fatalf("Stat spool: %v", err)
		}
		if info.Size() != 101 {
			t.Fatalf("spool size = %d, want sparse 101 (not whole file 200)", info.Size())
		}
	}
	// Unwritten ranges still read from base chunks, only fetching that chunk.
	readBuf := make([]byte, 10)
	if _, err := handle.ReadAt(readBuf, 0); err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if string(readBuf) != string(content[:10]) {
		t.Fatalf("base read = %q, want %q", readBuf, content[:10])
	}
	if source.count(baseChunks[0]) == 0 {
		t.Fatal("reading chunk 0 did not fetch it")
	}
	// The written range reads from the overlay without fetching base chunk 1.
	if _, err := handle.ReadAt(readBuf[:1], 100); err != nil {
		t.Fatalf("ReadAt written: %v", err)
	}
	if readBuf[0] != 'Z' {
		t.Fatalf("overlay byte = %q, want Z", readBuf[0])
	}
	if got := source.count(baseChunks[1]); got != 0 {
		t.Fatalf("COW read of written range fetched base chunk 1 %d times", got)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if result.NewObjects != 1 {
		t.Fatalf("new objects = %d, want 1 pack (dirty chunk + file object + tree)", result.NewObjects)
	}
	snapshot, err := f.snaps.LoadSnapshot(ctx, result.ID)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if len(snapshot.Packs) != 1 {
		t.Fatalf("snapshot packs = %v, want one pack", snapshot.Packs)
	}
	rawPack, err := f.objects.Get(ctx, snapshot.Packs[0])
	if err != nil {
		t.Fatalf("Get pack: %v", err)
	}
	pack, err := format.DecodePack(rawPack)
	if err != nil {
		t.Fatalf("DecodePack: %v", err)
	}
	if len(pack.Entries) != 3 {
		t.Fatalf("pack entries = %d, want 3 (dirty chunk + file object + tree)", len(pack.Entries))
	}
	if got := source.count(baseChunks[2]); got != 0 {
		t.Fatalf("snapshot fetched untouched base chunk 2 %d times", got)
	}
	if got := source.count(baseChunks[3]); got != 0 {
		t.Fatalf("snapshot fetched untouched base chunk 3 %d times", got)
	}
	if got := source.count(baseChunks[1]); got == 0 {
		t.Fatal("snapshot did not load dirty base chunk 1 to rebuild it")
	}

	reopened := f.open(Options{ID: result.ID, ReadOnly: true})
	got := readAll(t, reopened, "big.txt")
	want := string(content)
	want = want[:100] + "Z" + want[101:]
	if got != want {
		t.Fatalf("snapshot content differs at byte 100")
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), result.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// TestCOWCrossChunkWriteAndAppendAndTruncate covers a write spanning two
// chunks, an append past the base end, and a shrink that discards base bytes.
func TestCOWCrossChunkWriteAndAppendAndTruncate(t *testing.T) {
	f := newFixture(t)
	content := strings.Repeat("0123456789abcdef", 8) // 128 bytes = 2 chunks
	f.write("f.txt", content)
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	handle, err := fs.Open(ctx, "f.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := handle.WriteAt([]byte("CROSS"), 60); err != nil {
		t.Fatalf("WriteAt cross: %v", err)
	}
	if _, err := handle.WriteAt([]byte("TAIL"), 128); err != nil {
		t.Fatalf("WriteAt append: %v", err)
	}
	attr, err := handle.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if attr.Size != 132 {
		t.Fatalf("size = %d, want 132", attr.Size)
	}
	want := content[:60] + "CROSS" + content[65:] + "TAIL"
	if got := readAll(t, fs, "f.txt"); got != want {
		t.Fatalf("after writes content mismatch: %q", got)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Shrink below the base drops the base bytes past the new end.
	if err := fs.Truncate(ctx, "f.txt", 70); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	if got := readAll(t, fs, "f.txt"); got != want[:70] {
		t.Fatalf("after shrink content mismatch: %q", got)
	}
	if err := fs.Truncate(ctx, "f.txt", 100); err != nil {
		t.Fatalf("Truncate grow: %v", err)
	}
	grown := readAll(t, fs, "f.txt")
	if len(grown) != 100 || grown[:70] != want[:70] || strings.Trim(grown[70:], "\x00") != "" {
		t.Fatalf("grown content = %q", grown)
	}
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if _, err := Verify(ctx, f.snaps, f.openCache(), result.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	reopened := f.open(Options{ID: result.ID, ReadOnly: true})
	if got := readAll(t, reopened, "f.txt"); got != grown {
		t.Fatalf("reopened content = %q, want %q", got, grown)
	}
}
