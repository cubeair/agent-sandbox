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
	"path"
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

	// VariantAuto chooses between a bounded warm and on demand for every
	// session. It is only measured when the benchmark is started with --auto.
	VariantAuto Variant = "auto"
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

	// Auto carries the decision history across the sessions of one
	// repetition. A nil chooser starts a fresh one, which is what a single
	// standalone session means.
	Auto *AutoChooser

	// AutoWarmTimeout overrides AutoWarmTimeout. Tests use it to force the
	// timeout path without waiting eight seconds.
	AutoWarmTimeout time.Duration

	// BundleTree loads directory metadata in bundles when the VFS opens. It is
	// ignored by the full-restore variant.
	BundleTree bool
}

// AutoResult records what the auto variant decided and how the warm ended.
type AutoResult struct {
	Decision AutoDecision `json:"decision"`

	// SessionRatio is the read share this session actually asked for. The
	// chooser folds it into the next decision.
	SessionRatio float64 `json:"sessionRatio"`

	// Warm describes the bounded prefetch that precedes an A session.
	Warm WarmResult `json:"warm"`
}

// WarmResult describes one bounded warm attempt.
type WarmResult struct {
	Attempted bool   `json:"attempted"`
	Files     int    `json:"files"`
	Bytes     int64  `json:"bytes"`
	Ms        int64  `json:"ms"`
	Complete  bool   `json:"complete"`
	Budget    bool   `json:"budgetHit"`
	Fallback  string `json:"fallback,omitempty"`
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

	// Auto is set only for VariantAuto.
	Auto *AutoResult `json:"auto,omitempty"`

	// Bundle is what the metadata loader requested when BundleTree was on.
	Bundle vfs.BundleStats `json:"bundle"`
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
		return runVFS(ctx, opts, ops, result, nil)
	case VariantAuto:
		return runAuto(ctx, opts, ops, result)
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

// runVFS serves the trace through the virtual file system. warm, when set, runs
// after the volume is open and before the first trace operation; it is how the
// auto variant spends its warm budget. The returned duration is added to the
// first-read latency, because that wait is visible to the caller.
func runVFS(ctx context.Context, opts RunOptions, ops []Op, result SessionResult, warm func(context.Context, *vfs.FS) time.Duration) (SessionResult, error) {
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
		Snapshots:   opts.Snapshots,
		Objects:     cache,
		Writes:      opts.Writes,
		ID:          opts.SnapshotID,
		SpoolDir:    spool,
		Observer:    slot,
		BundleTree:  opts.BundleTree,
		BundleBytes: 0,
	})
	if err != nil {
		return result, err
	}
	defer volume.Close()
	result.Bundle = volume.BundleStats()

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

	// Warming runs before the session starts so the sampler already sees the
	// bytes it pulls. A warm failure is not a session failure: the trace reads
	// through the same VFS and simply fetches what is still missing.
	var warmTime time.Duration
	if warm != nil {
		warmTime = warm(ctx, volume)
	}

	policyCfg := opts.Policy
	policyCfg.SessionID = opts.SessionID
	policyCfg.SnapshotID = string(opts.SnapshotID)
	session, err := access.Start(ctx, policyCfg, fsCore{volume})
	if err != nil {
		return result, err
	}
	slot.set(session)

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
	if warmTime > 0 && metrics.FirstReadUs > 0 {
		// The caller waits for the warm before its read starts.
		metrics.FirstReadUs += warmTime.Microseconds()
	}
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

// runAuto picks a path from the manifest statistics and the session history,
// then runs the trace through the same VFS either way.
//
// A warm is a bounded prefetch before the first trace operation. Whether it
// finishes, hits its byte budget, times out, or fails, the trace reads through
// the VFS: a warm can only turn a future fetch into a cache hit, so content is
// byte-identical to the on-demand path and a failed warm never fails the
// session.
func runAuto(ctx context.Context, opts RunOptions, ops []Op, result SessionResult) (SessionResult, error) {
	chooser := opts.Auto
	if chooser == nil {
		chooser = NewAutoChooser()
	}
	snapshot, err := opts.Snapshots.LoadSnapshot(ctx, opts.SnapshotID)
	if err != nil {
		return result, fmt.Errorf("auto: load manifest: %w", err)
	}
	decision := chooser.Choose(AutoInput{
		Stats: ManifestStats{
			Bytes: snapshot.Stats.Bytes,
			Files: snapshot.Stats.Files,
			Dirs:  snapshot.Stats.Dirs,
		},
		SnapshotID: string(opts.SnapshotID),
		CacheID:    opts.CacheDir,
	})
	auto := &AutoResult{Decision: decision}
	result.Auto = auto

	var warm WarmResult
	run, err := runVFS(ctx, opts, ops, result, func(warmCtx context.Context, volume *vfs.FS) time.Duration {
		if decision.Mode != AutoWarm {
			return 0
		}
		started := time.Now()
		timeout := opts.AutoWarmTimeout
		if timeout <= 0 {
			timeout = AutoWarmTimeout
		}
		warm = warmSnapshot(warmCtx, volume, opts.CacheBytes, timeout)
		return time.Since(started)
	})
	auto.Warm = warm
	if err != nil {
		return run, err
	}
	if snapshot.Stats.Bytes > 0 {
		auto.SessionRatio = clampRatio(float64(run.Metrics.BytesRequested) / float64(snapshot.Stats.Bytes))
	}
	chooser.ObserveCache(opts.CacheDir, run.CacheBytes)
	chooser.Observe(auto.SessionRatio)
	return run, nil
}

// warmSnapshot walks the tree and prefetches files until the byte budget or the
// deadline is reached. Metadata is already in memory, so the walk itself reads
// no content; only Prefetch touches the store.
func warmSnapshot(ctx context.Context, volume *vfs.FS, budget int64, timeout time.Duration) WarmResult {
	started := time.Now()
	out := WarmResult{Attempted: true}
	if budget <= 0 {
		budget = volume.TotalBytes()
	}
	warmCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var walk func(dir string) error
	walk = func(dir string) error {
		if err := warmCtx.Err(); err != nil {
			return err
		}
		entries, err := volume.ReadDir(warmCtx, dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := warmCtx.Err(); err != nil {
				return err
			}
			if entry.Attr.Kind != vfs.KindDir && entry.Attr.Kind != vfs.KindFile {
				continue
			}
			child := path.Join(dir, entry.Name)
			if entry.Attr.Kind == vfs.KindDir {
				if err := walk(child); err != nil {
					return err
				}
				continue
			}
			if entry.Attr.Size > budget-out.Bytes {
				out.Budget = true
				continue
			}
			if err := volume.Prefetch(warmCtx, child); err != nil {
				return err
			}
			out.Files++
			out.Bytes += entry.Attr.Size
		}
		return nil
	}
	err := walk("")
	out.Ms = time.Since(started).Milliseconds()
	if err == nil {
		out.Complete = true
		return out
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		out.Fallback = "timeout"
	case errors.Is(err, context.Canceled):
		out.Fallback = "canceled"
	default:
		out.Fallback = err.Error()
	}
	return out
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
	case VariantAuto:
		return "auto A/B"
	default:
		return string(variant)
	}
}
