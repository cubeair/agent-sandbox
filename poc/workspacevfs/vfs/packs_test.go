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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

func packedSource(t *testing.T) (string, string, string) {
	t.Helper()
	src := t.TempDir()
	writeTreeFile(t, src, "a.txt", "small-a0")
	writeTreeFile(t, src, "dir/b.txt", "small-b")
	big := strings.Repeat("0123456789abcdef", 1024)
	writeTreeFile(t, src, "big.bin", big)
	return src, big, "small-b"
}

func TestPackedSnapshotRoundTrip(t *testing.T) {
	ctx := context.Background()
	src, big, smallB := packedSource(t)
	snaps := store.NewMemorySnapshots()
	objects := store.NewMemory()
	result, err := Build(ctx, snaps, objects, src, BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	snapshot, err := snaps.LoadSnapshot(ctx, result.ID)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if snapshot.Format != format.SnapshotFormatV2 || len(snapshot.Packs) == 0 {
		t.Fatalf("snapshot format = %q packs = %v, want v2 with packs", snapshot.Format, snapshot.Packs)
	}
	// The small chunks, file objects and trees share one pack; the 16 KiB chunk
	// stays standalone because it exceeds the pack member limit.
	if result.NewObjects != 2 {
		t.Fatalf("new objects = %d, want 2 (one pack + the big chunk)", result.NewObjects)
	}
	rawPack, err := objects.Get(ctx, snapshot.Packs[0])
	if err != nil {
		t.Fatalf("Get pack: %v", err)
	}
	pack, err := format.DecodePack(rawPack)
	if err != nil {
		t.Fatalf("DecodePack: %v", err)
	}
	if len(pack.Entries) < 6 {
		t.Fatalf("pack holds %d entries, want the small objects", len(pack.Entries))
	}

	cache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, err := Verify(ctx, snaps, cache, result.ID); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	volume, err := Open(ctx, Options{Snapshots: snaps, Objects: cache, Writes: objects, ID: result.ID, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer volume.Close()
	if got := readAll(t, volume, "a.txt"); got != "small-a0" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := readAll(t, volume, "dir/b.txt"); got != smallB {
		t.Fatalf("dir/b.txt = %q", got)
	}
	if got := readAll(t, volume, "big.bin"); got != big {
		t.Fatalf("big.bin has %d bytes, want %d", len(got), len(big))
	}

	diff, err := Diff(ctx, snaps, cache, result.ID, result.ID)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if len(diff.Added)+len(diff.Removed)+len(diff.Modified)+len(diff.TypeChanged) != 0 {
		t.Fatalf("self diff = %+v", diff)
	}

	target := t.TempDir()
	restoreCache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache restore: %v", err)
	}
	defer restoreCache.Close()
	if _, err := Restore(ctx, snaps, restoreCache, result.ID, RestoreOptions{Target: target}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(target, "dir", "b.txt")); err != nil || string(got) != smallB {
		t.Fatalf("restored dir/b.txt = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(target, "big.bin")); err != nil || string(got) != big {
		t.Fatalf("restored big.bin has %d bytes, %v", len(got), err)
	}
}

func TestOverlaySnapshotUnionsParentPacks(t *testing.T) {
	ctx := context.Background()
	src, big, smallB := packedSource(t)
	snaps := store.NewMemorySnapshots()
	objects := store.NewMemory()
	first, err := Build(ctx, snaps, objects, src, BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	firstSnapshot, err := snaps.LoadSnapshot(ctx, first.ID)
	if err != nil {
		t.Fatalf("LoadSnapshot first: %v", err)
	}

	baseCache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer baseCache.Close()
	volume, err := Open(ctx, Options{
		Snapshots: snaps,
		Objects:   baseCache,
		Writes:    objects,
		ID:        first.ID,
		SpoolDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer volume.Close()
	handle, err := volume.Open(ctx, "a.txt", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("Open a.txt: %v", err)
	}
	if _, err := handle.WriteAt([]byte("small-a1"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	handle.Close()
	edited, err := volume.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if edited.NewObjects != 1 {
		t.Fatalf("overlay snapshot wrote %d objects, want 1 new pack", edited.NewObjects)
	}
	secondSnapshot, err := snaps.LoadSnapshot(ctx, edited.ID)
	if err != nil {
		t.Fatalf("LoadSnapshot second: %v", err)
	}
	if len(secondSnapshot.Packs) != len(firstSnapshot.Packs)+1 {
		t.Fatalf("second packs = %v, want parent pack %v plus one new pack", secondSnapshot.Packs, firstSnapshot.Packs)
	}
	packs := make(map[format.Digest]bool, len(secondSnapshot.Packs))
	for _, pack := range secondSnapshot.Packs {
		packs[pack] = true
	}
	for _, pack := range firstSnapshot.Packs {
		if !packs[pack] {
			t.Fatalf("second snapshot dropped parent pack %s", pack)
		}
	}

	// A fresh cache must resolve unchanged files from the parent pack and the
	// edited file from the new pack.
	fresh, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache fresh: %v", err)
	}
	defer fresh.Close()
	if _, err := Verify(ctx, snaps, fresh, edited.ID); err != nil {
		t.Fatalf("Verify second: %v", err)
	}
	reopened, err := Open(ctx, Options{Snapshots: snaps, Objects: fresh, Writes: objects, ID: edited.ID, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open second: %v", err)
	}
	defer reopened.Close()
	if got := readAll(t, reopened, "a.txt"); got != "small-a1" {
		t.Fatalf("a.txt = %q, want small-a1", got)
	}
	if got := readAll(t, reopened, "dir/b.txt"); got != smallB {
		t.Fatalf("dir/b.txt = %q", got)
	}
	if got := readAll(t, reopened, "big.bin"); got != big {
		t.Fatalf("big.bin has %d bytes, want %d", len(got), len(big))
	}
}

func TestOverlayDoesNotLeakOtherSnapshotPacks(t *testing.T) {
	ctx := context.Background()
	snaps := store.NewMemorySnapshots()
	objects := store.NewMemory()
	srcA := t.TempDir()
	writeTreeFile(t, srcA, "a.txt", "A-ONLY")
	buildA, err := Build(ctx, snaps, objects, srcA, BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build A: %v", err)
	}
	srcB := t.TempDir()
	writeTreeFile(t, srcB, "b.txt", "B-SECRET")
	buildB, err := Build(ctx, snaps, objects, srcB, BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build B: %v", err)
	}
	if buildA.ID == buildB.ID {
		t.Fatal("fixtures produced the same snapshot")
	}

	// The sidecar shares one cache across sessions; mounting B registers its
	// pack even though A's header does not list it.
	shared, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer shared.Close()
	volumeB, err := Open(ctx, Options{Snapshots: snaps, Objects: shared, Writes: objects, ID: buildB.ID, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	volumeB.Close()
	volumeA, err := Open(ctx, Options{Snapshots: snaps, Objects: shared, Writes: objects, ID: buildA.ID, SpoolDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	defer volumeA.Close()
	handle, err := volumeA.Open(ctx, "c.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("create c.txt: %v", err)
	}
	if _, err := handle.Write([]byte("B-SECRET")); err != nil {
		t.Fatalf("write c.txt: %v", err)
	}
	handle.Close()
	edited, err := volumeA.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot A: %v", err)
	}

	fresh, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache fresh: %v", err)
	}
	defer fresh.Close()
	if _, err := Verify(ctx, snaps, fresh, edited.ID); err != nil {
		t.Fatalf("Verify edited A: %v", err)
	}
	reopened, err := Open(ctx, Options{Snapshots: snaps, Objects: fresh, Writes: objects, ID: edited.ID, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open edited A: %v", err)
	}
	defer reopened.Close()
	if got := readAll(t, reopened, "c.txt"); got != "B-SECRET" {
		t.Fatalf("c.txt = %q", got)
	}
}

func TestRemoteCASReadsPackedSnapshotInFewRequests(t *testing.T) {
	ctx := context.Background()
	src, big, smallB := packedSource(t)
	shared, err := store.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	built, err := Build(ctx, shared, shared, src, BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	inner := store.HTTPHandler(shared)
	var (
		mu         sync.Mutex
		objectGets int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/objects/") {
			mu.Lock()
			objectGets++
			mu.Unlock()
		}
		inner.ServeHTTP(w, r)
	}))
	defer server.Close()
	remote, err := store.NewHTTPClient(server.URL, server.Client())
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	cache, err := store.OpenCache(store.CacheOptions{Source: remote, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	volume, err := Open(ctx, Options{Snapshots: remote, Objects: cache, Writes: remote, ID: built.ID, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open remote packed snapshot: %v", err)
	}
	defer volume.Close()
	if got := readAll(t, volume, "a.txt"); got != "small-a0" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := readAll(t, volume, "dir/b.txt"); got != smallB {
		t.Fatalf("dir/b.txt = %q", got)
	}
	if got := readAll(t, volume, "big.bin"); got != big {
		t.Fatalf("big.bin has %d bytes, want %d", len(got), len(big))
	}
	mu.Lock()
	gets := objectGets
	mu.Unlock()
	// One fetch for the pack that carries every small object and one for the
	// standalone big chunk; the files must not cost per-object requests.
	if gets != 2 {
		t.Fatalf("remote object requests = %d, want 2 (pack + big chunk)", gets)
	}
}
