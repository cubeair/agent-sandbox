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
	"maps"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// recordingSource counts every object the cache fetches from the store.
type recordingSource struct {
	inner store.Source

	mu    sync.Mutex
	calls map[format.Digest]int
}

func (r *recordingSource) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	r.mu.Lock()
	if r.calls == nil {
		r.calls = make(map[format.Digest]int)
	}
	r.calls[d]++
	r.mu.Unlock()
	return r.inner.Get(ctx, d)
}

func (r *recordingSource) counts() map[format.Digest]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[format.Digest]int, len(r.calls))
	maps.Copy(out, r.calls)
	return out
}

// treeDigests returns every tree object below root.
func treeDigests(t *testing.T, objects *store.Memory, root format.Digest) map[format.Digest]bool {
	t.Helper()
	out := make(map[format.Digest]bool)
	var walk func(format.Digest)
	walk = func(digest format.Digest) {
		if digest == "" || out[digest] {
			return
		}
		data, err := objects.Get(context.Background(), digest)
		if err != nil {
			t.Fatalf("read tree %s: %v", digest, err)
		}
		tree, err := format.DecodeTree(data)
		if err != nil {
			t.Fatalf("decode tree %s: %v", digest, err)
		}
		out[digest] = true
		for _, entry := range tree.Entries {
			if entry.Type == format.TypeDir {
				walk(entry.Digest)
			}
		}
	}
	walk(root)
	return out
}

func waitPrefetch(t *testing.T, volume *FS) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if volume.prefetchPending.Load() == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("prefetch did not drain: %d pending", volume.prefetchPending.Load())
}

// TestTreePrefetchFetchesOnlyTreeObjects checks the two hard limits of the
// queue: it warms tree objects only, and it never decodes them into the visible
// tree.
func TestTreePrefetchFetchesOnlyTreeObjects(t *testing.T) {
	f := lazyFixture(t, 30)
	snapshot, err := f.snaps.LoadSnapshot(context.Background(), f.id)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	trees := treeDigests(t, f.objects, snapshot.Root)

	source := &recordingSource{inner: f.objects}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	t.Cleanup(func() { cache.Close() })

	volume := f.open(Options{ReadOnly: true, Objects: cache, TreePrefetch: 8})
	t.Cleanup(func() { volume.Close() })
	waitPrefetch(t, volume)

	if got := volume.DirLoads(); got != 1 {
		t.Fatalf("prefetch decoded %d directories, want only the root (1)", got)
	}
	calls := source.counts()
	if len(calls) == 0 {
		t.Fatal("prefetch fetched nothing")
	}
	for digest := range calls {
		if !trees[digest] {
			t.Fatalf("prefetch fetched %s, which is not a tree object", digest)
		}
	}
	if len(calls) > 9 {
		t.Fatalf("prefetch fetched %d objects with a queue of 8", len(calls))
	}
}

// TestTreePrefetchQueueIsBounded checks that a full queue drops offers instead
// of blocking the caller that just decoded a directory.
func TestTreePrefetchQueueIsBounded(t *testing.T) {
	volume := &FS{prefetch: make(chan format.Digest, 2)}
	children := make(map[string]*node, 10)
	for i := range 10 {
		name := string(rune('a' + i))
		children[name] = &node{kind: KindDir, treeDigest: format.Digest(name)}
	}

	done := make(chan struct{})
	go func() {
		volume.offerPrefetch(children)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("offerPrefetch blocked on a full queue")
	}

	if got, want := len(volume.prefetch), 2; got != want {
		t.Fatalf("queue holds %d digests, want %d", got, want)
	}
	if got, want := volume.prefetchPending.Load(), int64(2); got != want {
		t.Fatalf("pending is %d, want %d", got, want)
	}
}

// TestTreePrefetchDisabledKeepsTheTreeLazy checks the off switch: without a
// queue the store sees exactly the root fetch Open always makes.
func TestTreePrefetchDisabledKeepsTheTreeLazy(t *testing.T) {
	f := lazyFixture(t, 20)
	source := &recordingSource{inner: f.objects}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	t.Cleanup(func() { cache.Close() })

	volume := f.open(Options{ReadOnly: true, Objects: cache})
	t.Cleanup(func() { volume.Close() })
	if volume.prefetch != nil {
		t.Fatal("prefetch queue exists while the option is off")
	}
	time.Sleep(20 * time.Millisecond)
	if got := source.counts(); len(got) != 1 {
		t.Fatalf("store fetched %d objects with prefetch off, want only the root", len(got))
	}
	entries, err := volume.ReadDir(context.Background(), "d03")
	if err != nil {
		t.Fatalf("ReadDir(d03): %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("ReadDir(d03) returned %d entries, want 2", len(entries))
	}
}
