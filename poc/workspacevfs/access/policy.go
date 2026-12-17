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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Mode selects what the policy is allowed to do.
type Mode string

// Modes a session can run in.
const (
	// ModeOff records nothing and prefetches nothing. It is the default, and
	// its behaviour is identical to running without this package: a session
	// that folds no model has no reason to pay for a journal.
	ModeOff Mode = "off"

	// ModeDryRun builds a prefetch plan and reports it without fetching.
	ModeDryRun Mode = "dry-run"

	// ModeAuto prefetches what the model predicts and protects it from
	// eviction.
	ModeAuto Mode = "auto"
)

// Core is the part of the virtual file system the policy may use. It is an
// interface so a test can drive the policy without a real snapshot, and so the
// policy cannot reach into the VFS and change read semantics.
type Core interface {
	// Lookup reports a file's size and content hash without reading it.
	Lookup(path string) (size int64, hash string, ok bool)

	// TotalBytes is the logical size of the snapshot, used to bound the
	// prefetch budget.
	TotalBytes() int64

	// Prefetch reads a whole file into the cache and discards it.
	Prefetch(ctx context.Context, path string) error

	// PrefetchBlocks reads the given chunks into the cache.
	PrefetchBlocks(ctx context.Context, path string, blocks []uint32) error

	// SetRetention asks the cache to keep (grade > 0) or release (grade 0) the
	// chunks of a file. The context bounds the metadata the call may fetch.
	SetRetention(ctx context.Context, path string, grade uint8) error
}

// Config configures one session.
type Config struct {
	// Mode defaults to ModeOff.
	Mode Mode

	// StateDir is outside the workspace. Empty disables persistence and
	// therefore also disables adaptive prefetch.
	StateDir string

	WorkspaceID string
	SessionID   string

	// SnapshotID overrides the ID reported by the core. It exists so a caller
	// can key state by the snapshot it is about to write; empty means the
	// core's ID.
	SnapshotID string

	// BudgetBytes caps prefetch traffic. Defaults to 64 MiB, and the effective
	// budget is never more than a tenth of the snapshot.
	BudgetBytes int64

	// MaxFiles caps how many files one plan may prefetch.
	MaxFiles int

	// Concurrency is how many prefetch workers run. Defaults to 2, leaving
	// cores for the foreground read.
	Concurrency int

	// Sequence enables the affinity prefetch after a first read.
	Sequence bool

	// HotSetCap bounds the hot table.
	HotSetCap int

	// Decay is the per-session frequency multiplier.
	Decay float64

	// MinScore is the lowest score that enters a plan.
	MinScore float64

	// MaxPrefetchFileBytes prefetches small files whole; larger files prefetch
	// their hot blocks only.
	MaxPrefetchFileBytes int64

	// AffinityBudgetBytes caps the bytes the affinity prefetch may pull in one
	// session.
	AffinityBudgetBytes int64

	// RetentionCapBytes caps the bytes the cache must keep. Zero disables
	// retention hints.
	RetentionCapBytes int64

	// KeepJournals is how many folded journals stay on disk for debugging.
	KeepJournals int

	// Now supplies timestamps.
	Now func() time.Time
}

// Plan reports what a session decided to prefetch.
type Plan struct {
	Files   int   `json:"files"`
	Bytes   int64 `json:"bytes"`
	Skipped int   `json:"skipped"`
}

// Session is the recording and policy state of one run.
type Session struct {
	cfg    Config
	core   Core
	rec    *Recorder
	layout stateLayout
	state  bool

	model         *Model
	modelCorrupt  bool
	modelSessions int

	pool *prefetcher
	plan Plan

	started       time.Time
	mu            sync.Mutex
	seen          map[string]struct{}
	read          map[string]struct{}
	fetched       map[string]int64
	retainedBytes int64
	closeOnce     sync.Once
}

// Start opens a session. It never fails because of policy state: an unreadable
// model or an unusable state directory degrades to recording only.
func Start(ctx context.Context, cfg Config, core Core) (*Session, error) {
	if core == nil {
		return nil, errors.New("access: core is required")
	}
	applyDefaults(&cfg)
	session := &Session{
		cfg:     cfg,
		core:    core,
		started: cfg.Now(),
		seen:    make(map[string]struct{}),
		read:    make(map[string]struct{}),
		fetched: make(map[string]int64),
	}
	// ModeOff runs no policy and folds nothing, so a journal would be pure
	// write amplification on the default path. Recording starts with dry-run and
	// auto.
	stateDir := cfg.StateDir
	if cfg.Mode == ModeOff {
		stateDir = ""
	}
	recorder, err := NewRecorder(RecorderConfig{
		StateDir:    stateDir,
		WorkspaceID: cfg.WorkspaceID,
		SnapshotID:  cfg.SnapshotID,
		SessionID:   cfg.SessionID,
		Now:         cfg.Now,
	})
	if err != nil {
		// Degrade rather than fail: a session that cannot keep notes still
		// serves reads correctly.
		session.cfg.Mode = ModeOff
		recorder, err = NewRecorder(RecorderConfig{
			WorkspaceID: cfg.WorkspaceID,
			SnapshotID:  cfg.SnapshotID,
			SessionID:   cfg.SessionID,
			Now:         cfg.Now,
		})
		if err != nil {
			return nil, err
		}
	}
	session.rec = recorder
	if cfg.SnapshotID == "" {
		session.rec.cfg.SnapshotID = coreSnapshotID(core)
	}
	if session.cfg.Mode == ModeOff || cfg.StateDir == "" {
		session.cfg.Mode = ModeOff
		return session, nil
	}
	layout, err := newStateLayout(cfg.StateDir, cfg.WorkspaceID)
	if err != nil {
		session.cfg.Mode = ModeOff
		return session, nil
	}
	session.layout = layout
	session.state = true
	session.loadModel()
	session.plan = session.buildPlan(ctx)
	return session, nil
}

// applyDefaults fills in the tuning parameters.
func applyDefaults(cfg *Config) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.BudgetBytes <= 0 {
		cfg.BudgetBytes = 64 << 20
	}
	if cfg.MaxFiles <= 0 {
		cfg.MaxFiles = DefaultMaxPrefetchSet
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 2
	}
	if cfg.HotSetCap <= 0 {
		cfg.HotSetCap = DefaultHotSetCap
	}
	if cfg.Decay <= 0 || cfg.Decay >= 1 {
		cfg.Decay = DefaultDecay
	}
	if cfg.MinScore <= 0 {
		cfg.MinScore = DefaultMinScore
	}
	if cfg.MaxPrefetchFileBytes <= 0 {
		cfg.MaxPrefetchFileBytes = 1 << 20
	}
	if cfg.AffinityBudgetBytes <= 0 {
		cfg.AffinityBudgetBytes = 8 << 20
	}
	if cfg.KeepJournals <= 0 {
		cfg.KeepJournals = DefaultKeepJournals
	}
	if cfg.SessionID == "" {
		cfg.SessionID = fmt.Sprintf("s-%d", cfg.Now().UnixNano())
	}
}

// coreSnapshotID reads the snapshot ID from a core that can report it.
func coreSnapshotID(core Core) string {
	type identified interface {
		SnapshotID() string
	}
	if source, ok := core.(identified); ok {
		return source.SnapshotID()
	}
	return ""
}

// loadModel reads the exact model of this snapshot, falling back to the
// workspace model.
func (s *Session) loadModel() {
	model, corrupt := loadModel(s.layout.snapshotModelPath(s.rec.cfg.SnapshotID))
	if model == nil {
		fallback, fallbackCorrupt := loadModel(s.layout.workspaceModelPath())
		model = fallback
		corrupt = corrupt || fallbackCorrupt
	}
	if model == nil {
		s.modelCorrupt = corrupt
		return
	}
	if model.ModelVersion != ModelVersion {
		s.modelCorrupt = true
		return
	}
	s.model = model
	s.modelCorrupt = corrupt
	s.modelSessions = model.SessionsObserved
}

// candidate is one file a plan may prefetch.
type candidate struct {
	path   string
	size   int64
	blocks []uint32
	bytes  int64
}

// buildPlan turns the model into a bounded prefetch plan.
func (s *Session) buildPlan(ctx context.Context) Plan {
	plan := Plan{}
	if s.model == nil {
		return plan
	}
	budget := s.cfg.BudgetBytes
	if tenth := s.core.TotalBytes() / 10; tenth > 0 && tenth < budget {
		budget = tenth
	}
	candidates := s.candidates()
	if len(candidates) == 0 {
		return plan
	}
	if s.cfg.Mode == ModeAuto {
		s.pool = newPrefetcher(ctx, s.core, s.cfg.Concurrency, s.onPrefetched)
	}
	var (
		files int
		bytes int64
	)
	for _, item := range candidates {
		if files >= s.cfg.MaxFiles {
			break
		}
		if bytes+item.bytes > budget {
			plan.Skipped++
			continue
		}
		if s.cfg.Mode == ModeAuto && s.pool != nil {
			s.pool.enqueue(prefetchJob{path: item.path, blocks: item.blocks, bytes: item.bytes, grade: 2})
		}
		files++
		bytes += item.bytes
	}
	plan.Files = files
	plan.Bytes = bytes
	return plan
}

// candidates lists files the model believes are hot, in deterministic order,
// with sizes checked against the current snapshot.
func (s *Session) candidates() []candidate {
	hot := make([]HotEntry, len(s.model.Hot))
	copy(hot, s.model.Hot)
	slices.SortFunc(hot, func(a, b HotEntry) int {
		if order := cmp.Compare(b.Score, a.Score); order != 0 {
			return order
		}
		return cmp.Compare(a.Path, b.Path)
	})
	var out []candidate
	for _, entry := range hot {
		if entry.Score < s.cfg.MinScore {
			continue
		}
		size, hash, ok := s.core.Lookup(entry.Path)
		if !ok {
			continue
		}
		// The workspace fallback model may describe a different snapshot. Its
		// entries are usable only while the content hash still matches.
		if entry.Hash != "" && hash != "" && entry.Hash != hash {
			continue
		}
		item := candidate{path: entry.Path, size: size}
		if size <= s.cfg.MaxPrefetchFileBytes {
			item.bytes = size
		} else if len(entry.HotBlocks) > 0 {
			item.blocks = entry.HotBlocks
			item.bytes = blockBytes(size, len(entry.HotBlocks))
		} else {
			continue
		}
		out = append(out, item)
	}
	return out
}

// blockBytes estimates the bytes a block-level prefetch will pull. Chunks are
// uniformly sized except the last, so the estimate is exact for every block but
// the final one.
func blockBytes(size int64, blocks int) int64 {
	if blocks <= 0 {
		return 0
	}
	per := (size + int64(blocks) - 1) / int64(blocks)
	return min(per*int64(blocks), size)
}

// Observe implements vfs.Observer. It records the event and, on the first read
// of a path, may start an affinity prefetch. It never blocks the read.
func (s *Session) Observe(ev vfs.Event) {
	if s == nil {
		return
	}
	s.rec.Observe(ev)
	// io.EOF with bytes is a successful short read, and io.EOF with no bytes is
	// the end of the file: neither says the read failed.
	atEOF := errors.Is(ev.Err, io.EOF)
	if (ev.Err != nil && !atEOF) || ev.Length == 0 {
		return
	}
	if ev.Op != vfs.OpRead && ev.Op != vfs.OpReadAt {
		return
	}
	s.mu.Lock()
	_, known := s.seen[ev.Path]
	s.seen[ev.Path] = struct{}{}
	s.read[ev.Path] = struct{}{}
	s.mu.Unlock()
	if known {
		return
	}
	s.maybePrefetchSuccessor(ev.Path)
}

// maybePrefetchSuccessor applies the affinity table after a first read.
func (s *Session) maybePrefetchSuccessor(path string) {
	if s.cfg.Mode != ModeAuto || !s.cfg.Sequence || s.pool == nil || s.model == nil {
		return
	}
	var (
		targets []Affinity
	)
	for _, edge := range s.model.Affinity {
		if edge.From != path || edge.Prob < 0.6 || edge.Sessions < 3 {
			continue
		}
		targets = append(targets, edge)
	}
	if len(targets) == 0 {
		return
	}
	slices.SortFunc(targets, func(a, b Affinity) int {
		switch {
		case a.Prob > b.Prob:
			return -1
		case a.Prob < b.Prob:
			return 1
		default:
			return 0
		}
	})
	if len(targets) > 2 {
		targets = targets[:2]
	}
	for _, edge := range targets {
		size, _, ok := s.core.Lookup(edge.To)
		if !ok || size > s.cfg.MaxPrefetchFileBytes {
			continue
		}
		s.mu.Lock()
		_, alreadyRead := s.read[edge.To]
		_, alreadyPrefetched := s.fetched[edge.To]
		s.mu.Unlock()
		if alreadyRead || alreadyPrefetched {
			continue
		}
		if !s.pool.enqueueWithin(prefetchJob{path: edge.To, bytes: size, grade: 1}, s.cfg.AffinityBudgetBytes) {
			continue
		}
	}
}

// onPrefetched records what a completed prefetch pulled in, and asks the cache
// to keep it while the retention budget allows.
func (s *Session) onPrefetched(ctx context.Context, job prefetchJob) {
	s.mu.Lock()
	s.fetched[job.path] += job.bytes
	s.mu.Unlock()
	if s.cfg.RetentionCapBytes <= 0 {
		return
	}
	s.mu.Lock()
	if s.retainedBytes+job.bytes > s.cfg.RetentionCapBytes {
		s.mu.Unlock()
		return
	}
	s.retainedBytes += job.bytes
	s.mu.Unlock()
	// A retention hint can fail without consequence: it only changes which
	// cache entries eviction prefers.
	_ = s.core.SetRetention(ctx, job.path, job.grade)
}

// PrefetchStats reports what the prefetch pool has done so far. Tests and the
// benchmark use it to wait for a plan to land; the metrics at Close report the
// same numbers.
type PrefetchStats struct {
	Files   int64 `json:"files"`
	Bytes   int64 `json:"bytes"`
	Failed  int64 `json:"failed"`
	Dropped int64 `json:"dropped"`
}

// PrefetchStats returns the current prefetch counters.
func (s *Session) PrefetchStats() PrefetchStats {
	files, bytes, failed, dropped := s.pool.stats()
	return PrefetchStats{Files: files, Bytes: bytes, Failed: failed, Dropped: dropped}
}

// JournalPath returns the journal this session writes, or an empty string when
// persistence is disabled.
func (s *Session) JournalPath() string {
	if s == nil || s.rec == nil {
		return ""
	}
	return s.rec.JournalPath()
}

// Close stops prefetching, folds the journal into the models, and returns the
// session metrics.
func (s *Session) Close(ctx context.Context) (Metrics, error) {
	metrics := Metrics{}
	s.closeOnce.Do(func() {
		if s.pool != nil {
			s.pool.stop()
		}
		_ = s.rec.Close()
		counters := s.rec.Counters()
		s.mu.Lock()
		wasted := int64(0)
		for path, bytes := range s.fetched {
			if _, read := s.read[path]; !read {
				wasted += bytes
			}
		}
		s.mu.Unlock()
		var foldError string
		if s.state && s.cfg.Mode != ModeOff {
			if err := s.fold(ctx); err != nil {
				foldError = err.Error()
			}
		}
		metrics = s.buildMetrics(counters, wasted)
		metrics.FoldError = foldError
		if s.state {
			if err := writeMetrics(s.layout, metrics); err != nil {
				metrics.MetricsError = err.Error()
			}
		}
	})
	return metrics, nil
}

// buildMetrics assembles the session report.
func (s *Session) buildMetrics(counters SessionCounters, wasted int64) Metrics {
	metrics := Metrics{
		SessionID:      s.rec.cfg.SessionID,
		WorkspaceID:    s.cfg.WorkspaceID,
		SnapshotID:     s.rec.cfg.SnapshotID,
		Mode:           string(s.cfg.Mode),
		Ops:            counters.Ops,
		Reads:          counters.Reads,
		Hits:           counters.Hits,
		BytesRequested: counters.BytesRequested,
		BytesFetched:   counters.BytesFetched,
		RecordsDropped: counters.RecordsDropped,
		ModelSessions:  s.modelSessions,
		ModelCorrupt:   s.modelCorrupt,
		PlanFiles:      s.plan.Files,
		PlanBytes:      s.plan.Bytes,
		PrefetchWasted: wasted,
	}
	if counters.Reads > 0 {
		metrics.HitRatio = float64(counters.Hits) / float64(counters.Reads)
	}
	if !counters.FirstReadAt.IsZero() {
		metrics.FirstReadUs = counters.FirstReadAt.Sub(s.started).Microseconds()
	}
	if !counters.LastReadAt.IsZero() {
		metrics.ActiveMs = counters.LastReadAt.Sub(s.started).Milliseconds()
	}
	metrics.SessionMs = s.cfg.Now().Sub(s.started).Milliseconds()
	if s.pool != nil {
		files, bytes, failed, dropped := s.pool.stats()
		metrics.PrefetchFiles = files
		metrics.PrefetchBytes = bytes
		metrics.PrefetchFailed = failed
		metrics.PrefetchDropped = dropped
	}
	return metrics
}

// fold applies this session's journal, and any orphaned journal, to the model.
func (s *Session) fold(_ context.Context) error {
	release, ok := acquireLock(s.layout.lockPath(), 2*time.Second)
	if !ok {
		return errors.New("another session holds the state lock")
	}
	defer release()

	journals, err := s.layout.listJournals()
	if err != nil {
		return err
	}
	if len(journals) == 0 {
		return nil
	}
	slices.Sort(journals)
	model, _ := loadModel(s.layout.snapshotModelPath(s.rec.cfg.SnapshotID))
	if model == nil {
		model = &Model{
			ModelVersion: ModelVersion,
			Scope:        ScopeSnapshot,
			WorkspaceID:  s.cfg.WorkspaceID,
			SnapshotID:   s.rec.cfg.SnapshotID,
		}
	}
	folded := make(map[string]struct{}, len(model.FoldedJournals))
	for _, name := range model.FoldedJournals {
		folded[name] = struct{}{}
	}
	sessionNumber := model.SessionsObserved
	params := foldParams{hotSetCap: s.cfg.HotSetCap, decay: s.cfg.Decay, maxAffinity: 2048}
	// This session's usage is already aggregated in memory, so folding it does
	// not have to parse the journal it just wrote. Only journals left behind by
	// earlier sessions are read back.
	own := s.rec.Summary()
	ownName := ""
	if journal := s.rec.JournalPath(); journal != "" {
		ownName = filepath.Base(journal)
	}
	foldedAny := false
	for _, journal := range journals {
		name := filepath.Base(journal)
		if _, ok := folded[name]; ok {
			continue
		}
		summary := own
		if name != ownName {
			loaded, err := loadSummary(journal)
			if err != nil {
				continue
			}
			summary = loaded
		}
		if len(summary.paths) == 0 {
			continue
		}
		sessionNumber++
		foldSummary(model, summary, sessionNumber, s.core.Lookup, params)
		model.SessionsObserved = sessionNumber
		model.FoldedJournals = append(model.FoldedJournals, name)
		folded[name] = struct{}{}
		foldedAny = true
	}
	if !foldedAny {
		return nil
	}
	model.Scope = ScopeSnapshot
	model.SnapshotID = s.rec.cfg.SnapshotID
	model.UpdatedAt = s.cfg.Now().UTC()
	if err := saveModel(s.layout.snapshotModelPath(s.rec.cfg.SnapshotID), model); err != nil {
		return err
	}
	fallback := *model
	fallback.Scope = ScopeWorkspace
	if err := saveModel(s.layout.workspaceModelPath(), &fallback); err != nil {
		return err
	}
	s.modelSessions = model.SessionsObserved
	pruneSnapModels(s.layout, DefaultMaxSnapModels, DefaultModelTTL, s.cfg.Now())
	s.pruneJournals(journals)
	return nil
}

// pruneJournals keeps the most recent journals for debugging.
func (s *Session) pruneJournals(journals []string) {
	if len(journals) <= s.cfg.KeepJournals {
		return
	}
	type candidate struct {
		path string
		mod  time.Time
	}
	items := make([]candidate, 0, len(journals))
	for _, path := range journals {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		items = append(items, candidate{path: path, mod: info.ModTime()})
	}
	slices.SortFunc(items, func(a, b candidate) int { return b.mod.Compare(a.mod) })
	for i, item := range items {
		if i >= s.cfg.KeepJournals && !strings.HasSuffix(item.path, s.rec.cfg.SessionID+".jsonl") {
			_ = os.Remove(item.path)
		}
	}
}

// acquireLock takes an advisory lock with an exclusive create. It is portable:
// it uses no flock and no platform-specific call. A lock older than stale is
// broken, because a crashed session must not block folding forever.
func acquireLock(path string, stale time.Duration) (func(), bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false
	}
	for range 2 {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(file, "%d\n", os.Getpid())
			file.Close()
			return func() { _ = os.Remove(path) }, true
		}
		info, statErr := os.Stat(path)
		if statErr != nil || time.Since(info.ModTime()) < stale {
			return nil, false
		}
		_ = os.Remove(path)
	}
	return nil, false
}

// prefetchJob is one unit of prefetch work.
type prefetchJob struct {
	path   string
	blocks []uint32
	bytes  int64
	grade  uint8
}

// prefetcher runs jobs with a bounded worker pool. It never blocks a caller
// that enqueues: a full pool drops the job and counts it.
type prefetcher struct {
	core    Core
	jobs    chan prefetchJob
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc
	onDone  func(context.Context, prefetchJob)
	used    atomic.Int64
	files   atomic.Int64
	bytes   atomic.Int64
	failed  atomic.Int64
	dropped atomic.Int64
}

// newPrefetcher starts the worker pool.
func newPrefetcher(ctx context.Context, core Core, workers int, onDone func(context.Context, prefetchJob)) *prefetcher {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &prefetcher{
		core:   core,
		jobs:   make(chan prefetchJob, 64),
		ctx:    ctx,
		cancel: cancel,
		onDone: onDone,
	}
	for range workers {
		p.wg.Go(func() {
			for {
				select {
				case <-p.ctx.Done():
					return
				case job := <-p.jobs:
					p.run(job)
				}
			}
		})
	}
	return p
}

// enqueue offers a job to the pool.
func (p *prefetcher) enqueue(job prefetchJob) bool {
	return p.enqueueWithin(job, 0)
}

// enqueueWithin offers a job while keeping the total under cap bytes. A cap of
// zero means no additional limit.
func (p *prefetcher) enqueueWithin(job prefetchJob, limit int64) bool {
	if p == nil || p.ctx.Err() != nil {
		return false
	}
	if limit > 0 && p.used.Load()+job.bytes > limit {
		p.dropped.Add(1)
		return false
	}
	p.used.Add(job.bytes)
	select {
	case p.jobs <- job:
		return true
	case <-p.ctx.Done():
		p.used.Add(-job.bytes)
		p.dropped.Add(1)
		return false
	default:
		p.used.Add(-job.bytes)
		p.dropped.Add(1)
		return false
	}
}

// run performs one prefetch, swallowing every error into a counter.
func (p *prefetcher) run(job prefetchJob) {
	var err error
	if len(job.blocks) > 0 {
		err = p.core.PrefetchBlocks(p.ctx, job.path, job.blocks)
	} else {
		err = p.core.Prefetch(p.ctx, job.path)
	}
	if err != nil {
		p.failed.Add(1)
		return
	}
	p.files.Add(1)
	p.bytes.Add(job.bytes)
	if p.onDone != nil {
		p.onDone(p.ctx, job)
	}
}

// stop cancels outstanding work and waits for the workers. It does not close
// the job channel: an observer may still enqueue while Close runs, and a send
// on a closed channel would panic on the read path.
func (p *prefetcher) stop() {
	if p == nil {
		return
	}
	p.cancel()
	p.wg.Wait()
	for {
		select {
		case <-p.jobs:
			p.dropped.Add(1)
		default:
			return
		}
	}
}

// stats returns what the pool did.
func (p *prefetcher) stats() (files, bytes, failed, dropped int64) {
	if p == nil {
		return 0, 0, 0, 0
	}
	return p.files.Load(), p.bytes.Load(), p.failed.Load(), p.dropped.Load()
}
