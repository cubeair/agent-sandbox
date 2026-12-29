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
	"path"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// requestRecorder remembers every digest a loader asked for.
type requestRecorder struct {
	inner store.Source

	mu      sync.Mutex
	digests []format.Digest
}

func (r *requestRecorder) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	r.mu.Lock()
	r.digests = append(r.digests, d)
	r.mu.Unlock()
	return r.inner.Get(ctx, d)
}

func (r *requestRecorder) requested() []format.Digest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]format.Digest(nil), r.digests...)
}

func TestBundleLoadsTheSameTree(t *testing.T) {
	f := newFixture(t)
	f.mkdir("a/b/c")
	f.write("a/one.txt", "one")
	f.write("a/b/two.txt", "two-two")
	f.write("a/b/c/three.txt", "three")
	f.symlink("a/link", "one.txt")
	f.build()

	plain := f.open(Options{})
	bundled := f.open(Options{BundleTree: true, BundleBytes: 1})
	compareTrees(t, plain, bundled, "")

	stats := bundled.BundleStats()
	if stats.Batches == 0 || stats.Objects == 0 || stats.Bytes == 0 {
		t.Fatalf("bundle stats = %+v", stats)
	}
	// A one-byte budget forces one tree object per batch, which is the smallest
	// batch the loader can make.
	if stats.Batches != stats.Objects {
		t.Fatalf("batches = %d, objects = %d, want one object per batch", stats.Batches, stats.Objects)
	}
	if got := readAll(t, plain, "a/b/two.txt"); got != "two-two" {
		t.Fatalf("plain read = %q", got)
	}
	if got := readAll(t, bundled, "a/b/two.txt"); got != "two-two" {
		t.Fatalf("bundled read = %q", got)
	}
	if stats := plain.BundleStats(); stats != (BundleStats{}) {
		t.Fatalf("the default loader reported bundle traffic: %+v", stats)
	}
}

func TestBundleFetchesMetadataOnly(t *testing.T) {
	f := newFixture(t)
	f.write("a/one.txt", strings.Repeat("x", 300))
	f.write("a/b/two.txt", strings.Repeat("y", 300))
	f.build()

	trees := fixtureTreeDigests(t, f)
	recorder := &requestRecorder{inner: f.objects}
	cache, err := store.OpenCache(store.CacheOptions{Source: recorder, MemoryBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	volume, err := Open(context.Background(), Options{
		Snapshots:  f.snaps,
		Objects:    cache,
		Writes:     f.objects,
		ID:         f.id,
		BundleTree: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer volume.Close()

	requested := recorder.requested()
	if len(requested) != len(trees) {
		t.Fatalf("requested %d objects, want %d tree objects", len(requested), len(trees))
	}
	for _, digest := range requested {
		if _, ok := trees[digest]; !ok {
			t.Fatalf("the bundle requested %s, which is not a tree object", digest)
		}
	}
}

// TestPrefetchIsIdempotent checks that a second warm does not read or verify
// chunks the cache already holds. L1 is disabled for the test so the second
// call would otherwise hit L2 and count an L2Hit for every chunk.
func TestPrefetchIsIdempotent(t *testing.T) {
	f := newFixture(t)
	f.write("a/big.txt", strings.Repeat("x", 200<<10))
	f.build()

	cache, err := store.OpenCache(store.CacheOptions{
		Source:         f.objects,
		MemoryBytes:    1,
		DiskDir:        t.TempDir(),
		DiskBytes:      64 << 20,
		VerifyDiskRead: true,
	})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	volume, err := Open(context.Background(), Options{
		Snapshots: f.snaps,
		Objects:   cache,
		Writes:    f.objects,
		ID:        f.id,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer volume.Close()

	if err := volume.Prefetch(context.Background(), "a/big.txt"); err != nil {
		t.Fatalf("first Prefetch: %v", err)
	}
	first := cache.Stats()
	if first.Misses == 0 {
		t.Fatalf("the first prefetch read nothing: %+v", first)
	}
	if err := volume.Prefetch(context.Background(), "a/big.txt"); err != nil {
		t.Fatalf("second Prefetch: %v", err)
	}
	second := cache.Stats()
	if second.L2Hits != first.L2Hits || second.Misses != first.Misses || second.FetchedObjects != first.FetchedObjects {
		t.Fatalf("the second prefetch touched the cache again: before %+v, after %+v", first, second)
	}
}

// compareTrees checks that two volumes expose the same names and metadata.
func compareTrees(t *testing.T, left, right *FS, dir string) {
	t.Helper()
	leftEntries, err := left.ReadDir(context.Background(), dir)
	if err != nil {
		t.Fatalf("left ReadDir(%q): %v", dir, err)
	}
	rightEntries, err := right.ReadDir(context.Background(), dir)
	if err != nil {
		t.Fatalf("right ReadDir(%q): %v", dir, err)
	}
	if len(leftEntries) != len(rightEntries) {
		t.Fatalf("%q has %d entries and %d entries", dir, len(leftEntries), len(rightEntries))
	}
	for i := range leftEntries {
		if leftEntries[i].Name != rightEntries[i].Name {
			t.Fatalf("%q entry %d is %q vs %q", dir, i, leftEntries[i].Name, rightEntries[i].Name)
		}
		if leftEntries[i].Attr != rightEntries[i].Attr {
			t.Fatalf("%q/%s attrs differ: %+v vs %+v", dir, leftEntries[i].Name, leftEntries[i].Attr, rightEntries[i].Attr)
		}
		if leftEntries[i].Attr.Kind == KindDir {
			compareTrees(t, left, right, path.Join(dir, leftEntries[i].Name))
		}
	}
}

// fixtureTreeDigests returns every tree object below the fixture's snapshot.
func fixtureTreeDigests(t *testing.T, f *fixture) map[format.Digest]struct{} {
	t.Helper()
	snapshot, err := f.snaps.LoadSnapshot(context.Background(), f.id)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	out := make(map[format.Digest]struct{})
	queue := []format.Digest{snapshot.Root}
	for len(queue) > 0 {
		digest := queue[0]
		queue = queue[1:]
		if _, seen := out[digest]; seen {
			continue
		}
		out[digest] = struct{}{}
		data, err := f.objects.Get(context.Background(), digest)
		if err != nil {
			t.Fatalf("read tree %s: %v", digest, err)
		}
		tree, err := format.DecodeTree(data)
		if err != nil {
			t.Fatalf("decode tree %s: %v", digest, err)
		}
		for _, entry := range tree.Entries {
			if entry.Type == format.TypeDir {
				queue = append(queue, entry.Digest)
			}
		}
	}
	return out
}
