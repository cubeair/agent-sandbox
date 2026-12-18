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

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Variant names.
const (
	variantFull     = "A"
	variantOnDemand = "B"
	variantAdaptive = "C"
)

// procOptions describes one in-process session.
type procOptions struct {
	RunID       string
	Repo        string
	Commit      string
	SnapshotID  string
	StoreDir    string
	SourceDir   string
	Variant     string
	Class       string
	Rep         int
	Session     int
	Trace       TraceFile
	WorkDir     string
	CacheDir    string
	StateDir    string
	SpoolDir    string
	CacheBytes  int64
	MemoryBytes int64
	Concurrency int
	PolicyMode  access.Mode
	RunTask     bool
	Spec        RepoSpec
	// CPUProfilePath, when set, records a CPU profile of the open and replay
	// phases. Audit runs set it; the measured matrix does not.
	CPUProfilePath string
	// MemProfilePath, when set, writes a heap profile after the session. It
	// answers the allocation question that a CPU profile cannot.
	MemProfilePath string
	// SkipVerifyDiskRead turns off the L2 re-hash. The audit uses it to price
	// the checksum on cache hits; measured sessions keep verification on.
	SkipVerifyDiskRead bool
	// ReadOnly opens the volume without a write path.
	ReadOnly bool
}

// procView is one opened view plus what must be closed after the session.
type procView struct {
	view         view
	volume       *vfs.FS
	session      *access.Session
	cache        *store.Cache
	restoreMs    int64
	restoreBytes int64
	restoreDir   string
	cacheDir     string
	spoolDir     string
	close        func()
}

// runProcSession executes one trace in process. Variant A restores first;
// variants B and C serve the trace from the virtual file system.
func runProcSession(ctx context.Context, opts procOptions) (SessionResult, error) {
	result := SessionResult{
		RunID: opts.RunID, Repo: opts.Repo, Commit: opts.Commit, SnapshotID: opts.SnapshotID,
		Variant: opts.Variant, Mode: "proc", Class: opts.Class, Rep: opts.Rep, Session: opts.Session,
	}
	start := time.Now()
	if opts.CPUProfilePath != "" {
		file, err := os.Create(opts.CPUProfilePath)
		if err != nil {
			return result, err
		}
		if err := pprof.StartCPUProfile(file); err != nil {
			file.Close()
			return result, err
		}
		defer func() {
			pprof.StopCPUProfile()
			file.Close()
		}()
	}
	if opts.MemProfilePath != "" {
		defer func() {
			file, err := os.Create(opts.MemProfilePath)
			if err != nil {
				return
			}
			defer file.Close()
			_ = pprof.WriteHeapProfile(file)
		}()
	}
	opened, err := openProcView(ctx, opts)
	if err != nil {
		return result, err
	}
	defer opened.close()
	result.RestoreMs = opened.restoreMs
	result.RestoreBytes = opened.restoreBytes

	var sampler *peakSampler
	if opts.Variant != variantFull {
		sampler = startPeakSampler(opened.cache)
	}
	exec := newTraceExecutor(opts.Trace.Ops, opts.SourceDir, opened.view, start)
	exec.attach(opened.session, opened.cache)
	if err := exec.run(ctx); err != nil {
		return result, err
	}
	result.Ops = int64(len(opts.Trace.Ops))
	result.Reads = exec.reads
	result.Writes = exec.writes
	result.BytesRequested = exec.bytesRequested
	result.ReadErrors = exec.readErrors
	result.Mismatches = exec.mismatches
	result.FirstReadUs = exec.firstReadUs
	result.ReadP50Us = percentile(exec.latencies, 0.50)
	result.ReadP90Us = percentile(exec.latencies, 0.90)
	result.ReadP99Us = percentile(exec.latencies, 0.99)
	result.ReadMaxUs = percentile(exec.latencies, 1)
	result.SessionMs = time.Since(start).Milliseconds()
	// The volume decodes a directory the first time a session lists it, so this
	// counter shows how much metadata the trace really needed.
	if opts.Variant != variantFull {
		result.DirLoads = opened.volume.DirLoads()
	}

	if opts.Variant == variantFull {
		result.DiskPeakBytes = dirSize(opened.restoreDir)
		result.SpoolBytes = result.DiskPeakBytes
		result.JournalSource = "none"
		result.Notes = "no cache layer; hit ratio and fetched bytes are the whole snapshot"
		result.BytesFetched = result.RestoreBytes
	} else {
		result.DiskPeakBytes = sampler.finish()
		closeStart := time.Now()
		metrics, err := exec.session.Close(ctx)
		result.FoldMs = time.Since(closeStart).Milliseconds()
		if err != nil {
			return result, err
		}
		result.Hits = metrics.Hits
		result.HitRatio = metrics.HitRatio
		result.PrefetchFiles = metrics.PrefetchFiles
		result.PrefetchBytes = metrics.PrefetchBytes
		result.PrefetchWasted = metrics.PrefetchWasted
		result.PrefetchDropped = metrics.PrefetchDropped
		result.PlanFiles = metrics.PlanFiles
		result.ModelSessions = metrics.ModelSessions
		result.BytesFetched = opened.cache.Stats().FetchedBytes
		stats := opened.cache.Stats()
		result.FetchedObjects = stats.FetchedObjects
		result.L1Hits = stats.L1Hits
		result.L2Hits = stats.L2Hits
		result.CacheMisses = stats.Misses
		result.CacheBytes = stats.L2Bytes
		result.SpoolBytes = dirSize(opened.spoolDir)
		if peak := result.DiskPeakBytes + result.SpoolBytes; peak > result.DiskPeakBytes {
			result.DiskPeakBytes = peak
		}
		sessionID := fmt.Sprintf("%s-%s-%s-r%d-s%d", opts.RunID, opts.Variant, opts.Class, opts.Rep, opts.Session)
		if size, ok := journalBytesFor(opts.StateDir, sessionID); ok {
			result.JournalBytes, result.JournalSource = size, "measured"
		} else if opts.Variant == variantOnDemand {
			// ModeOff runs no policy and writes no journal by design, so B has
			// nothing to measure rather than a missing measurement.
			result.JournalSource = "none-mode-off"
		} else {
			result.JournalSource = "missing"
		}
		result.DiskFootprintBytes = result.DiskPeakBytes + result.JournalBytes
	}
	if opts.Variant == variantFull {
		result.DiskFootprintBytes = result.DiskPeakBytes
	}
	if opts.RunTask {
		target := opened.restoreDir
		if target == "" {
			result.TaskResult = "not-run-inprocess"
			result.TaskDetail = "the in-process view has no POSIX path the go tool could read"
		} else {
			taskStart := time.Now()
			task := runTask(ctx, target, opts.Spec)
			result.TaskMs = time.Since(taskStart).Milliseconds()
			result.TaskResult = task.result
			result.TaskDetail = tail(task.detail, 600)
		}
	}
	return result, nil
}

// openProcView prepares the view a variant reads.
func openProcView(ctx context.Context, opts procOptions) (*procView, error) {
	local, err := store.OpenLocal(opts.StoreDir)
	if err != nil {
		return nil, err
	}
	snapshotID := format.Digest(opts.SnapshotID)
	if opts.Variant == variantFull {
		target := filepath.Join(opts.WorkDir, "restore")
		if err := os.RemoveAll(target); err != nil {
			return nil, err
		}
		cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: opts.MemoryBytes, VerifyDiskRead: true})
		if err != nil {
			return nil, err
		}
		restore, err := vfs.Restore(ctx, local, cache, snapshotID, vfs.RestoreOptions{Target: target})
		if err != nil {
			cache.Close()
			return nil, err
		}
		return &procView{
			view: newOSView(target), restoreMs: restore.Duration.Milliseconds(), restoreBytes: restore.Bytes,
			restoreDir: target, close: func() { cache.Close() },
		}, nil
	}
	return openPolicyView(ctx, opts, local, snapshotID)
}

// openPolicyView opens the virtual file system, the cache, and the policy
// session. Variant B runs the policy in ModeOff; variant C runs it in ModeAuto.
func openPolicyView(ctx context.Context, opts procOptions, local *store.Local, snapshotID format.Digest) (*procView, error) {
	if err := os.MkdirAll(opts.CacheDir, 0o755); err != nil {
		return nil, err
	}
	cache, err := store.OpenCache(store.CacheOptions{
		Source: local, MemoryBytes: opts.MemoryBytes, DiskDir: opts.CacheDir,
		DiskBytes: opts.CacheBytes, VerifyDiskRead: !opts.SkipVerifyDiskRead,
	})
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.SpoolDir, 0o755); err != nil {
		cache.Close()
		return nil, err
	}
	slot := &observerSlot{}
	volume, err := vfs.Open(ctx, vfs.Options{
		Snapshots: local, Objects: cache, Writes: local, ID: snapshotID, SpoolDir: opts.SpoolDir, Observer: slot,
		ReadOnly: opts.ReadOnly,
	})
	if err != nil {
		cache.Close()
		return nil, err
	}
	policy := access.Config{
		Mode:                 opts.PolicyMode,
		StateDir:             opts.StateDir,
		WorkspaceID:          opts.SnapshotID,
		SessionID:            fmt.Sprintf("%s-%s-%s-r%d-s%d", opts.RunID, opts.Variant, opts.Class, opts.Rep, opts.Session),
		BudgetBytes:          opts.CacheBytes / 4,
		CacheMaxBytes:        opts.CacheBytes,
		MaxFiles:             512,
		Concurrency:          opts.Concurrency,
	}
	session, err := access.Start(ctx, policy, policyCore{FS: volume})
	if err != nil {
		volume.Close()
		cache.Close()
		return nil, err
	}
	slot.set(session)
	return &procView{
		view: newVFSView(volume), volume: volume, session: session, cache: cache,
		cacheDir: opts.CacheDir, spoolDir: opts.SpoolDir,
		close: func() { volume.Close(); cache.Close() },
	}, nil
}

// observerSlot lets the volume be opened before the session exists: the
// session needs the volume as its core, and the volume needs an observer.
type observerSlot struct {
	mu    sync.RWMutex
	inner vfs.Observer
}

// Observe forwards to the session once it is attached, and to the active path
// tap so the runner can report which files a session actually read.
func (s *observerSlot) Observe(ev vfs.Event) {
	if tap := activeTap; tap != nil {
		tap.Observe(ev)
	}
	s.mu.RLock()
	inner := s.inner
	s.mu.RUnlock()
	if inner != nil {
		inner.Observe(ev)
	}
}

// activeTap, when set, receives every volume event of the running session. The
// agent benchmark sets it before the session and reads it afterwards to build
// the variant H shadow report.
var activeTap *pathTap

// pathTap collects the files a session read and how many bytes each read
// requested.
type pathTap struct {
	mu    sync.Mutex
	files map[string]int64
	order []string
}

// newPathTap returns an empty tap.
func newPathTap() *pathTap {
	return &pathTap{files: make(map[string]int64)}
}

// Observe records read paths.
func (t *pathTap) Observe(ev vfs.Event) {
	if ev.Op != vfs.OpReadAt && ev.Op != vfs.OpRead {
		return
	}
	if ev.Path == "" || ev.Length <= 0 {
		return
	}
	t.mu.Lock()
	if _, seen := t.files[ev.Path]; !seen {
		t.order = append(t.order, ev.Path)
	}
	t.files[ev.Path] += ev.Length
	t.mu.Unlock()
}

// snapshot returns the read paths in first-read order.
func (t *pathTap) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, len(t.order))
	copy(out, t.order)
	return out
}

// set attaches the session.
func (s *observerSlot) set(observer vfs.Observer) {
	s.mu.Lock()
	s.inner = observer
	s.mu.Unlock()
}

// policyCore adapts the typed lookup to the policy's string digest.
type policyCore struct{ *vfs.FS }

// Lookup returns size and digest as a string.
func (c policyCore) Lookup(path string) (int64, string, bool) {
	size, digest, ok := c.FS.Lookup(path)
	return size, digest.String(), ok
}

// peakSampler records the maximum cache footprint while a session runs. It
// reads the cache counters rather than walking the cache directory: a 100 ms
// walk over tens of thousands of object files was itself a top CPU consumer and
// distorted both the timings and the profiles.
type peakSampler struct {
	cache *store.Cache
	peak  atomic.Int64
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

// startPeakSampler samples the cache every 100 ms until finish is called.
func startPeakSampler(cache *store.Cache) *peakSampler {
	sampler := &peakSampler{cache: cache, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(sampler.done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			sampler.sample()
			select {
			case <-sampler.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return sampler
}

// sample updates the peak from the cache's own byte accounting. L2Bytes is the
// on-disk footprint; L1 holds the same objects in memory, so adding the two
// would count every fetched byte twice.
func (p *peakSampler) sample() {
	if p.cache == nil {
		return
	}
	stats := p.cache.Stats()
	if stats.L2Bytes > p.peak.Load() {
		p.peak.Store(stats.L2Bytes)
	}
}

// finish stops sampling and returns the peak including a final sample.
func (p *peakSampler) finish() int64 {
	p.once.Do(func() { close(p.stop) })
	<-p.done
	p.sample()
	return p.peak.Load()
}

// traceExecutor replays a trace against a view and records what it cost.
type traceExecutor struct {
	ops     []Op
	source  string
	view    view
	start   time.Time
	session *access.Session
	cache   *store.Cache

	reads          int64
	writes         int64
	readErrors     int64
	mismatches     int64
	bytesRequested int64
	firstReadUs    int64
	latencies      []int64

	checks    int
	written   map[string]bool
	sourceBuf map[string][]byte
	payloads  map[string][]byte
	// onOp, when set, observes each replayed operation. It is only used when
	// debugging a stalled FUSE session.
	onOp func(index int, op Op, elapsed time.Duration)
	// onBegin runs before each operation so a stalled operation can be named.
	onBegin func(index int, op Op)
}

// newTraceExecutor prepares a replay. start is the session start, so the first
// read includes any restore or mount setup that preceded it.
func newTraceExecutor(ops []Op, source string, v view, start time.Time) *traceExecutor {
	return &traceExecutor{
		ops: ops, source: source, view: v, start: start,
		written: make(map[string]bool), sourceBuf: make(map[string][]byte), payloads: make(map[string][]byte),
	}
}

// attach adds the adaptive session and cache so the caller can close them and
// report what they measured.
func (e *traceExecutor) attach(session *access.Session, cache *store.Cache) {
	e.session = session
	e.cache = cache
}

// run replays every operation in order.
func (e *traceExecutor) run(ctx context.Context) error {
	for index, op := range e.ops {
		if e.onBegin != nil {
			e.onBegin(index, op)
		}
		began := time.Now()
		switch op.Op {
		case "list":
			if _, err := e.view.List(ctx, op.Path); err != nil {
				return fmt.Errorf("list %q: %w", op.Path, err)
			}
		case "stat":
			if _, err := e.view.Stat(ctx, op.Path); err != nil {
				return fmt.Errorf("stat %q: %w", op.Path, err)
			}
		case "readat":
			began := time.Now()
			data, err := e.view.ReadAt(ctx, op.Path, op.Offset, op.Length)
			elapsed := time.Since(began)
			if err != nil {
				e.readErrors++
				return fmt.Errorf("read %q at %d: %w", op.Path, op.Offset, err)
			}
			e.reads++
			e.bytesRequested += int64(len(data))
			e.latencies = append(e.latencies, elapsed.Microseconds())
			if e.firstReadUs == 0 && len(data) > 0 {
				e.firstReadUs = time.Since(e.start).Microseconds()
			}
			if err := e.checkRead(op, data); err != nil {
				e.mismatches++
			}
		case "writeat":
			payload := []byte(op.Data)
			if err := e.view.WriteAt(ctx, op.Path, op.Offset, payload); err != nil {
				return fmt.Errorf("write %q at %d: %w", op.Path, op.Offset, err)
			}
			e.writes++
			e.written[op.Path] = true
			e.payloads[op.Path] = payload
		default:
			return fmt.Errorf("unknown trace op %q", op.Op)
		}
		if e.onOp != nil {
			e.onOp(index, op, time.Since(began))
		}
	}
	return nil
}

// checkRead compares the first reads of each file with the source workspace and
// checks that a read after an edit returns the bytes the trace wrote.
func (e *traceExecutor) checkRead(op Op, got []byte) error {
	if op.Note == "verify-edit" {
		payload := e.payloads[op.Path]
		if len(payload) == 0 {
			return nil
		}
		if !bytes.Contains(got, payload) {
			return fmt.Errorf("edit to %s not visible", op.Path)
		}
		return nil
	}
	if e.written[op.Path] || e.checks >= 32 || len(got) == 0 {
		return nil
	}
	content, ok := e.sourceBuf[op.Path]
	if !ok {
		data, err := os.ReadFile(filepath.Join(e.source, filepath.FromSlash(op.Path)))
		if err != nil {
			return err
		}
		content = data
		e.sourceBuf[op.Path] = data
	}
	end := op.Offset + int64(len(got))
	if op.Offset >= int64(len(content)) || end > int64(len(content)) {
		return fmt.Errorf("read %s [%d,%d) is outside the source file", op.Path, op.Offset, end)
	}
	if !bytes.Equal(got, content[op.Offset:end]) {
		return fmt.Errorf("read %s [%d,%d) differs from the source", op.Path, op.Offset, end)
	}
	e.checks++
	return nil
}
