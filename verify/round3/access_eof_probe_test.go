// Probe for R2-1: how the access layer records a short read that carries io.EOF.
package blackbox

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

type slot struct {
	mu    sync.Mutex
	inner vfs.Observer
}

func (s *slot) Observe(ev vfs.Event) {
	s.mu.Lock()
	inner := s.inner
	s.mu.Unlock()
	if inner != nil {
		inner.Observe(ev)
	}
}

func (s *slot) set(o vfs.Observer) {
	s.mu.Lock()
	s.inner = o
	s.mu.Unlock()
}

type core struct{ *vfs.FS }

func (c core) Lookup(p string) (int64, string, bool) {
	size, digest, ok := c.FS.Lookup(p)
	return size, digest.String(), ok
}

// runOneRead performs one ReadAt with a buffer of bufSize and returns the metrics
// and the journal text.
func runOneRead(t *testing.T, bufSize int) (access.Metrics, string) {
	t.Helper()
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	slot := &slot{}
	fs := openFS(t, s, vfs.Options{Observer: slot})
	session, err := access.Start(ctx, access.Config{
		Mode:        access.ModeOff,
		StateDir:    t.TempDir(),
		WorkspaceID: "ws",
		SessionID:   "s1",
		SnapshotID:  string(s.id),
	}, core{fs})
	if err != nil {
		t.Fatalf("access.Start: %v", err)
	}
	slot.set(session)

	h, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	n, err := h.ReadAt(make([]byte, bufSize), 0)
	t.Logf("ReadAt(buf=%d) = (%d, %v)", bufSize, n, err)
	h.Close()

	path := session.JournalPath()
	metrics, err := session.Close(ctx)
	if err != nil {
		t.Fatalf("session.Close: %v", err)
	}
	journal := ""
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			journal = string(data)
			t.Logf("journal %s = %s", path, journal)
		}
	}
	return metrics, journal
}

// TestAccessEOFShortReadIsSuccess verifies that a short read carrying io.EOF
// counts as a successful read for timing, hits, and the journal.
func TestAccessEOFShortReadIsSuccess(t *testing.T) {
	exact, exactJournal := runOneRead(t, 10)
	over, overJournal := runOneRead(t, 20)
	t.Logf("exact: reads=%d hits=%d firstReadUs=%d requested=%d", exact.Reads, exact.Hits, exact.FirstReadUs, exact.BytesRequested)
	t.Logf("oversized: reads=%d hits=%d firstReadUs=%d requested=%d", over.Reads, over.Hits, over.FirstReadUs, over.BytesRequested)

	if exact.FirstReadUs == 0 {
		t.Errorf("exact read did not set firstReadUs")
	}
	if over.FirstReadUs == 0 {
		t.Errorf("short EOF read did not set firstReadUs (R2-1 not fixed for timing)")
	}
	if over.Reads != 1 || over.BytesRequested != 10 {
		t.Errorf("oversized read metrics = reads %d, requested %d, want 1/10 (the bytes returned)", over.Reads, over.BytesRequested)
	}
	if strings.Contains(exactJournal, `"err"`) || strings.Contains(overJournal, `"err"`) {
		t.Errorf("journal recorded an error for a read that returned bytes")
	}
	if !strings.Contains(overJournal, `"op":"readat"`) || !strings.Contains(overJournal, `"len":10`) {
		t.Errorf("short EOF read missing from the journal: %s", overJournal)
	}
	// The policy must have learned the path from the successful short read.
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	slot := &slot{}
	fs := openFS(t, s, vfs.Options{Observer: slot})
	state := t.TempDir()
	session, err := access.Start(ctx, access.Config{
		Mode: access.ModeDryRun, StateDir: state, WorkspaceID: "ws", SessionID: "s1", SnapshotID: string(s.id),
	}, core{fs})
	if err != nil {
		t.Fatalf("access.Start: %v", err)
	}
	slot.set(session)
	h, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, _ = h.ReadAt(make([]byte, 20), 0)
	h.Close()
	if _, err := session.Close(ctx); err != nil {
		t.Fatalf("session.Close: %v", err)
	}
	model := ""
	_ = filepath.WalkDir(state, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, "model.json") {
			if data, readErr := os.ReadFile(p); readErr == nil {
				model = string(data)
			}
		}
		return nil
	})
	if model == "" || !strings.Contains(model, "a.txt") {
		t.Errorf("the model did not learn a.txt from the short EOF read: %s", model)
	}
}

// TestAccessEOFShortReadCountsAsHit checks the hits branch: a warm cache serves
// the EOF short read with zero fetched bytes.
func TestAccessEOFShortReadCountsAsHit(t *testing.T) {
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	slot := &slot{}
	fs := openFS(t, s, vfs.Options{Observer: slot})
	session, err := access.Start(ctx, access.Config{
		Mode: access.ModeOff, StateDir: t.TempDir(), WorkspaceID: "ws", SessionID: "s1", SnapshotID: string(s.id),
	}, core{fs})
	if err != nil {
		t.Fatalf("access.Start: %v", err)
	}
	slot.set(session)
	h, err := fs.Open(ctx, "a.txt", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if n, err := h.ReadAt(make([]byte, 10), 0); n != 10 || err != nil {
		t.Fatalf("warm read = (%d, %v)", n, err)
	}
	n, readErr := h.ReadAt(make([]byte, 20), 0)
	h.Close()
	metrics, err := session.Close(ctx)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	t.Logf("second read = (%d, %v); reads=%d hits=%d firstReadUs=%d fetched=%d",
		n, readErr, metrics.Reads, metrics.Hits, metrics.FirstReadUs, metrics.BytesFetched)
	if n != 10 || !errors.Is(readErr, io.EOF) {
		t.Fatalf("warm EOF read = (%d, %v)", n, readErr)
	}
	if metrics.Hits != 1 {
		t.Errorf("EOF short read served from cache counted %d hits, want 1", metrics.Hits)
	}
	if metrics.FirstReadUs == 0 {
		t.Errorf("firstReadUs not set by EOF reads")
	}
}
