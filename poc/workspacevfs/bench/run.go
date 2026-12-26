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

	// VariantColdstart is the injection point for the cold-start heuristic: the
	// on-demand path with the heuristic on, and no model to start from.
	VariantColdstart Variant = "H"

	// VariantAuto chooses between a restore and on demand for every session.
	// It is only measured when the benchmark is started with --auto.
	VariantAuto Variant = "auto"

	// VariantPrewarm serves the trace on demand with one bounded prewarm before
	// the first operation. It is an experiment, not an auto decision: the
	// density gate may refuse the prewarm, and then the session is exactly the
	// on-demand path.
	VariantPrewarm Variant = "W"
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

	// WorkspaceID names the workspace the policy state belongs to. An empty ID
	// hashes to the same key for every run, which hides bleed between
	// workspaces in a state directory.
	WorkspaceID string

	// CacheBytes and MemoryBytes bound the cache.
	CacheBytes  int64
	MemoryBytes int64

	// TreePrefetch bounds the metadata-only child tree prefetch queue. Zero
	// disables it.
	TreePrefetch int

	// Policy tunes the adaptive variant.
	Policy access.Config

	// SessionID identifies the run in the journal.
	SessionID string

	// Auto carries the decision history across the sessions of one
	// repetition. A nil chooser starts a fresh one, which is what a single
	// standalone session means.
	Auto *AutoChooser

	// PrewarmTimeout overrides PrewarmTimeout. Tests use it to force the
	// timeout path without waiting eight seconds.
	PrewarmTimeout time.Duration

	// BundleTree loads directory metadata in bundles when the VFS opens. It is
	// ignored by the full-restore variant.
	BundleTree bool

	// BundleBytes caps one directory bundle. Zero means the VFS default.
	BundleBytes int64
}

// AutoResult records what the auto variant decided.
type AutoResult struct {
	Decision AutoDecision `json:"decision"`

	// SessionRatio is the read share this session actually asked for. The
	// chooser folds it into the next decision.
	SessionRatio float64 `json:"sessionRatio"`
}

// PrewarmResult records whether the density gate allowed a prewarm and how the
// bounded prefetch ended.
type PrewarmResult struct {
	Allowed bool       `json:"allowed"`
	Reason  string     `json:"reason,omitempty"`
	Warm    WarmResult `json:"warm"`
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
	DirLoads      int64          `json:"dirLoads"`
	StartMs       int64          `json:"startMs"`

	// Isolation records what the arm looked like before the session ran. A
	// group whose first session starts with a non-empty cache or spool, or with
	// cache hits already counted, is marked invalid instead of reported.
	CacheDir        string `json:"cacheDir"`
	SpoolDir        string `json:"spoolDir"`
	CacheStartBytes int64  `json:"cacheStartBytes"`
	SpoolStartBytes int64  `json:"spoolStartBytes"`
	IsolationOK     bool   `json:"isolationOK"`
	IsolationNote   string `json:"isolationNote"`
	Invalid         bool   `json:"invalid,omitempty"`

	// Auto is set only for VariantAuto.
	Auto *AutoResult `json:"auto,omitempty"`

	// Prewarm is set only for VariantPrewarm.
	Prewarm *PrewarmResult `json:"prewarm,omitempty"`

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
	case VariantOnDemand, VariantAdaptive, VariantColdstart:
		return runVFS(ctx, opts, ops, result, nil)
	case VariantPrewarm:
		return runPrewarm(ctx, opts, ops, result)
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
	result.IsolationOK = true
	result.IsolationNote = "full restore: reads the snapshot source; the arm's VFS cache and spool are unused"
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
	cacheStart := directorySize(opts.CacheDir)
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
	spoolStart := directorySize(spool)

	stats := cache.Stats()
	cold := stats.L1Hits == 0 && stats.L2Hits == 0
	result.CacheDir = opts.CacheDir
	result.SpoolDir = spool
	result.CacheStartBytes = cacheStart
	result.SpoolStartBytes = spoolStart
	result.IsolationOK = true
	switch {
	case opts.Trace.Session > 1:
		// Later sessions of one arm share the cache on purpose (T3 measures
		// reuse), so only the first session is a cold-start assertion.
		result.IsolationNote = "warm cache allowed: later session of the same arm"
	case cacheStart != 0:
		result.IsolationOK = false
		result.IsolationNote = fmt.Sprintf("cache directory was not empty: %d bytes", cacheStart)
	case spoolStart != 0:
		result.IsolationOK = false
		result.IsolationNote = fmt.Sprintf("spool directory was not empty: %d bytes", spoolStart)
	case !cold:
		result.IsolationOK = false
		result.IsolationNote = fmt.Sprintf("cache hits before the first operation: L1=%d L2=%d", stats.L1Hits, stats.L2Hits)
	default:
		result.IsolationNote = "cold: cache and spool empty, L1 and L2 hits zero"
	}

	slot := &observerSlot{}
	volume, err := vfs.Open(ctx, vfs.Options{
		Snapshots:    opts.Snapshots,
		Objects:      cache,
		Writes:       opts.Writes,
		ID:           opts.SnapshotID,
		SpoolDir:     spool,
		Observer:     slot,
		TreePrefetch: opts.TreePrefetch,
		BundleTree:   opts.BundleTree,
		BundleBytes:  opts.BundleBytes,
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
	// The policy needs the state directory: without it access.Start runs in
	// mode=off and folds nothing, so C and H would silently measure the
	// on-demand path twice.
	policyCfg.StateDir = opts.StateDir
	if opts.WorkspaceID != "" {
		policyCfg.WorkspaceID = opts.WorkspaceID
	}
	if policyCfg.CacheMaxBytes <= 0 {
		policyCfg.CacheMaxBytes = opts.CacheBytes
	}
	started := time.Now()
	session, err := access.Start(ctx, policyCfg, access.VFSCore{FS: volume})
	if err != nil {
		return result, err
	}
	result.StartMs = time.Since(started).Milliseconds()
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
	result.DirLoads = volume.DirLoads()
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
// then runs the trace either against a restored directory or through the VFS.
//
// The two paths do different work on purpose. A restores the snapshot, so its
// first read latency includes the restore. B serves the trace through the VFS.
// A prewarm is never used as A: a prefetch is cheaper than a restore and would
// make the comparison meaningless.
//
// Sessions that cannot use the model decide before it loads: a manifest above
// the restore ceiling, a workspace with no session history, and a manifest
// small enough that a restore always loses go straight to on demand.
func runAuto(ctx context.Context, opts RunOptions, ops []Op, result SessionResult) (SessionResult, error) {
	chooser := opts.Auto
	if chooser == nil {
		chooser = NewAutoChooser()
	}
	snapshot, err := opts.Snapshots.LoadSnapshot(ctx, opts.SnapshotID)
	if err != nil {
		return result, fmt.Errorf("auto: load manifest: %w", err)
	}
	stats := ManifestStats{
		Bytes: snapshot.Stats.Bytes,
		Files: snapshot.Stats.Files,
		Dirs:  snapshot.Stats.Dirs,
	}
	decision, short := shortCircuit(stats, chooser)
	if !short {
		decision = chooser.Choose(AutoInput{
			Stats:      stats,
			SnapshotID: string(opts.SnapshotID),
			CacheID:    opts.CacheDir,
		})
	}
	auto := &AutoResult{Decision: decision}
	result.Auto = auto

	var run SessionResult
	switch decision.Mode {
	case AutoRestore:
		run, err = runFull(ctx, opts, ops, result)
	default:
		run, err = runVFS(ctx, opts, ops, result, nil)
	}
	if err != nil {
		return run, err
	}
	run.Auto = auto
	if snapshot.Stats.Bytes > 0 {
		auto.SessionRatio = clampRatio(float64(run.Metrics.BytesRequested) / float64(snapshot.Stats.Bytes))
	}
	chooser.ObserveCache(opts.CacheDir, run.CacheBytes)
	chooser.Observe(auto.SessionRatio)
	return run, nil
}

// runPrewarm serves the trace on demand with one bounded prewarm before the
// first operation. The density gate decides whether the prewarm runs: a tree
// with too many files per byte pays more to walk than it saves, and the session
// then behaves exactly like the on-demand path.
func runPrewarm(ctx context.Context, opts RunOptions, ops []Op, result SessionResult) (SessionResult, error) {
	snapshot, err := opts.Snapshots.LoadSnapshot(ctx, opts.SnapshotID)
	if err != nil {
		return result, fmt.Errorf("prewarm: load manifest: %w", err)
	}
	allowed, reason := AllowPrewarm(ManifestStats{
		Bytes: snapshot.Stats.Bytes,
		Files: snapshot.Stats.Files,
		Dirs:  snapshot.Stats.Dirs,
	})
	prewarm := &PrewarmResult{Allowed: allowed, Reason: reason}
	result.Prewarm = prewarm

	run, err := runVFS(ctx, opts, ops, result, func(warmCtx context.Context, volume *vfs.FS) time.Duration {
		if !allowed {
			return 0
		}
		started := time.Now()
		timeout := opts.PrewarmTimeout
		if timeout <= 0 {
			timeout = PrewarmTimeout
		}
		prewarm.Warm = warmSnapshot(warmCtx, volume, opts.CacheBytes, timeout)
		return time.Since(started)
	})
	run.Prewarm = prewarm
	return run, err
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
func VariantName(variant Variant) string {
	switch variant {
	case VariantFull:
		return "A full restore"
	case VariantOnDemand:
		return "B on-demand"
	case VariantAdaptive:
		return "C adaptive"
	case VariantColdstart:
		return "H cold start"
	case VariantAuto:
		return "auto restore/on-demand"
	case VariantPrewarm:
		return "W prewarm"
	default:
		return string(variant)
	}
}
