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

package access

import (
	"context"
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

// vfsCore adapts a volume to Core.
type vfsCore struct {
	*vfs.FS
}

// Lookup returns the size and content hash of a path.
func (c vfsCore) Lookup(path string) (int64, string, bool) {
	size, digest, ok := c.FS.Lookup(path)
	return size, digest.String(), ok
}

// slot defers observer attachment until the session exists.
type slot struct {
	mu    sync.RWMutex
	inner vfs.Observer
}

// Observe forwards to the session.
func (s *slot) Observe(ev vfs.Event) {
	s.mu.RLock()
	inner := s.inner
	s.mu.RUnlock()
	if inner != nil {
		inner.Observe(ev)
	}
}

// set attaches the session.
func (s *slot) set(observer vfs.Observer) {
	s.mu.Lock()
	s.inner = observer
	s.mu.Unlock()
}

// harness is one volume with its cache.
type harness struct {
	volume *vfs.FS
	cache  *store.Cache
}

// openHarness opens a volume over the fixture snapshot.
func openHarness(t *testing.T, local *store.Local, id format.Digest, observer vfs.Observer, cacheDir string) *harness {
	t.Helper()
	cache, err := store.OpenCache(store.CacheOptions{
		Source:         local,
		MemoryBytes:    1 << 20,
		DiskDir:        cacheDir,
		DiskBytes:      1 << 20,
		VerifyDiskRead: true,
	})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	volume, err := vfs.Open(context.Background(), vfs.Options{
		Snapshots: local,
		Objects:   cache,
		Writes:    local,
		ID:        id,
		SpoolDir:  t.TempDir(),
		Observer:  observer,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		volume.Close()
		cache.Close()
	})
	return &harness{volume: volume, cache: cache}
}

// readFile reads a whole file and returns how many bytes came from the store.
func readFile(t *testing.T, volume *vfs.FS, path string) string {
	t.Helper()
	handle, err := volume.Open(context.Background(), path, os.O_RDONLY, 0)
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

// TestPolicyDrivesRealVolume checks the whole path: a first session learns,
// the second prefetches from the model, and its read is served from the cache.
func TestPolicyDrivesRealVolume(t *testing.T) {
	source := t.TempDir()
	writeFile := func(rel, content string) {
		path := filepath.Join(source, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	large := strings.Repeat("abcdefgh", 1024) // 8 KiB
	writeFile("hot.txt", large)
	// A tenth of the snapshot bounds the prefetch budget, so the fixture needs
	// more than the hot file to leave room for it.
	writeFile("cold.txt", strings.Repeat("x", 100<<10))
	local, err := store.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	build, err := vfs.Build(context.Background(), local, local, source, vfs.BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	stateDir := t.TempDir()

	// Session 1 learns that hot.txt is read.
	slot1 := &slot{}
	firstHarness := openHarness(t, local, build.ID, slot1, filepath.Join(t.TempDir(), "cache"))
	first, err := Start(context.Background(), Config{
		Mode:        ModeAuto,
		StateDir:    stateDir,
		WorkspaceID: "ws",
		SessionID:   "learn-1",
		SnapshotID:  string(build.ID),
		MinScore:    1.0,
	}, vfsCore{firstHarness.volume})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	slot1.set(first)
	content := readFile(t, firstHarness.volume, "hot.txt")
	if content != large {
		t.Fatal("the learning read returned the wrong content")
	}
	if _, err := first.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if first.modelSessions != 1 {
		t.Fatalf("model sessions = %d", first.modelSessions)
	}

	// Session 2 plans from that model. The prefetch runs at Start.
	slot2 := &slot{}
	secondHarness := openHarness(t, local, build.ID, slot2, filepath.Join(t.TempDir(), "cache"))
	second, err := Start(context.Background(), Config{
		Mode:        ModeAuto,
		StateDir:    stateDir,
		WorkspaceID: "ws",
		SessionID:   "test-2",
		SnapshotID:  string(build.ID),
		MinScore:    1.0,
	}, vfsCore{secondHarness.volume})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	slot2.set(second)
	deadline := time.Now().Add(2 * time.Second)
	for second.PrefetchStats().Files == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if second.plan.Files != 1 {
		t.Fatalf("plan = %+v", second.plan)
	}
	content = readFile(t, secondHarness.volume, "hot.txt")
	if content != large {
		t.Fatal("content mismatch")
	}
	metrics, err := second.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.PrefetchFiles != 1 || metrics.PrefetchBytes != int64(len(large)) {
		t.Fatalf("prefetch = %+v", metrics)
	}
	if metrics.Hits != 1 || metrics.BytesFetched != 0 {
		t.Fatalf("the prefetched read was not a cache hit: %+v", metrics)
	}
	if metrics.ModelSessions != 2 {
		t.Fatalf("model sessions = %d", metrics.ModelSessions)
	}
}
