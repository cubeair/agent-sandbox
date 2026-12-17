// Second-round probes: behaviour changes introduced by commit 8dfc9bc.
package blackbox

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// mustCache returns a fresh cache over the snapshot's objects.
func mustCache(t *testing.T, s *snap) *store.Cache {
	t.Helper()
	cache, err := store.OpenCache(store.CacheOptions{Source: s.objects, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	t.Cleanup(func() { cache.Close() })
	return cache
}

// TestReadOnlyCreatePolicy records what O_CREATE does on a read-only volume.
func TestReadOnlyCreatePolicy(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "A"}, nil)
	fs := openFS(t, s, vfs.Options{ReadOnly: true})

	if _, err := fs.Open(ctx, "new.txt", os.O_RDONLY|os.O_CREATE, 0o644); !errors.Is(err, vfs.ErrReadOnly) {
		t.Errorf("O_RDONLY|O_CREATE on a missing path = %v, want ErrReadOnly", err)
	}
	// POSIX treats O_CREAT without O_EXCL on an existing file as an ordinary
	// open; this build refuses it. Recorded here as a deliberate narrowing.
	if _, err := fs.Open(ctx, "a.txt", os.O_RDONLY|os.O_CREATE, 0o644); err != nil {
		t.Logf("O_RDONLY|O_CREATE on an existing file = %v (POSIX would allow it)", err)
	} else {
		t.Logf("O_RDONLY|O_CREATE on an existing file = ok")
	}
	if _, err := os.Stat("new.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a read-only volume created new.txt in the process CWD")
	}
}

// TestEOFSemantics checks the io.ReaderAt contract end to end.
func TestEOFSemantics(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	fs := openFS(t, s, vfs.Options{})
	h, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	buf := make([]byte, 4)
	if n, err := h.ReadAt(buf, 0); n != 4 || err != nil {
		t.Errorf("exact read = (%d, %v), want (4, nil)", n, err)
	}
	if n, err := h.ReadAt(buf, 8); n != 2 || !errors.Is(err, io.EOF) {
		t.Errorf("short read = (%d, %v), want (2, io.EOF)", n, err)
	}
	if n, err := h.ReadAt(buf, 10); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("read at EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
	if n, err := h.ReadAt(buf, 99); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("read past EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
	if n, err := h.ReadAt(nil, 99); n != 0 || err != nil {
		t.Errorf("zero byte read past EOF = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := io.ReadFull(io.NewSectionReader(h, 8, 10), buf); n != 2 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("io.ReadFull past EOF = (%d, %v), want (2, ErrUnexpectedEOF)", n, err)
	}
	if _, err := io.Copy(io.Discard, io.NewSectionReader(h, 10, 100)); err != nil {
		t.Errorf("io.Copy from EOF = %v", err)
	}
	// Read at EOF must also report io.EOF, not loop.
	if _, err := h.Seek(10, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if n, err := h.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("Read at EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
}

// TestEmptyFileSnapshotRoundTrip snapshots a created empty file and reads it back
// from the new snapshot in a fresh volume.
func TestEmptyFileSnapshotRoundTrip(t *testing.T) {
	s := buildTree(t, map[string]string{"keep.txt": "keep"}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})

	if err := fs.Mkdir(ctx, "d", 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, p := range []string{"new.txt", "d/empty.txt"} {
		h, err := fs.Open(ctx, p, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			t.Fatalf("create %s: %v", p, err)
		}
		h.Close()
	}

	result, err := fs.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if _, err := vfs.Verify(ctx, s.snaps, mustCache(t, s), result.ID); err != nil {
		t.Fatalf("Verify of the new snapshot: %v", err)
	}
	next := &snap{objects: s.objects, snaps: s.snaps, id: result.ID}
	fs2 := openFS(t, next, vfs.Options{})
	for _, p := range []string{"new.txt", "d/empty.txt"} {
		attr, err := fs2.Stat(ctx, p)
		if err != nil || attr.Size != 0 || attr.Kind != vfs.KindFile {
			t.Errorf("%s after snapshot = %+v, %v", p, attr, err)
		}
		if got, err := readAll(t, fs2, p); err != nil || got != "" {
			t.Errorf("read %s = %q, %v", p, got, err)
		}
	}
}

// TestTruncateGrowThenSnapshot keeps the truncate-grow path working.
func TestTruncateGrowThenSnapshot(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "abc"}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})
	if err := fs.Truncate(ctx, "a.txt", 6); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	got, err := readAll(t, fs, "a.txt")
	if err != nil || got != "abc\x00\x00\x00" {
		t.Fatalf("grown file = %q, %v", got, err)
	}
	if _, err := fs.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
}

// TestCreateExclStillExists keeps O_EXCL semantics intact.
func TestCreateExclStillExists(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "A"}, nil)
	fs := openFS(t, s, vfs.Options{SpoolDir: t.TempDir()})
	if _, err := fs.Open(ctx, "a.txt", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644); !errors.Is(err, vfs.ErrExists) {
		t.Errorf("O_CREATE|O_EXCL on an existing file = %v, want ErrExists", err)
	}
	if _, err := os.Stat(filepath.Join("a.txt")); err == nil {
		t.Errorf("unexpected host file")
	}
}
