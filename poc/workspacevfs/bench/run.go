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

package bench

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Variant names the three comparison points.
type Variant string

// The variants the report compares.
const (
	// VariantFull restores the whole snapshot, then runs the trace against a
	// real directory.
	VariantFull Variant = "A"

	// VariantOnDemand serves the trace through the VFS with no policy.
	VariantOnDemand Variant = "B"

	// VariantAdaptive serves the trace through the VFS with the learned model.
	VariantAdaptive Variant = "C"
)

// RunOptions describes one session run.
type RunOptions struct {
	// Snapshots and Source are the store the session reads from.
	Snapshots  store.SnapshotStore
	Source     store.Source
	Writes     store.Store
	SnapshotID format.Digest

	// Trace is the access trace for this session.
	Trace TraceInfo

	Variant Variant
	Rep     int
	Label   string

	// WorkDir holds restores and spools.
	WorkDir string

	// CacheDir and StateDir persist across the sessions of one repetition.
	// VariantFull ignores them.
	CacheDir string
	StateDir string

	// CacheBytes and MemoryBytes bound the cache.
	CacheBytes  int64
	MemoryBytes int64

	// Policy tunes the adaptive variant.
	Policy access.Config

	// SessionID identifies the run in the journal.
	SessionID string
}

// SessionResult is one measured session.
type SessionResult struct {
	Variant       Variant        `json:"variant"`
	Workload      string         `json:"workload"`
	TraceKind     string         `json:"traceKind"`
	Session       int            `json:"session"`
	Rep           int            `json:"rep"`
	Metrics       access.Metrics `json:"metrics"`
	DiskPeakBytes int64          `json:"diskPeakBytes"`
	CacheBytes    int64          `json:"cacheBytes"`
	SpoolBytes    int64          `json:"spoolBytes"`
	RestoreMs     int64          `json:"restoreMs"`
	ReadErrors    int64          `json:"readErrors"`
	RestoreBytes  int64          `json:"restoreBytes"`
	TraceOps      int            `json:"traceOps"`
}

// RunSession executes one trace against one variant.
func RunSession(ctx context.Context, opts RunOptions) (SessionResult, error) {
	if opts.Snapshots == nil || opts.Source == nil {
		return SessionResult{}, errors.New("bench: snapshots and source are required")
	}
	ops, err := ReadTrace(opts.Trace.Path)
	if err != nil {
		return SessionResult{}, err
	}
	result := SessionResult{
		Variant:   opts.Variant,
		TraceKind: string(opts.Trace.Kind),
		Session:   opts.Trace.Session,
		Rep:       opts.Rep,
		TraceOps:  len(ops),
	}
	switch opts.Variant {
	case VariantFull:
		return runFull(ctx, opts, ops, result)
	case VariantOnDemand, VariantAdaptive:
		return runVFS(ctx, opts, ops, result)
	default:
		return result, fmt.Errorf("bench: unknown variant %q", opts.Variant)
	}
}

// runFull restores the snapshot and executes the trace against the restored
// directory. Its first-read latency includes the whole restore, because nothing
// is readable before the restore finishes.
func runFull(ctx context.Context, opts RunOptions, ops []Op, result SessionResult) (SessionResult, error) {
	start := time.Now()
	target := filepath.Join(opts.WorkDir, "restore")
	if err := os.RemoveAll(target); err != nil {
		return result, fmt.Errorf("clear restore target: %w", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: opts.Source, MemoryBytes: opts.MemoryBytes, VerifyDiskRead: true})
	if err != nil {
		return result, err
	}
	defer cache.Close()
	restore, err := vfs.Restore(ctx, opts.Snapshots, cache, opts.SnapshotID, vfs.RestoreOptions{Target: target})
	if err != nil {
		return result, err
	}
	result.RestoreMs = restore.Duration.Milliseconds()
	result.RestoreBytes = restore.Bytes

	var firstRead time.Duration
	var readErrors atomic.Int64
	open := make(map[string]*os.File)
	defer func() {
		for _, file := range open {
			file.Close()
		}
	}()
	var reads, requested int64
	for _, op := range ops {
		switch op.Op {
		case "read", "readat":
			file, ok := open[op.Path]
			if !ok {
				file, err = os.Open(filepath.Join(target, filepath.FromSlash(op.Path)))
				if err != nil {
					readErrors.Add(1)
					continue
				}
				open[op.Path] = file
			}
			buf := make([]byte, op.Length)
			n, readErr := file.ReadAt(buf, op.Offset)
			if readErr != nil && !errors.Is(readErr, os.ErrClosed) && !errors.Is(readErr, fs.ErrClosed) && n == 0 {
				readErrors.Add(1)
				continue
			}
			reads++
			requested += int64(n)
			if firstRead == 0 {
				firstRead = time.Since(start)
			}
		case "list":
			if _, err := os.ReadDir(filepath.Join(target, filepath.FromSlash(op.Path))); err != nil {
				readErrors.Add(1)
			}
		case "stat":
			if _, err := os.Stat(filepath.Join(target, filepath.FromSlash(op.Path))); err != nil {
				readErrors.Add(1)
			}
		}
	}
	total := time.Since(start)
	result.ReadErrors = readErrors.Load()
	result.Metrics = access.Metrics{
		SessionID:      opts.SessionID,
		SnapshotID:     string(opts.SnapshotID),
		Mode:           "full",
		Reads:          reads,
		BytesRequested: requested,
		BytesFetched:   restore.Bytes,
		FirstReadUs:    firstRead.Microseconds(),
		SessionMs:      total.Milliseconds(),
		ActiveMs:       total.Milliseconds(),
	}
	result.DiskPeakBytes = directorySize(target)
	result.CacheBytes = 0
	result.SpoolBytes = restore.Bytes
	return result, nil
}

// fsCore adapts the typed VFS lookup to the string hash the policy model
// stores. Everything else is the FS itself.
type fsCore struct {
	*vfs.FS
}

// Lookup returns the size and content hash of a path.
func (c fsCore) Lookup(path string) (int64, string, bool) {
	size, digest, ok := c.FS.Lookup(path)
	return size, digest.String(), ok
}

// observerSlot lets the FS be opened before the session exists: the session
// needs the FS as its core, and the FS needs an observer.
type observerSlot struct {
	mu    sync.RWMutex
	inner vfs.Observer
}

// Observe forwards to the session once it is attached.
func (s *observerSlot) Observe(ev vfs.Event) {
	s.mu.RLock()
	inner := s.inner
	s.mu.RUnlock()
	if inner != nil {
		inner.Observe(ev)
	}
}

// set attaches the session.
func (s *observerSlot) set(observer vfs.Observer) {
	s.mu.Lock()
	s.inner = observer
	s.mu.Unlock()
}

// runVFS serves the trace through the virtual file system.
func runVFS(ctx context.Context, opts RunOptions, ops []Op, result SessionResult) (SessionResult, error) {
	start := time.Now()
	cache, err := store.OpenCache(store.CacheOptions{
		Source:         opts.Source,
		MemoryBytes:    opts.MemoryBytes,
		DiskDir:        opts.CacheDir,
		DiskBytes:      opts.CacheBytes,
		VerifyDiskRead: true,
	})
	if err != nil {
		return result, err
	}
	defer cache.Close()
	spool := filepath.Join(opts.WorkDir, "spool")
	if err := os.MkdirAll(spool, 0o755); err != nil {
		return result, err
	}
	slot := &observerSlot{}
	volume, err := vfs.Open(ctx, vfs.Options{
		Snapshots: opts.Snapshots,
		Objects:   cache,
		Writes:    opts.Writes,
		ID:        opts.SnapshotID,
		SpoolDir:  spool,
		Observer:  slot,
	})
	if err != nil {
		return result, err
	}
	defer volume.Close()

	policyCfg := opts.Policy
	policyCfg.SessionID = opts.SessionID
	policyCfg.SnapshotID = string(opts.SnapshotID)
	session, err := access.Start(ctx, policyCfg, fsCore{volume})
	if err != nil {
		return result, err
	}
	slot.set(session)

	var readErrors atomic.Int64
	var peak atomic.Int64
	stopSampling := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			size := directorySize(opts.CacheDir) + directorySize(spool)
			if size > peak.Load() {
				peak.Store(size)
			}
			select {
			case <-stopSampling:
				return
			case <-ticker.C:
			}
		}
	}()

	open := make(map[string]*vfs.Handle)
	var reads, requested int64
	var firstRead time.Duration
	for _, op := range ops {
		switch op.Op {
		case "read", "readat":
			handle, ok := open[op.Path]
			if !ok {
				handle, err = volume.Open(ctx, op.Path, os.O_RDONLY, 0)
				if err != nil {
					readErrors.Add(1)
					continue
				}
				open[op.Path] = handle
			}
			buf := make([]byte, op.Length)
			n, readErr := handle.ReadAt(buf, op.Offset)
			if readErr != nil && n == 0 {
				readErrors.Add(1)
				continue
			}
			reads++
			requested += int64(n)
			if firstRead == 0 {
				firstRead = time.Since(start)
			}
		case "list":
			if _, err := volume.ReadDir(ctx, op.Path); err != nil {
				readErrors.Add(1)
			}
		case "stat":
			if _, err := volume.Stat(ctx, op.Path); err != nil {
				readErrors.Add(1)
			}
		}
	}
	for _, handle := range open {
		handle.Close()
	}
	close(stopSampling)
	<-sampled

	metrics, err := session.Close(ctx)
	if err != nil {
		return result, err
	}
	// BytesFetched is what the store actually served: metadata, read-path
	// chunks, and prefetch, deduplicated by the cache.
	metrics.BytesFetched = cache.Stats().FetchedBytes
	if firstRead > 0 && metrics.FirstReadUs == 0 {
		metrics.FirstReadUs = firstRead.Microseconds()
	}
	result.Metrics = metrics
	result.ReadErrors = readErrors.Load()
	result.DiskPeakBytes = peak.Load()
	if size := directorySize(opts.CacheDir) + directorySize(spool); size > result.DiskPeakBytes {
		result.DiskPeakBytes = size
	}
	result.CacheBytes = directorySize(opts.CacheDir)
	result.SpoolBytes = directorySize(spool)
	result.Metrics.DiskPeakBytes = result.DiskPeakBytes
	result.Metrics.SessionMs = time.Since(start).Milliseconds()
	return result, nil
}

// directorySize sums the sizes of the regular files below dir. A missing
// directory is zero, which is what an unused cache level means.
func directorySize(dir string) int64 {
	if dir == "" {
		return 0
	}
	var total int64
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return total
	}
	return total
}

// CountTree returns the number of files and bytes a directory holds, for
// reporting what a workload actually contains.
func CountTree(dir string) (files int, bytes int64) {
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		files++
		bytes += info.Size()
		return nil
	})
	return files, bytes
}

// VariantName returns a human readable label.
func VariantName(variant Variant) string {
	switch variant {
	case VariantFull:
		return "A full restore"
	case VariantOnDemand:
		return "B on-demand"
	case VariantAdaptive:
		return "C adaptive"
	default:
		return string(variant)
	}
}
