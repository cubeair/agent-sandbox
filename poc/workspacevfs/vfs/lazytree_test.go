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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// lazyFixture builds a snapshot with several directories, nested content, and a
// symlink. Every directory has a distinct file so a wrong lazy load shows up as
// a missing or stale entry rather than an empty listing.
func lazyFixture(t *testing.T, dirs int) *fixture {
	t.Helper()
	f := newFixture(t)
	for i := range dirs {
		dir := fmt.Sprintf("d%02d", i)
		f.mkdir(dir)
		f.write(filepath.ToSlash(filepath.Join(dir, "a.txt")), "a"+dir)
		f.write(filepath.ToSlash(filepath.Join(dir, "b.txt")), "b"+dir)
	}
	f.mkdir("d00/sub")
	f.write("d00/sub/deep.txt", "deep")
	f.mkdir("empty")
	f.symlink("link", "d01")
	f.build()
	return f
}

// TestOpenLoadsOnlyTheRootDirectory is the counter-proof for the lazy tree: Open
// must decode the root tree object and nothing else, and a later operation must
// load only the directories on its path.
func TestOpenLoadsOnlyTheRootDirectory(t *testing.T) {
	f := lazyFixture(t, 50)
	volume := f.open(Options{ReadOnly: true})
	ctx := context.Background()

	if got := volume.DirLoads(); got != 1 {
		t.Fatalf("Open decoded %d directory objects, want 1 (the root)", got)
	}
	if _, err := volume.ReadDir(ctx, "d07"); err != nil {
		t.Fatalf("ReadDir(d07): %v", err)
	}
	if got := volume.DirLoads(); got != 2 {
		t.Fatalf("after ReadDir(d07) the volume decoded %d directories, want 2", got)
	}
	// Listing the same directory again must not refetch anything.
	if _, err := volume.ReadDir(ctx, "d07"); err != nil {
		t.Fatalf("second ReadDir(d07): %v", err)
	}
	if got := volume.DirLoads(); got != 2 {
		t.Fatalf("a repeated ReadDir reloaded the directory: %d loads", got)
	}
	if _, err := volume.Stat(ctx, "d00/sub/deep.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	// d00 and d00/sub are new; d07 from the listing is already loaded.
	if got := volume.DirLoads(); got != 4 {
		t.Fatalf("resolving d00/sub/deep.txt decoded %d directories in total, want 4", got)
	}
	if _, err := volume.Stat(ctx, "d00/sub/deep.txt"); err != nil {
		t.Fatalf("second Stat: %v", err)
	}
	if got := volume.DirLoads(); got != 4 {
		t.Fatalf("a repeated Stat reloaded a directory: %d loads", got)
	}
	if _, err := volume.Stat(ctx, "link/a.txt"); err != nil {
		t.Fatalf("Stat through a symlink: %v", err)
	}
}

// TestDeepPathLoadsBounded is the deep-path control: a path twelve directories
// deep loads exactly its ancestors, not the sibling directories that a full
// tree walk would decode.
func TestDeepPathLoadsBounded(t *testing.T) {
	f := newFixture(t)
	const depth = 12
	name := ""
	for level := range depth {
		name = filepath.ToSlash(filepath.Join(name, fmt.Sprintf("l%02d", level)))
		// A sibling at every level makes an eager walk far more expensive than
		// resolving the path.
		sibling := filepath.ToSlash(filepath.Join(filepath.Dir(name), fmt.Sprintf("sib%02d", level)))
		f.write(filepath.ToSlash(filepath.Join(sibling, "f.txt")), "sibling")
	}
	f.write(filepath.ToSlash(filepath.Join(name, "leaf.txt")), "leaf")
	f.build()

	volume := f.open(Options{ReadOnly: true})
	ctx := context.Background()
	if _, err := volume.Stat(ctx, filepath.ToSlash(filepath.Join(name, "leaf.txt"))); err != nil {
		t.Fatalf("Stat leaf: %v", err)
	}
	// The root plus one directory per level.
	if got, want := volume.DirLoads(), int64(depth+1); got != want {
		t.Fatalf("deep path decoded %d directories, want %d", got, want)
	}
}

// TestLazyTreeMatchesEagerTree compares the visible tree of a lazily loaded
// volume with one that was fully loaded first. A divergence here means a lazy
// load lost or invented an entry.
func TestLazyTreeMatchesEagerTree(t *testing.T) {
	f := lazyFixture(t, 8)
	ctx := context.Background()

	lazy := f.open(Options{ReadOnly: true})
	lazySnapshot := walkVolume(t, lazy)

	eager := f.open(Options{ReadOnly: true})
	if err := eager.loadAllDirs(ctx); err != nil {
		t.Fatalf("loadAllDirs: %v", err)
	}
	eagerSnapshot := walkVolume(t, eager)

	if !reflect.DeepEqual(lazySnapshot, eagerSnapshot) {
		t.Fatalf("lazy tree differs from eager tree\nlazy:  %v\neager: %v", lazySnapshot, eagerSnapshot)
	}
}

// walkVolume lists every directory and stats every entry of a volume.
func walkVolume(t *testing.T, volume *FS) map[string][]DirEntry {
	t.Helper()
	out := make(map[string][]DirEntry)
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := volume.ReadDir(context.Background(), dir)
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", dir, err)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		out[dir] = entries
		for _, entry := range entries {
			child := filepath.ToSlash(filepath.Join(dir, entry.Name))
			if entry.Attr.Kind != KindDir {
				continue
			}
			walk(child)
		}
	}
	walk("")
	return out
}

// TestLazySnapshotMatchesEagerSnapshot checks that laziness does not change what
// Snapshot writes: the same tree must produce the same snapshot ID whether the
// directories were visited on demand or loaded up front.
func TestLazySnapshotMatchesEagerSnapshot(t *testing.T) {
	f := lazyFixture(t, 6)
	ctx := context.Background()

	lazy := f.open(Options{})
	if _, err := lazy.Stat(ctx, "d03/a.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	lazyResult, err := lazy.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	eager := f.open(Options{})
	if err := eager.loadAllDirs(ctx); err != nil {
		t.Fatalf("loadAllDirs: %v", err)
	}
	eagerResult, err := eager.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if lazyResult.ID != eagerResult.ID {
		t.Fatalf("lazy snapshot %s, eager snapshot %s", lazyResult.ID, eagerResult.ID)
	}
	if lazyResult.Stats != eagerResult.Stats {
		t.Fatalf("lazy stats %+v, eager stats %+v", lazyResult.Stats, eagerResult.Stats)
	}
}

// TestLazyDirectoryMutationsSeeUnloadedEntries covers the structural operations
// that must not treat an unloaded directory as empty: removing or replacing a
// directory whose entries were never listed still has to fail with ENOTEMPTY.
func TestLazyDirectoryMutationsSeeUnloadedEntries(t *testing.T) {
	f := lazyFixture(t, 4)
	volume := f.open(Options{})
	ctx := context.Background()

	if err := volume.Remove(ctx, "d02"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Remove(d02) = %v, want ErrNotEmpty", err)
	}
	if err := volume.Rename(ctx, "empty", "d03"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("Rename(empty, d03) = %v, want ErrNotEmpty", err)
	}
	// The failed rename must not have disturbed either directory.
	entries, err := volume.ReadDir(ctx, "d03")
	if err != nil {
		t.Fatalf("ReadDir(d03): %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("d03 has %d entries after a failed rename, want 2", len(entries))
	}
}

// TestLazyMkdirUnderUnloadedParent checks that a write into a directory that has
// never been listed still resolves the parent.
func TestLazyMkdirUnderUnloadedParent(t *testing.T) {
	f := lazyFixture(t, 3)
	volume := f.open(Options{})
	ctx := context.Background()

	if err := volume.Mkdir(ctx, "d02/new", 0o755); err != nil {
		t.Fatalf("Mkdir(d02/new): %v", err)
	}
	if err := volume.Mkdir(ctx, "d02/new", 0o755); !errors.Is(err, ErrExists) {
		t.Fatalf("second Mkdir = %v, want ErrExists", err)
	}
	if _, err := volume.Stat(ctx, "d02/new"); err != nil {
		t.Fatalf("Stat(d02/new): %v", err)
	}
	if err := volume.Remove(ctx, "d02/new"); err != nil {
		t.Fatalf("Remove(d02/new): %v", err)
	}
}

// TestConcurrentStructuralWritesAndListings keeps a reader on a directory while
// another goroutine renames it and a third creates inside it. A rename can move
// a directory that was never listed onto a path another writer already resolved;
// the writers must load the parent before touching its children map.
func TestConcurrentStructuralWritesAndListings(t *testing.T) {
	f := newFixture(t)
	const dirs = 6
	names := make([]string, dirs)
	for i := range dirs {
		names[i] = fmt.Sprintf("e%d", i)
		f.mkdir(names[i])
	}
	f.build()
	volume := f.open(Options{})
	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for round := 0; round < 300; round++ {
			// Listing may fail while the directory is renamed away; the point is
			// that it must not crash.
			_, _ = volume.ReadDir(ctx, names[round%dirs])
		}
	}()
	go func() {
		defer wg.Done()
		for round := 0; round < 300; round++ {
			from := names[round%dirs]
			to := names[(round+1)%dirs]
			_ = volume.Rename(ctx, from, to)
			_ = volume.Rename(ctx, to, from)
		}
	}()
	go func() {
		defer wg.Done()
		for round := 0; round < 300; round++ {
			dir := names[round%dirs]
			path := filepath.Join(dir, "x")
			_ = volume.Mkdir(ctx, path, 0o755)
			_ = volume.Remove(ctx, path)
			file, err := volume.Open(ctx, filepath.Join(dir, "y"), os.O_CREATE|os.O_WRONLY, 0o644)
			if err == nil {
				file.Close()
				_ = volume.Remove(ctx, filepath.Join(dir, "y"))
			}
		}
	}()
	wg.Wait()
}

// TestConcurrentReadDirAndRename keeps a reader listing a directory while
// another goroutine renames one of its entries. ReadDir snapshots the names
// under the volume lock and builds the result outside it, so it must not read
// the mutable node name afterwards: a rename between the two steps used to leave
// the lookup map without an entry and crash on a nil node.
func TestConcurrentReadDirAndRename(t *testing.T) {
	f := newFixture(t)
	const files = 256
	f.mkdir("hot")
	for i := range files {
		f.write(fmt.Sprintf("hot/f%03d", i), "x")
	}
	f.build()
	volume := f.open(Options{})
	ctx := context.Background()

	const rounds = 5000
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range rounds {
			entries, err := volume.ReadDir(ctx, "hot")
			if err != nil {
				// A concurrent rename can move the directory itself; here it
				// stays put, so a failure is a real bug.
				t.Errorf("ReadDir(hot): %v", err)
				return
			}
			for _, entry := range entries {
				if entry.Name == "" || entry.Attr.Kind == 0 {
					t.Errorf("ReadDir(hot) returned an empty entry: %+v", entry)
					return
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range rounds {
			if err := volume.Rename(ctx, "hot/f000", "hot/moved"); err != nil {
				t.Errorf("Rename(f000, moved): %v", err)
				return
			}
			if err := volume.Rename(ctx, "hot/moved", "hot/f000"); err != nil {
				t.Errorf("Rename(moved, f000): %v", err)
				return
			}
		}
	}()
	wg.Wait()

	entries, err := volume.ReadDir(ctx, "hot")
	if err != nil {
		t.Fatalf("final ReadDir(hot): %v", err)
	}
	if len(entries) != files {
		t.Fatalf("final listing has %d entries, want %d", len(entries), files)
	}
}

// blockingSource stalls the first read of one tree object until the test
// releases it, so a test can look at the volume while a decode is in flight.
type blockingSource struct {
	store.Source
	digest  format.Digest
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingSource) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	if d == b.digest {
		b.once.Do(func() {
			close(b.entered)
			<-b.release
		})
	}
	return b.Source.Get(ctx, d)
}

// TestStructuralWriteDecodesOutsideTheLock checks the narrower property that
// keeps lazy loading from stalling the volume: while a directory is being
// decoded, lockLoadedDirs must not hold f.mu. The test calls that helper
// directly, so it does not say that a structural write never takes the lock; the
// write takes it after the load, and the f.mu the caller gets back is held on
// purpose. The mutation that fails it wraps the fetch in f.mu, which also
// deadlocks because loadDir re-enters the lock, so the failure proves the lock is
// not held across the fetch, not that the whole operation is lock-free.
func TestStructuralWriteDecodesOutsideTheLock(t *testing.T) {
	f := lazyFixture(t, 4)
	ctx := context.Background()
	probe := f.open(Options{ReadOnly: true})
	root := probe.snapshot.Root
	probe.Close()

	data, err := f.objects.Get(ctx, root)
	if err != nil {
		t.Fatalf("read root tree: %v", err)
	}
	tree, err := format.DecodeTree(data)
	if err != nil {
		t.Fatalf("decode root tree: %v", err)
	}
	var digest format.Digest
	for _, entry := range tree.Entries {
		if entry.Name == "d01" {
			digest = entry.Digest
		}
	}
	if digest == "" {
		t.Fatal("the root tree has no d01 entry")
	}
	source := &blockingSource{
		Source:  f.objects,
		digest:  digest,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	t.Cleanup(func() { cache.Close() })
	volume := f.open(Options{Objects: cache})

	done := make(chan error, 1)
	go func() {
		if _, err := volume.lockLoadedDirs(ctx, "d01"); err != nil {
			done <- err
			return
		}
		volume.mu.Unlock()
		done <- nil
	}()

	select {
	case <-source.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the test source never saw the d01 tree fetch")
	}
	// The decode is blocked, so the volume lock must be free.
	locked := make(chan struct{})
	go func() {
		volume.mu.Lock()
		//lint:ignore SA2001 acquiring the lock is the assertion
		volume.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		close(source.release)
		t.Fatal("a structural write held the volume lock while decoding a tree object")
	}
	close(source.release)
	if err := <-done; err != nil {
		t.Fatalf("lockLoadedDirs(d01): %v", err)
	}
}

// TestLockLoadedDirsStopsOnCancellation checks that a cancelled context ends the
// retry loop, and that the helper returns without leaving f.mu locked.
func TestLockLoadedDirsStopsOnCancellation(t *testing.T) {
	f := lazyFixture(t, 2)
	volume := f.open(Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := volume.lockLoadedDirs(ctx, "d00"); !errors.Is(err, context.Canceled) {
		t.Fatalf("lockLoadedDirs with a cancelled context = %v, want context.Canceled", err)
	}
	volume.mu.Lock()
	//lint:ignore SA2001 acquiring the lock is the assertion
	volume.mu.Unlock()
}

// TestRetentionResolvesUnloadedDirectory checks that retention works on a file
// whose directory has never been listed. The eager tree loaded everything, so
// the old implementation hid the dependency on a full tree.
func TestRetentionResolvesUnloadedDirectory(t *testing.T) {
	f := lazyFixture(t, 4)
	volume := f.open(Options{ReadOnly: true})
	ctx := context.Background()

	if err := volume.SetRetention(ctx, "d03/a.txt", 1); err != nil {
		t.Fatalf("SetRetention(d03/a.txt, 1): %v", err)
	}
	if err := volume.SetRetention(ctx, "d03/a.txt", 0); err != nil {
		t.Fatalf("SetRetention(d03/a.txt, 0): %v", err)
	}
	if err := volume.SetRetention(ctx, "d03/missing.txt", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetRetention(missing) = %v, want ErrNotFound", err)
	}
}

// TestLazyCorruptTreeIsReported checks that a missing tree object on a path that
// is actually visited still fails closed.
func TestLazyCorruptTreeIsReported(t *testing.T) {
	f := lazyFixture(t, 2)
	volume := f.open(Options{ReadOnly: true})
	ctx := context.Background()

	data, err := f.objects.Get(ctx, volume.snapshot.Root)
	if err != nil {
		t.Fatalf("read root tree: %v", err)
	}
	tree, err := format.DecodeTree(data)
	if err != nil {
		t.Fatalf("decode root tree: %v", err)
	}
	var digest format.Digest
	for _, entry := range tree.Entries {
		if entry.Name == "d01" {
			digest = entry.Digest
		}
	}
	if digest == "" {
		t.Fatal("the root tree has no d01 entry")
	}
	f.objects.Delete(digest)
	// The root was already decoded by Open, so only a visit to d01 hits the
	// missing object.
	if _, err := volume.ReadDir(ctx, "d01"); !errors.Is(err, ErrCorruptManifest) {
		t.Fatalf("ReadDir(d01) = %v, want ErrCorruptManifest", err)
	}
}

// benchTree builds a snapshot under a benchmark's temporary directory and
// returns the stores a volume needs.
func benchTree(b *testing.B, populate func(root string)) (*store.Memory, *store.MemorySnapshots, format.Digest) {
	b.Helper()
	root := b.TempDir()
	populate(root)
	objects := store.NewMemory()
	snaps := store.NewMemorySnapshots()
	result, err := Build(context.Background(), snaps, objects, root, BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		b.Fatalf("Build: %v", err)
	}
	return objects, snaps, result.ID
}

// openForBench opens a fresh volume over a built snapshot. The caller closes the
// volume and the cache.
func openForBench(b *testing.B, objects *store.Memory, snaps *store.MemorySnapshots, id format.Digest) (*FS, *store.Cache) {
	b.Helper()
	cache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 64 << 20})
	if err != nil {
		b.Fatalf("OpenCache: %v", err)
	}
	volume, err := Open(context.Background(), Options{Snapshots: snaps, Objects: cache, ID: id, ReadOnly: true})
	if err != nil {
		cache.Close()
		b.Fatalf("Open: %v", err)
	}
	return volume, cache
}

// BenchmarkFirstReadWideTree is the control for the first-read target: a tree
// with a thousand directories, of which a session touches one. "lazy" is the
// new Open; "eager" reproduces the old Open that decoded every directory.
func BenchmarkFirstReadWideTree(b *testing.B) {
	objects, snaps, id := benchTree(b, func(root string) {
		for i := range 1000 {
			dir := filepath.Join(root, fmt.Sprintf("d%04d", i))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				b.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
				b.Fatalf("WriteFile: %v", err)
			}
		}
	})
	b.Run("lazy", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			volume, cache := openForBench(b, objects, snaps, id)
			if _, err := volume.Stat(context.Background(), "d0500/a.txt"); err != nil {
				b.Fatalf("Stat: %v", err)
			}
			b.ReportMetric(float64(volume.DirLoads()), "dirs/op")
			volume.Close()
			cache.Close()
		}
	})
	b.Run("eager", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			volume, cache := openForBench(b, objects, snaps, id)
			if err := volume.loadAllDirs(context.Background()); err != nil {
				b.Fatalf("loadAllDirs: %v", err)
			}
			if _, err := volume.Stat(context.Background(), "d0500/a.txt"); err != nil {
				b.Fatalf("Stat: %v", err)
			}
			b.ReportMetric(float64(volume.DirLoads()), "dirs/op")
			volume.Close()
			cache.Close()
		}
	})
}

// BenchmarkFirstReadDeepPath is the deep-path control: a path deeper than ten
// levels, with a sibling directory at every level. Lazy loading must not be
// slower than the eager load it replaces.
func BenchmarkFirstReadDeepPath(b *testing.B) {
	const depth = 12
	objects, snaps, id := benchTree(b, func(root string) {
		dir := root
		for level := range depth {
			dir = filepath.Join(dir, fmt.Sprintf("l%02d", level))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				b.Fatalf("MkdirAll: %v", err)
			}
			sibling := filepath.Join(filepath.Dir(dir), fmt.Sprintf("sib%02d", level))
			if err := os.MkdirAll(sibling, 0o755); err != nil {
				b.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(sibling, "f.txt"), []byte("s"), 0o644); err != nil {
				b.Fatalf("WriteFile: %v", err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "leaf.txt"), []byte("leaf"), 0o644); err != nil {
			b.Fatalf("WriteFile: %v", err)
		}
	})
	leaf := "l00/l01/l02/l03/l04/l05/l06/l07/l08/l09/l10/l11/leaf.txt"
	b.Run("lazy", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			volume, cache := openForBench(b, objects, snaps, id)
			if _, err := volume.Stat(context.Background(), leaf); err != nil {
				b.Fatalf("Stat: %v", err)
			}
			b.ReportMetric(float64(volume.DirLoads()), "dirs/op")
			volume.Close()
			cache.Close()
		}
	})
	b.Run("eager", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			volume, cache := openForBench(b, objects, snaps, id)
			if err := volume.loadAllDirs(context.Background()); err != nil {
				b.Fatalf("loadAllDirs: %v", err)
			}
			if _, err := volume.Stat(context.Background(), leaf); err != nil {
				b.Fatalf("Stat: %v", err)
			}
			b.ReportMetric(float64(volume.DirLoads()), "dirs/op")
			volume.Close()
			cache.Close()
		}
	})
}
