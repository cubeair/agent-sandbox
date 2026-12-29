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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// fixture is a snapshot built from a temporary directory, plus the in-memory
// objects and snapshot headers it needs.
type fixture struct {
	t       *testing.T
	src     string
	objects *store.Memory
	snaps   *store.MemorySnapshots
	layout  format.Layout
	id      format.Digest
}

// newFixture returns a fixture with a small chunk size, so boundary cases fit in
// a few dozen bytes of test data.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	return &fixture{
		t:       t,
		src:     t.TempDir(),
		objects: store.NewMemory(),
		snaps:   store.NewMemorySnapshots(),
		layout:  format.Layout{ChunkSize: 64, SmallFileMax: 16},
	}
}

// build snapshots the fixture's source directory. The fixture stores the
// snapshot in the unpacked v1 layout so tests about lazy object fetches and
// object-level corruption keep exercising those mechanics; pack mechanics have
// their own tests.
func (f *fixture) build() format.Digest {
	f.t.Helper()
	result, err := Build(context.Background(), f.snaps, f.objects, f.src, BuildOptions{Layout: f.layout})
	if err != nil {
		f.t.Fatalf("Build: %v", err)
	}
	f.id = unpackSnapshotForTest(f.t, f.snaps, f.objects, result.ID)
	return f.id
}

// unpackSnapshotForTest rewrites a packed snapshot as its v1 equivalent by
// copying every pack member into the object store and dropping the pack
// objects. The returned digest is the ID of the v1 header.
func unpackSnapshotForTest(t *testing.T, snaps store.SnapshotStore, objects *store.Memory, id format.Digest) format.Digest {
	t.Helper()
	ctx := context.Background()
	snapshot, err := snaps.LoadSnapshot(ctx, id)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if snapshot.Format != format.SnapshotFormatV2 {
		return id
	}
	for _, digest := range snapshot.Packs {
		raw, err := objects.Get(ctx, digest)
		if err != nil {
			t.Fatalf("Get pack %s: %v", digest, err)
		}
		pack, err := format.DecodePack(raw)
		if err != nil {
			t.Fatalf("DecodePack %s: %v", digest, err)
		}
		headerLen := int64(format.PackHeaderLen(raw))
		for _, entry := range pack.Entries {
			start := headerLen + entry.Offset
			member := raw[start : start+entry.Size]
			if _, err := objects.Put(ctx, entry.Digest, append([]byte(nil), member...)); err != nil {
				t.Fatalf("Put unpacked object %s: %v", entry.Digest, err)
			}
		}
		objects.Delete(digest)
	}
	plain := *snapshot
	plain.Format = format.SnapshotFormat
	plain.Packs = nil
	plainID, _, err := snaps.SaveSnapshot(ctx, &plain, store.SnapshotMeta{})
	if err != nil {
		t.Fatalf("SaveSnapshot unpacked: %v", err)
	}
	return plainID
}

// openCache returns a cache over the fixture's objects.
func (f *fixture) openCache() *store.Cache {
	f.t.Helper()
	cache, err := store.OpenCache(store.CacheOptions{Source: f.objects, MemoryBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		f.t.Fatalf("OpenCache: %v", err)
	}
	f.t.Cleanup(func() { cache.Close() })
	return cache
}

// open returns an FS over the fixture's snapshot.
func (f *fixture) open(opts Options) *FS {
	f.t.Helper()
	if opts.Snapshots == nil {
		opts.Snapshots = f.snaps
	}
	if opts.Objects == nil {
		opts.Objects = f.openCache()
	}
	if opts.Writes == nil {
		opts.Writes = f.objects
	}
	if opts.ID == "" {
		opts.ID = f.id
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Unix(1700000000, 0).UTC() }
	}
	fs, err := Open(context.Background(), opts)
	if err != nil {
		f.t.Fatalf("Open: %v", err)
	}
	f.t.Cleanup(func() { fs.Close() })
	return fs
}

// write puts a file under the fixture's source directory.
func (f *fixture) write(rel, content string) {
	f.t.Helper()
	writeTreeFile(f.t, f.src, rel, content)
}

// mkdir creates a directory under the fixture's source directory.
func (f *fixture) mkdir(rel string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.src, filepath.FromSlash(rel)), 0o755); err != nil {
		f.t.Fatalf("MkdirAll(%s): %v", rel, err)
	}
}

// symlink creates a symlink under the fixture's source directory.
func (f *fixture) symlink(rel, target string) {
	f.t.Helper()
	path := filepath.Join(f.src, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatalf("MkdirAll for symlink: %v", err)
	}
	if err := os.Symlink(target, path); err != nil {
		f.t.Fatalf("Symlink(%s, %s): %v", rel, target, err)
	}
}

// writeTreeFile writes one file, creating parent directories.
func writeTreeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll for %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", rel, err)
	}
}

// readAll reads a whole file through the FS.
func readAll(t *testing.T, fs *FS, path string) string {
	t.Helper()
	handle, err := fs.Open(context.Background(), path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open(%s): %v", path, err)
	}
	defer handle.Close()
	attr, err := handle.Stat()
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	buf := make([]byte, attr.Size)
	n, err := handle.ReadAt(buf, 0)
	if err != nil {
		t.Fatalf("ReadAt(%s): %v", path, err)
	}
	return string(buf[:n])
}

func TestBuildIsDeterministicAndSharesObjects(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello")
	f.write("dir/b.txt", "world")
	f.mkdir("empty")
	f.symlink("link", "a.txt")

	first, err := Build(context.Background(), f.snaps, f.objects, f.src, BuildOptions{Layout: f.layout, IgnoreMTime: true})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	second, err := Build(context.Background(), f.snaps, f.objects, f.src, BuildOptions{Layout: f.layout, IgnoreMTime: true})
	if err != nil {
		t.Fatalf("Build again: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("same tree built to %s and %s", first.ID, second.ID)
	}
	if second.NewObjects != 0 {
		t.Fatalf("rebuilding wrote %d new objects, want 0", second.NewObjects)
	}
	if second.ReusedObjects == 0 {
		t.Fatalf("rebuilding reused no objects")
	}
	if first.Stats.Files != 2 || first.Stats.Dirs != 3 || first.Stats.Symlinks != 1 {
		t.Fatalf("stats = %+v", first.Stats)
	}

	// A different chunk layout is a different snapshot: the header records it.
	other, err := Build(context.Background(), f.snaps, f.objects, f.src, BuildOptions{
		Layout:      format.Layout{ChunkSize: 32, SmallFileMax: 8},
		IgnoreMTime: true,
	})
	if err != nil {
		t.Fatalf("Build with another layout: %v", err)
	}
	if other.ID == first.ID {
		t.Fatal("snapshots with different chunk layouts share an ID")
	}
}

func TestStatAndListDoNotFetchContent(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", strings.Repeat("x", 200))
	f.write("dir/b.txt", "b")
	f.build()
	source := &classifyingStore{Store: f.objects}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	fs := f.open(Options{Objects: cache})

	// The tree is lazy: metadata operations fetch a directory's tree object the
	// first time they look inside it. They must never fetch a file object or a
	// chunk.
	if _, err := fs.Stat(context.Background(), "a.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	entries, err := fs.ReadDir(context.Background(), "")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 2 || entries[0].Name != "a.txt" || entries[1].Name != "dir" {
		t.Fatalf("ReadDir = %+v", entries)
	}
	if _, err := fs.ReadDir(context.Background(), "dir"); err != nil {
		t.Fatalf("ReadDir(dir): %v", err)
	}
	if got := source.files.Load(); got != 0 {
		t.Fatalf("metadata operations fetched %d file objects", got)
	}
	if got := source.chunks.Load(); got != 0 {
		t.Fatalf("metadata operations fetched %d chunks", got)
	}
	if source.trees.Load() == 0 {
		t.Fatal("the lazy tree fetched no directory object at all")
	}
}

// classifyingStore counts reads by object type, so a test can tell a directory
// fetch apart from a content fetch.
type classifyingStore struct {
	store.Store
	trees  atomic.Int64
	files  atomic.Int64
	chunks atomic.Int64
}

// Get classifies the object before returning it.
func (s *classifyingStore) Get(ctx context.Context, digest format.Digest) ([]byte, error) {
	data, err := s.Store.Get(ctx, digest)
	if err != nil {
		return nil, err
	}
	var header struct {
		Format string `json:"format"`
	}
	switch {
	case json.Unmarshal(data, &header) != nil:
		s.chunks.Add(1)
	case header.Format == format.TreeFormat:
		s.trees.Add(1)
	case header.Format == format.FileFormat:
		s.files.Add(1)
	default:
		s.chunks.Add(1)
	}
	return data, nil
}

func TestReadAtFetchesOnlyCoveringChunks(t *testing.T) {
	f := newFixture(t)
	content := distinctContent(320) // 5 chunks of 64, no two chunks equal
	f.write("big.txt", content)
	f.build()
	var events []Event
	fs := f.open(Options{Observer: observerFunc(func(ev Event) {
		if ev.Op == OpReadAt {
			events = append(events, ev)
		}
	})})
	before := f.objects.Gets()

	handle, err := fs.Open(context.Background(), "big.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	buf := make([]byte, 8)
	if _, err := handle.ReadAt(buf, 190); err != nil { // spans chunks 2 and 3
		t.Fatalf("ReadAt: %v", err)
	}
	if got := string(buf); got != content[190:198] {
		t.Fatalf("read %q, want %q", got, content[190:198])
	}
	// One file object to learn the chunk list, plus the two chunks the range
	// covers.
	if got := f.objects.Gets() - before; got != 3 {
		t.Fatalf("read caused %d store reads, want 3", got)
	}
	if len(events) != 1 {
		t.Fatalf("observed %d read events", len(events))
	}
	if got := events[0].BytesFetched; got != 128 {
		t.Fatalf("BytesFetched = %d, want 128", got)
	}
	if len(events[0].Blocks) != 2 || events[0].Blocks[0] != 2 || events[0].Blocks[1] != 3 {
		t.Fatalf("blocks = %v", events[0].Blocks)
	}
	if events[0].CacheHit {
		t.Fatal("first read reported a cache hit")
	}

	// A second read of the same range is a cache hit and fetches nothing.
	before = f.objects.Gets()
	if _, err := handle.ReadAt(buf, 190); err != nil {
		t.Fatalf("ReadAt again: %v", err)
	}
	if got := f.objects.Gets() - before; got != 0 {
		t.Fatalf("cached read fetched %d chunks", got)
	}
	if !events[1].CacheHit || events[1].BytesFetched != 0 {
		t.Fatalf("cached read event = %+v", events[1])
	}
}

func TestReadPastEndAndSeek(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "0123456789")
	f.build()
	fs := f.open(Options{})
	handle, err := fs.Open(context.Background(), "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	buf := make([]byte, 4)
	n, err := handle.ReadAt(buf, 8)
	if !errors.Is(err, io.EOF) || n != 2 || string(buf[:n]) != "89" {
		t.Fatalf("ReadAt near end = %d, %v, %q; want a 2 byte read ending in io.EOF", n, err, buf[:n])
	}
	n, err = handle.ReadAt(buf, 10)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt at end = %d, %v, want (0, io.EOF)", n, err)
	}
	n, err = handle.ReadAt(buf, 40)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt past end = %d, %v, want (0, io.EOF)", n, err)
	}
	// An empty buffer is a zero byte read, not a read at EOF.
	if n, err := handle.ReadAt(nil, 10); n != 0 || err != nil {
		t.Fatalf("ReadAt with an empty buffer = %d, %v, want (0, nil)", n, err)
	}
	// io.ReadFull drives the same contract through the sequential reader.
	if _, err := handle.Seek(8, 0); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if _, err := io.ReadFull(handle, make([]byte, 4)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReadFull past end = %v, want io.ErrUnexpectedEOF", err)
	}
	if _, err := handle.Seek(2, 0); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	n, err = handle.Read(buf[:3])
	if err != nil || string(buf[:n]) != "234" {
		t.Fatalf("Read after Seek = %q, %v", buf[:n], err)
	}
	off, err := handle.Seek(0, 2)
	if err != nil || off != 10 {
		t.Fatalf("Seek end = %d, %v", off, err)
	}
	if _, err := handle.Seek(-20, 2); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Seek before start = %v", err)
	}
}

func TestOpenIsLazy(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", strings.Repeat("z", 100))
	f.build()
	fs := f.open(Options{})
	before := f.objects.Gets()
	handle, err := fs.Open(context.Background(), "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	// The file object is read to learn the chunk list; no chunk content.
	handle2, err := fs.Open(context.Background(), "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open again: %v", err)
	}
	defer handle2.Close()
	if got := f.objects.Gets(); got != before {
		t.Fatalf("opening a file read %d metadata objects", got-before)
	}
	if _, err := handle.Read(make([]byte, 1)); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got := f.objects.Gets(); got != before+2 {
		// One file object plus one chunk.
		t.Fatalf("first read caused %d store reads, want 2", got-before)
	}
}

func TestConcurrentReadsOfOneFile(t *testing.T) {
	f := newFixture(t)
	content := strings.Repeat("abcdefgh", 512) // 4 KiB
	f.write("big.txt", content)
	f.build()
	fs := f.open(Options{})

	const readers = 8
	var wg sync.WaitGroup
	errs := make([]error, readers)
	wg.Add(readers)
	for i := range readers {
		go func(i int) {
			defer wg.Done()
			handle, err := fs.Open(context.Background(), "big.txt", os.O_RDONLY, 0)
			if err != nil {
				errs[i] = err
				return
			}
			defer handle.Close()
			buf := make([]byte, 300)
			for off := int64(0); off < int64(len(content)); off += 300 {
				n, err := handle.ReadAt(buf, off)
				if err != nil && !errors.Is(err, io.EOF) {
					errs[i] = err
					return
				}
				if got, want := string(buf[:n]), content[off:off+int64(n)]; got != want {
					errs[i] = fmt.Errorf("reader %d at %d read %q, want %q", i, off, got, want)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("reader %d: %v", i, err)
		}
	}
}

func TestMissingAndCorruptChunks(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", strings.Repeat("a", 100))
	f.build()
	fs := f.open(Options{})

	// Find the only chunk and remove it from the store.
	handle, err := fs.Open(context.Background(), "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	chunks, _, err := fs.fileChunks(context.Background(), handle.node)
	if err != nil {
		t.Fatalf("fileChunks: %v", err)
	}
	handle.Close()
	if len(chunks) != 2 {
		t.Fatalf("chunk count = %d", len(chunks))
	}
	f.objects.Delete(chunks[0].Digest)

	// Drop the cache so the removal is visible, then read again.
	broken := f.open(Options{Objects: f.openCache()})
	if _, err := broken.Stat(context.Background(), "a.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	brokenHandle, err := broken.Open(context.Background(), "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer brokenHandle.Close()
	_, err = brokenHandle.ReadAt(make([]byte, 100), 0)
	if !errors.Is(err, ErrChunkMissing) {
		t.Fatalf("read with a missing chunk = %v", err)
	}

	// A source that returns wrong bytes must surface as corruption.
	source := &wrongSource{inner: f.objects, digest: chunks[1].Digest}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	corruptFS := f.open(Options{Objects: cache})
	corruptHandle, err := corruptFS.Open(context.Background(), "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer corruptHandle.Close()
	if _, err := corruptHandle.ReadAt(make([]byte, 100), 90); !errors.Is(err, ErrChunkCorrupt) {
		t.Fatalf("read with a corrupt chunk = %v", err)
	}
}

// wrongSource returns wrong bytes for one digest.
type wrongSource struct {
	inner  store.Source
	digest format.Digest
}

func (s *wrongSource) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	if d == s.digest {
		return []byte("not the chunk you are looking for"), nil
	}
	return s.inner.Get(ctx, d)
}

// distinctContent returns n bytes that differ from each other, so two chunks of
// a file never deduplicate into one object.
func distinctContent(n int) string {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte('a' + i%26)
		if i%64 == 0 {
			out[i] = byte('0' + i/64%10)
		}
	}
	return string(out)
}

// observerFunc adapts a function to Observer.
type observerFunc func(Event)

func (f observerFunc) Observe(ev Event) { f(ev) }

func TestCacheSurvivesRestart(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", distinctContent(200))
	f.build()
	cacheDir := t.TempDir()
	ctx := context.Background()

	openWithDiskCache := func() (*store.Cache, *FS) {
		cache, err := store.OpenCache(store.CacheOptions{
			Source:         f.objects,
			MemoryBytes:    1 << 20,
			DiskDir:        cacheDir,
			DiskBytes:      1 << 20,
			VerifyDiskRead: true,
		})
		if err != nil {
			t.Fatalf("OpenCache: %v", err)
		}
		fs, err := Open(ctx, Options{
			Snapshots: f.snaps,
			Objects:   cache,
			Writes:    f.objects,
			ID:        f.id,
			ReadOnly:  true,
			SpoolDir:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return cache, fs
	}

	first, firstFS := openWithDiskCache()
	if got := readAll(t, firstFS, "a.txt"); got != distinctContent(200) {
		t.Fatalf("first read = %q", got)
	}
	firstFS.Close()
	if err := first.Close(); err != nil {
		t.Fatalf("Close cache: %v", err)
	}

	before := f.objects.Gets()
	second, secondFS := openWithDiskCache()
	defer second.Close()
	defer secondFS.Close()
	var events []Event
	secondFS.observer = observerFunc(func(ev Event) {
		if ev.Op == OpReadAt || ev.Op == OpRead {
			events = append(events, ev)
		}
	})
	if got := readAll(t, secondFS, "a.txt"); got != distinctContent(200) {
		t.Fatalf("second read = %q", got)
	}
	if got := f.objects.Gets(); got != before {
		t.Fatalf("the restart read %d objects from the source", got-before)
	}
	if len(events) == 0 || !events[0].CacheHit || events[0].BytesFetched != 0 {
		t.Fatalf("restart read did not hit the disk cache: %+v", events)
	}
}

func TestRenameOntoDirectoryUsesPOSIXErrors(t *testing.T) {
	f := newFixture(t)
	f.write("file.txt", "F")
	f.write("nonempty/y.txt", "Y")
	f.mkdir("empty")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	ctx := context.Background()

	// rename(2) reports EISDIR for a non-directory source, whether or not the
	// destination directory is empty.
	if err := fs.Rename(ctx, "file.txt", "nonempty"); !errors.Is(err, ErrIsDir) {
		t.Fatalf("rename a file onto a non-empty directory = %v, want ErrIsDir", err)
	}
	if err := fs.Rename(ctx, "file.txt", "empty"); !errors.Is(err, ErrIsDir) {
		t.Fatalf("rename a file onto an empty directory = %v, want ErrIsDir", err)
	}
	if err := fs.Rename(ctx, "nonempty", "file.txt"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("rename a directory onto a file = %v, want ErrNotDir", err)
	}
	if err := fs.Rename(ctx, "empty", "nonempty"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("rename a directory onto a non-empty directory = %v, want ErrNotEmpty", err)
	}
	// A rejected rename leaves both sides untouched.
	if got := readAll(t, fs, "file.txt"); got != "F" {
		t.Fatalf("file.txt after rejected renames = %q", got)
	}
	if got := readAll(t, fs, "nonempty/y.txt"); got != "Y" {
		t.Fatalf("nonempty/y.txt after rejected renames = %q", got)
	}
}

// TestCraftedFileSizeMismatch reads a snapshot whose tree entry is larger than
// its file object. The read path must report corruption instead of indexing past
// the chunk list.
func TestCraftedFileSizeMismatch(t *testing.T) {
	ctx := context.Background()
	objects := store.NewMemory()
	snaps := store.NewMemorySnapshots()
	layout := format.DefaultLayout()

	content := []byte("abcd")
	chunkDigest := format.Sum(content)
	if _, err := objects.Put(ctx, chunkDigest, content); err != nil {
		t.Fatalf("Put chunk: %v", err)
	}
	fileObject := &format.FileObject{
		Format: format.FileFormat,
		Size:   int64(len(content)),
		Chunks: []format.Chunk{{Digest: chunkDigest, Size: int64(len(content))}},
	}
	fileData, err := fileObject.Marshal()
	if err != nil {
		t.Fatalf("Marshal file object: %v", err)
	}
	fileDigest := format.Sum(fileData)
	if _, err := objects.Put(ctx, fileDigest, fileData); err != nil {
		t.Fatalf("Put file object: %v", err)
	}
	// The tree claims one chunk more than the file object has.
	entrySize := int64(len(content)) + layout.ChunkSize
	tree := format.NewTree([]format.Entry{{
		Name:   "a.txt",
		Type:   format.TypeFile,
		Mode:   0o644,
		Size:   entrySize,
		Digest: fileDigest,
	}})
	treeDigest, err := tree.Digest()
	if err != nil {
		t.Fatalf("Tree digest: %v", err)
	}
	treeData, err := tree.Marshal()
	if err != nil {
		t.Fatalf("Marshal tree: %v", err)
	}
	if _, err := objects.Put(ctx, treeDigest, treeData); err != nil {
		t.Fatalf("Put tree: %v", err)
	}
	header := &format.Snapshot{
		Format:       format.SnapshotFormat,
		ChunkSize:    layout.ChunkSize,
		SmallFileMax: layout.SmallFileMax,
		Compression:  format.CompressionNone,
		Root:         treeDigest,
		Stats:        format.Stats{Files: 1, Dirs: 1, Bytes: entrySize},
	}
	id, _, err := snaps.SaveSnapshot(ctx, header, store.SnapshotMeta{})
	if err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	fs, err := Open(ctx, Options{Snapshots: snaps, Objects: cache, Writes: objects, ID: id, SpoolDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer fs.Close()

	handle, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open(a.txt): %v", err)
	}
	defer handle.Close()
	// The first read loads the file object. It also has to reject the mismatch:
	// sizing the read from the entry is what made the second read panic.
	if n, err := handle.ReadAt(make([]byte, 1), 0); !errors.Is(err, ErrCorruptManifest) {
		t.Errorf("first read of a mismatched file object = (%d, %v), want (0, ErrCorruptManifest)", n, err)
	}
	// The second read used to index past the chunk list and panic.
	if n, err := handle.ReadAt(make([]byte, 1), layout.ChunkSize); n != 0 || !errors.Is(err, ErrCorruptManifest) {
		t.Fatalf("read past a mismatched file object = (%d, %v), want (0, ErrCorruptManifest)", n, err)
	}
}

// TestRenameUpdatesParentMtime is the regression test for a rename that moved
// an entry without touching the directory it left or entered. NFSv3 clients
// cache attributes for actimeo seconds and change their directory verifier
// from this timestamp, so a stale one keeps showing the old entry.
func TestRenameUpdatesParentMtime(t *testing.T) {
	f := newFixture(t)
	f.write("src/a.txt", "A")
	f.write("dst/b.txt", "B")
	f.build()
	fs := f.open(Options{SpoolDir: t.TempDir()})
	defer fs.Close()
	ctx := context.Background()

	srcBefore, err := fs.Stat(ctx, "src")
	if err != nil {
		t.Fatalf("Stat src: %v", err)
	}
	dstBefore, err := fs.Stat(ctx, "dst")
	if err != nil {
		t.Fatalf("Stat dst: %v", err)
	}
	// Snapshot mtimes can share the clock tick with this test; move past it so
	// the assertion tests the behavior and not the timer.
	time.Sleep(2 * time.Millisecond)
	if err := fs.Rename(ctx, "src/a.txt", "dst/b.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	srcAfter, err := fs.Stat(ctx, "src")
	if err != nil {
		t.Fatalf("Stat src after: %v", err)
	}
	dstAfter, err := fs.Stat(ctx, "dst")
	if err != nil {
		t.Fatalf("Stat dst after: %v", err)
	}
	if !srcAfter.ModTime.After(srcBefore.ModTime) {
		t.Fatalf("source parent mtime did not advance: %v -> %v", srcBefore.ModTime, srcAfter.ModTime)
	}
	if !dstAfter.ModTime.After(dstBefore.ModTime) {
		t.Fatalf("target parent mtime did not advance: %v -> %v", dstBefore.ModTime, dstAfter.ModTime)
	}

	// A rename inside one directory must still advance it.
	dirBefore, err := fs.Stat(ctx, "dst")
	if err != nil {
		t.Fatalf("Stat dst: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := fs.Rename(ctx, "dst/b.txt", "dst/c.txt"); err != nil {
		t.Fatalf("Rename within one directory: %v", err)
	}
	dirAfter, err := fs.Stat(ctx, "dst")
	if err != nil {
		t.Fatalf("Stat dst after: %v", err)
	}
	if !dirAfter.ModTime.After(dirBefore.ModTime) {
		t.Fatalf("same-directory rename did not advance the parent: %v -> %v", dirBefore.ModTime, dirAfter.ModTime)
	}
}
