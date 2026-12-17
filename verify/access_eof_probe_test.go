// Probe: how the access layer treats a short read that now carries io.EOF.
package blackbox

import (
	"os"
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

// runOneRead opens a session, performs one ReadAt with a buffer of bufSize and
// returns the recorded metrics plus the journal text.
func runOneRead(t *testing.T, bufSize int) (access.Metrics, string) {
	t.Helper()
	s := buildTree(t, map[string]string{"a.txt": "0123456789"}, nil)
	slot := &slot{}
	fs := openFS(t, s, vfs.Options{Observer: slot})
	state := t.TempDir()
	session, err := access.Start(ctx, access.Config{
		Mode:        access.ModeOff,
		StateDir:    state,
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

	metrics, err := session.Close(ctx)
	if err != nil {
		t.Fatalf("session.Close: %v", err)
	}
	journal := ""
	if path := session.JournalPath(); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			journal = string(data)
		}
	}
	return metrics, journal
}

// TestAccessTreatsEOFReadAsFailure compares an exact-size read with a read whose
// buffer runs past the end. Both return the same bytes; only the error differs.
func TestAccessTreatsEOFReadAsFailure(t *testing.T) {
	exact, exactJournal := runOneRead(t, 10)
	over, overJournal := runOneRead(t, 20)
	t.Logf("exact: reads=%d hits=%d firstReadUs=%d", exact.Reads, exact.Hits, exact.FirstReadUs)
	t.Logf("oversized: reads=%d hits=%d firstReadUs=%d", over.Reads, over.Hits, over.FirstReadUs)
	if strings.Contains(exactJournal, `"err"`) {
		t.Errorf("exact read journal recorded an error")
	}
	if !strings.Contains(overJournal, `"err":"EOF"`) {
		t.Errorf("oversized read journal did not record EOF: %s", overJournal)
	}
	if over.FirstReadUs == 0 || over.Hits == 0 {
		t.Errorf("a short read that returned 10 bytes is treated as a failed read: firstReadUs=%d hits=%d", over.FirstReadUs, over.Hits)
	}
}
