// Package blackbox holds independent boundary tests for the Workspace VFS PoC.
//
// It lives outside the delivered repository and imports only the packages the
// PoC exports, so it cannot reach unexported helpers and cannot change the code
// under test.
package blackbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

var ctx = context.Background()

// snap is one built snapshot plus the in-memory objects behind it.
type snap struct {
	objects *store.Memory
	snaps   *store.MemorySnapshots
	id      format.Digest
}

// buildTree writes files and symlinks into a temporary directory and snapshots it.
func buildTree(t *testing.T, files map[string]string, symlinks map[string]string) *snap {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	for name, target := range symlinks {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir for symlink %s: %v", name, err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatalf("symlink %s -> %s: %v", name, target, err)
		}
	}
	objects := store.NewMemory()
	snaps := store.NewMemorySnapshots()
	result, err := vfs.Build(ctx, snaps, objects, dir, vfs.BuildOptions{
		Layout:      format.DefaultLayout(),
		IgnoreMTime: true,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return &snap{objects: objects, snaps: snaps, id: result.ID}
}

// openFS opens a snapshot with a fresh cache in front of its objects.
func openFS(t *testing.T, s *snap, opts vfs.Options) *vfs.FS {
	t.Helper()
	cache, err := store.OpenCache(store.CacheOptions{
		Source:         s.objects,
		MemoryBytes:    1 << 20,
		VerifyDiskRead: true,
	})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	t.Cleanup(func() { cache.Close() })
	opts.Snapshots = s.snaps
	opts.Objects = cache
	if opts.Writes == nil {
		opts.Writes = s.objects
	}
	opts.ID = s.id
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Unix(1700000000, 0).UTC() }
	}
	fs, err := vfs.Open(ctx, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { fs.Close() })
	return fs
}

func readAll(t *testing.T, fs *vfs.FS, path string) (string, error) {
	t.Helper()
	h, err := fs.Open(ctx, path, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer h.Close()
	attr, err := h.Stat()
	if err != nil {
		return "", err
	}
	buf := make([]byte, attr.Size)
	n, err := h.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(buf[:n]), nil
}

// TestReadAtEOFContract checks the io.ReaderAt contract at the end of a file.
func TestReadAtEOFContract(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	fs := openFS(t, s, vfs.Options{})
	h, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	buf := make([]byte, 4)
	n, err := h.ReadAt(buf, 10)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("ReadAt at EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
	n, err = h.ReadAt(buf, 11)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("ReadAt past EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
	// io.Copy and io.ReadFull rely on io.EOF here. A reader that returns
	// (0, nil) at the end makes them spin, so only the sentinel is checked.
}

// TestCraftedSizeMismatch crafts a snapshot whose tree says a file is larger than
// its file object. The read path uses the tree size, so a mismatch can index past
// the chunk list.
func TestCraftedSizeMismatch(t *testing.T) {
	objects := store.NewMemory()
	snaps := store.NewMemorySnapshots()
	layout := format.DefaultLayout()

	chunk := []byte("abcd")
	chunkDigest := format.Sum(chunk)
	if _, err := objects.Put(ctx, chunkDigest, chunk); err != nil {
		t.Fatalf("Put chunk: %v", err)
	}
	fileObject := &format.FileObject{
		Format: format.FileFormat,
		Size:   int64(len(chunk)),
		Chunks: []format.Chunk{{Digest: chunkDigest, Size: int64(len(chunk))}},
	}
	fileData, err := fileObject.Marshal()
	if err != nil {
		t.Fatalf("Marshal file object: %v", err)
	}
	fileDigest := format.Sum(fileData)
	if _, err := objects.Put(ctx, fileDigest, fileData); err != nil {
		t.Fatalf("Put file object: %v", err)
	}
	tree := &format.Tree{
		Format: format.TreeFormat,
		Entries: []format.Entry{{
			Name:   "a.txt",
			Type:   format.TypeFile,
			Mode:   0o644,
			Size:   int64(len(chunk)) + format.DefaultChunkSize, // claims one chunk more than exists
			Digest: fileDigest,
		}},
	}
	treeData, err := tree.Marshal()
	if err != nil {
		t.Fatalf("Marshal tree: %v", err)
	}
	treeDigest := format.Sum(treeData)
	if _, err := objects.Put(ctx, treeDigest, treeData); err != nil {
		t.Fatalf("Put tree: %v", err)
	}
	header := &format.Snapshot{
		Format:       format.SnapshotFormat,
		ChunkSize:    layout.ChunkSize,
		SmallFileMax: layout.SmallFileMax,
		Compression:  format.CompressionNone,
		Root:         treeDigest,
		Stats:        format.Stats{Files: 1, Dirs: 1, Bytes: tree.Entries[0].Size},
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
	fs, err := vfs.Open(ctx, vfs.Options{Snapshots: snaps, Objects: cache, Writes: objects, ID: id})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer fs.Close()

	h, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open(a.txt): %v", err)
	}
	defer h.Close()
	buf := make([]byte, 1)
	// The first read loads the file object and uses the object's own size.
	_, _ = h.ReadAt(buf, 0)

	// The second read uses the tree size and walks past the chunk list.
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("PANIC: reading a snapshot whose tree size disagrees with its file object panicked: %v", r)
		}
	}()
	n, err := h.ReadAt(buf, format.DefaultChunkSize)
	if n != 0 || err == nil {
		t.Errorf("ReadAt past the file object's end = (%d, %v), want a graceful error", n, err)
	}
}

// TestSnapshotAfterCreateEmptyFile snapshots an overlay that created a file but
// never wrote to it.
func TestSnapshotAfterCreateEmptyFile(t *testing.T) {
	s := buildTree(t, map[string]string{"keep.txt": "keep"}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})

	h, err := fs.Open(ctx, "new.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open(O_CREATE): %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := fs.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot after creating an empty file: %v", err)
	}
}

// TestSnapshotAfterZeroLengthWrite is the workaround for an empty created file:
// one write of zero bytes materializes the spool file.
func TestSnapshotAfterZeroLengthWrite(t *testing.T) {
	s := buildTree(t, map[string]string{"keep.txt": "keep"}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})
	h, err := fs.Open(ctx, "new.txt", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("Open(O_CREATE): %v", err)
	}
	if _, err := h.Write(nil); err != nil {
		t.Fatalf("zero-length write: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := fs.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot after a zero-length write: %v", err)
	}
}

// TestSnapshotAfterTruncate snapshots a file emptied with O_TRUNC.
func TestSnapshotAfterTruncate(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})

	h, err := fs.Open(ctx, "a.txt", os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("Open(O_TRUNC): %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := fs.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot after O_TRUNC: %v", err)
	}
}

// TestSpoolReuseAcrossVolumes checks whether two volumes that share a spool
// directory overwrite each other's written bytes.
func TestSpoolReuseAcrossVolumes(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	spool := t.TempDir()

	first := openFS(t, s, vfs.Options{SpoolDir: spool})
	h1, err := first.Open(ctx, "a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open first: %v", err)
	}
	defer h1.Close()
	if _, err := h1.WriteAt([]byte("AAA"), 0); err != nil {
		t.Fatalf("first write: %v", err)
	}

	second := openFS(t, s, vfs.Options{SpoolDir: spool})
	h2, err := second.Open(ctx, "a.txt", os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open second: %v", err)
	}
	defer h2.Close()
	if _, err := h2.WriteAt([]byte("BBB"), 0); err != nil {
		t.Fatalf("second write: %v", err)
	}

	buf := make([]byte, 10)
	n, err := h1.ReadAt(buf, 0)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if got := string(buf[:n]); got != "AAA3456789" {
		t.Errorf("an already open handle reads %q after a second volume used the same spool, want %q", got, "AAA3456789")
	}

	// A handle opened after the second volume hydrated the same spool file is the
	// case a restarted process hits.
	got, err := readAll(t, first, "a.txt")
	if err != nil {
		t.Fatalf("fresh handle read: %v", err)
	}
	if got != "AAA3456789" {
		t.Errorf("a fresh handle reads %q after a second volume used the same spool, want %q", got, "AAA3456789")
	}
}

// TestRenameMatrix covers rename semantics an agent is likely to rely on.
func TestRenameMatrix(t *testing.T) {
	s := buildTree(t, map[string]string{
		"a.txt":          "A",
		"b.txt":          "B",
		"dir1/x.txt":     "X",
		"nonempty/y.txt": "Y",
	}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})

	if err := fs.Rename(ctx, "a.txt", "b.txt"); err != nil {
		t.Fatalf("replace file: %v", err)
	}
	if got, err := readAll(t, fs, "b.txt"); err != nil || got != "A" {
		t.Errorf("b.txt after replace = %q, %v", got, err)
	}
	if _, err := fs.Stat(ctx, "a.txt"); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("a.txt after rename: %v, want ErrNotFound", err)
	}
	if err := fs.Rename(ctx, "dir1", "dir1/sub"); !errors.Is(err, vfs.ErrUnsupported) {
		t.Errorf("rename into own subtree = %v, want ErrUnsupported", err)
	}
	if err := fs.Rename(ctx, "b.txt", "dir1"); !errors.Is(err, vfs.ErrIsDir) {
		t.Errorf("rename file onto directory = %v, want ErrIsDir", err)
	}
	if err := fs.Rename(ctx, "dir1", "nonempty"); !errors.Is(err, vfs.ErrNotEmpty) {
		t.Errorf("rename directory onto non-empty directory = %v, want ErrNotEmpty", err)
	}
	if err := fs.Rename(ctx, "b.txt", "missing/x"); !errors.Is(err, vfs.ErrNotFound) {
		t.Errorf("rename into missing directory = %v, want ErrNotFound", err)
	}
	if err := fs.Rename(ctx, "b.txt", "b.txt"); err != nil {
		t.Errorf("rename onto itself = %v", err)
	}
	if err := fs.Rename(ctx, "", "x"); !errors.Is(err, vfs.ErrUnsupported) {
		t.Errorf("rename root = %v, want ErrUnsupported", err)
	}
	if err := fs.Rename(ctx, "dir1", "moved"); err != nil {
		t.Fatalf("rename directory: %v", err)
	}
	if got, err := readAll(t, fs, "moved/x.txt"); err != nil || got != "X" {
		t.Errorf("moved/x.txt = %q, %v", got, err)
	}
}

// TestSymlinkBoundaries checks hop limits and traversal through links.
func TestSymlinkBoundaries(t *testing.T) {
	links := map[string]string{}
	// l0..l39 is a chain of exactly 40 links, the documented maximum.
	for i := 0; i < 39; i++ {
		links[fmt.Sprintf("l%d", i)] = fmt.Sprintf("l%d", i+1)
	}
	links["l39"] = "target.txt"
	// h0..h40 is a chain of 41 links and must be refused.
	for i := 0; i < 40; i++ {
		links[fmt.Sprintf("h%d", i)] = fmt.Sprintf("h%d", i+1)
	}
	links["h40"] = "target.txt"
	links["abs"] = "/etc/passwd"
	links["up"] = "../../outside"
	links["self"] = "."
	s := buildTree(t, map[string]string{"target.txt": "T"}, links)

	fs := openFS(t, s, vfs.Options{})
	if got, err := readAll(t, fs, "l0"); err != nil {
		t.Errorf("40-hop symlink chain: %v", err)
	} else if got != "T" {
		t.Errorf("40-hop chain = %q", got)
	}
	if _, err := fs.Stat(ctx, "h0"); !errors.Is(err, vfs.ErrSymlinkLoop) {
		t.Errorf("41-hop chain = %v, want ErrSymlinkLoop", err)
	}
	for _, path := range []string{"abs", "up", "self/../../x"} {
		if _, err := fs.Stat(ctx, path); !errors.Is(err, vfs.ErrPathEscapes) {
			t.Errorf("Stat(%q) = %v, want ErrPathEscapes", path, err)
		}
	}
}

// TestDiffRejectsLayoutMismatch compares snapshots written with different layouts.
func TestDiffRejectsLayoutMismatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	objects := store.NewMemory()
	snaps := store.NewMemorySnapshots()
	small, err := vfs.Build(ctx, snaps, objects, dir, vfs.BuildOptions{
		Layout: format.Layout{ChunkSize: 64, SmallFileMax: 16}, IgnoreMTime: true,
	})
	if err != nil {
		t.Fatalf("Build small: %v", err)
	}
	large, err := vfs.Build(ctx, snaps, objects, dir, vfs.BuildOptions{
		Layout: format.Layout{ChunkSize: 1 << 20, SmallFileMax: 64 << 10}, IgnoreMTime: true,
	})
	if err != nil {
		t.Fatalf("Build large: %v", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, err := vfs.Diff(ctx, snaps, cache, small.ID, large.ID); !errors.Is(err, vfs.ErrUnsupported) {
		t.Errorf("Diff across layouts = %v, want ErrUnsupported", err)
	}
}

// TestCacheQuotaEviction fills a small disk cache and checks the quota holds.
func TestCacheQuotaEviction(t *testing.T) {
	objects := store.NewMemory()
	for i := 0; i < 8; i++ {
		data := []byte(strings.Repeat(fmt.Sprintf("%d", i), 32<<10))
		if _, err := objects.Put(ctx, format.Sum(data), data); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	quota := int64(96 << 10)
	cache, err := store.OpenCache(store.CacheOptions{
		Source:         objects,
		MemoryBytes:    0,
		DiskDir:        t.TempDir(),
		DiskBytes:      quota,
		VerifyDiskRead: true,
	})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	for i := 0; i < 8; i++ {
		data := []byte(strings.Repeat(fmt.Sprintf("%d", i), 32<<10))
		got, _, err := cache.Get(ctx, format.Sum(data))
		if err != nil {
			t.Fatalf("Get %d: %v", i, err)
		}
		if string(got) != string(data) {
			t.Fatalf("Get %d returned wrong bytes", i)
		}
	}
	stats := cache.Stats()
	if stats.L2Bytes > quota {
		t.Errorf("L2 holds %d bytes, quota is %d", stats.L2Bytes, quota)
	}
	if stats.Evictions == 0 {
		t.Errorf("no evictions with %d bytes of objects and a %d byte quota", 8*32<<10, quota)
	}
}

// failingSource fails every fetch, so a cache hit is the only way a read can work.
type failingSource struct{ gets int }

func (f *failingSource) Get(context.Context, format.Digest) ([]byte, error) {
	f.gets++
	return nil, fmt.Errorf("%w: test source is offline", store.ErrNotFound)
}

// TestCrossProcessCacheReuse reopens a disk cache in a new process-like cache
// with an offline source and expects the objects to be served from disk.
func TestCrossProcessCacheReuse(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": strings.Repeat("x", 300)}, nil)
	disk := t.TempDir()
	cache1, err := store.OpenCache(store.CacheOptions{Source: s.objects, MemoryBytes: 0, DiskDir: disk, DiskBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache 1: %v", err)
	}
	fs1 := openFSWithCache(t, s, cache1, vfs.Options{})
	if _, err := readAll(t, fs1, "a.txt"); err != nil {
		t.Fatalf("first read: %v", err)
	}
	fs1.Close()
	cache1.Close()

	offline := &failingSource{}
	cache2, err := store.OpenCache(store.CacheOptions{Source: offline, MemoryBytes: 0, DiskDir: disk, DiskBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache 2: %v", err)
	}
	defer cache2.Close()
	fs2 := openFSWithCache(t, s, cache2, vfs.Options{})
	got, err := readAll(t, fs2, "a.txt")
	if err != nil {
		t.Fatalf("second read from cache with an offline source: %v", err)
	}
	if got != strings.Repeat("x", 300) {
		t.Fatalf("second read = %q", got)
	}
	if offline.gets != 0 {
		t.Errorf("second process fetched %d objects from the source", offline.gets)
	}
}

func openFSWithCache(t *testing.T, s *snap, cache *store.Cache, opts vfs.Options) *vfs.FS {
	t.Helper()
	opts.Snapshots = s.snaps
	opts.Objects = cache
	if opts.Writes == nil {
		opts.Writes = s.objects
	}
	opts.ID = s.id
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Unix(1700000000, 0).UTC() }
	}
	fs, err := vfs.Open(ctx, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { fs.Close() })
	return fs
}

// TestDiffMatrix checks added, removed, modified, and type-changed paths.
func TestDiffMatrix(t *testing.T) {
	baseDir := t.TempDir()
	for name, content := range map[string]string{
		"a.txt": "one", "b.txt": "two", "keep/c.txt": "three", "gone.txt": "gone", "x": "file",
	} {
		path := filepath.Join(baseDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	nextDir := t.TempDir()
	for name, content := range map[string]string{
		"a.txt": "one", "b.txt": "two-changed", "keep/c.txt": "three", "added.txt": "added", "x/y.txt": "nested",
	} {
		path := filepath.Join(nextDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	objects := store.NewMemory()
	snaps := store.NewMemorySnapshots()
	base, err := vfs.Build(ctx, snaps, objects, baseDir, vfs.BuildOptions{IgnoreMTime: true})
	if err != nil {
		t.Fatalf("Build base: %v", err)
	}
	next, err := vfs.Build(ctx, snaps, objects, nextDir, vfs.BuildOptions{IgnoreMTime: true})
	if err != nil {
		t.Fatalf("Build next: %v", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	diff, err := vfs.Diff(ctx, snaps, cache, base.ID, next.ID)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if got := strings.Join(diff.Added, ","); !strings.Contains(got, "added.txt") {
		t.Errorf("Added = %v, want added.txt", diff.Added)
	}
	if got := strings.Join(diff.Removed, ","); !strings.Contains(got, "gone.txt") {
		t.Errorf("Removed = %v, want gone.txt", diff.Removed)
	}
	if got := strings.Join(diff.Modified, ","); got != "b.txt" {
		t.Errorf("Modified = %v, want b.txt", diff.Modified)
	}
	if got := strings.Join(diff.TypeChanged, ","); !strings.Contains(got, "x") {
		t.Errorf("TypeChanged = %v, want x", diff.TypeChanged)
	}
	// Nothing else changed, and diff reads no content: the comparison is by digest.
	if diff.ModifiedBytes < 10 {
		t.Errorf("ModifiedBytes = %d, want at least the new size of b.txt", diff.ModifiedBytes)
	}
}

func TestReadOnlySnapshotRoundTrip(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "A", "d/b.txt": "B"}, nil)
	fs := openFS(t, s, vfs.Options{ReadOnly: true})
	if _, err := fs.Open(ctx, "a.txt", os.O_RDWR, 0o644); !errors.Is(err, vfs.ErrReadOnly) {
		t.Errorf("write open on a read-only volume = %v, want ErrReadOnly", err)
	}
	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot of a read-only volume: %v", err)
	}
	if result.ID != s.id {
		t.Errorf("re-snapshot ID = %s, want %s", result.ID, s.id)
	}
}

// TestVerifyCatchesTamperedChunk replaces a chunk's bytes with equal-length
// garbage and expects verification to fail.
func TestVerifyCatchesTamperedChunk(t *testing.T) {
	dir := t.TempDir()
	local, err := store.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	content := strings.Repeat("payload", 100)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	built, err := vfs.Build(ctx, local, local, dir, vfs.BuildOptions{IgnoreMTime: true})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: 0, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, err := vfs.Verify(ctx, local, cache, built.ID); err != nil {
		t.Fatalf("Verify of an intact snapshot: %v", err)
	}

	// Overwrite the only chunk with same-length garbage under its own name.
	chunkDigest := format.Sum([]byte(content))
	if err := os.WriteFile(local.Path(chunkDigest), []byte(strings.Repeat("Q", len(content))), 0o644); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	cache2, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: 0, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache 2: %v", err)
	}
	defer cache2.Close()
	if _, err := vfs.Verify(ctx, local, cache2, built.ID); !errors.Is(err, vfs.ErrChunkCorrupt) {
		t.Errorf("Verify of a tampered chunk = %v, want ErrChunkCorrupt", err)
	}
}

// TestConcurrentReadersWithWriter mixes readers and a truncating writer.
func TestConcurrentReadersWithWriter(t *testing.T) {
	content := strings.Repeat("0123456789", 5000)
	s := buildTree(t, map[string]string{"a.txt": content}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
			if err != nil {
				errs <- err
				return
			}
			defer h.Close()
			buf := make([]byte, 4096)
			for off := int64(0); off < int64(len(content)); off += 4096 {
				// Content may be torn while the writer replaces it; the point of
				// this case is the absence of errors and panics, and the race
				// detector builds on it.
				if _, err := h.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			h, err := fs.Open(ctx, "a.txt", os.O_RDWR|os.O_TRUNC, 0o644)
			if err != nil {
				errs <- err
				return
			}
			_, _ = h.WriteAt([]byte(content), 0)
			h.Close()
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent reader/writer: %v", err)
	}
}

// TestMetadataOpsFetchNoContent checks that Stat, ReadDir, and Open read no chunks.
func TestMetadataOpsFetchNoContent(t *testing.T) {
	s := buildTree(t, map[string]string{"d/a.txt": strings.Repeat("z", 512)}, nil)
	cache, err := store.OpenCache(store.CacheOptions{Source: s.objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	fs := openFSWithCache(t, s, cache, vfs.Options{})
	before := cache.Stats().FetchedBytes
	if _, err := fs.Stat(ctx, "d/a.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if _, err := fs.ReadDir(ctx, "d"); err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	h, err := fs.Open(ctx, "d/a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	h.Close()
	if after := cache.Stats().FetchedBytes; after != before {
		t.Errorf("metadata operations fetched %d bytes of content", after-before)
	}
}
