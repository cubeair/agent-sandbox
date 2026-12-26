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

// ListEntry is one directory entry. A cold-start plan reads metadata only:
// names, sizes, and modification times are enough to score a file.
type ListEntry struct {
	Path    string
	Name    string
	IsDir   bool
	Size    int64
	ModTime time.Time
}

// Lister is an optional extension of Core. A core that does not implement it
// gets no cold-start plan, and a session still reads correctly.
type Lister interface {
	List(ctx context.Context, dir string) ([]ListEntry, error)
}

// BatchCore is an optional extension of Core for metadata work that touches
// hundreds of paths at once. Without it the policy falls back to a per-path
// Lookup and SetRetention, which is correct but costs one resolve per file.
type BatchCore interface {
	// LookupBatch reports size, hash, and existence, aligned with paths.
	LookupBatch(paths []string) (sizes []int64, hashes []string, ok []bool, err error)

	// SetRetentionBatch applies one grade to every path and returns per-path
	// errors in the same order.
	SetRetentionBatch(ctx context.Context, paths []string, grade uint8) []error
}

// BatchLister is an optional extension of Core that lists many directories in
// one call, so the cold-start metadata walk does not run one round trip at a
// time. Entries and errors are aligned with dirs.
type BatchLister interface {
	ListMany(ctx context.Context, dirs []string) ([][]ListEntry, []error)
}

// chunkConfiger is an optional extension of Core reporting the block layout.
// A model written under another layout is discarded, because its block indices
// would address different bytes.
type chunkConfiger interface {
	ChunkConfig() string
}

// chunkSizer is an optional extension of Core reporting the chunk size that
// block indices refer to.
type chunkSizer interface {
	ChunkSize() int64
}

// Policy names a cache replacement policy. Only lru is implemented; the value
// is recorded so a report can tell which policy produced the numbers.
const (
	PolicyLRU     = "lru"
	PolicyTinyLFU = "tinylfu"
)

// Prefetch modes. Off is the default: a plan needs evidence, and evidence has
// to be collected first.
const (
	PrefetchOff      = "off"
	PrefetchHybrid   = "hybrid"
	PrefetchSequence = "sequence"
)

// ColdstartMode is what the cold-start heuristic may do.
type ColdstartMode string

// Cold-start modes.
const (
	// ColdstartOff neither scores nor fetches.
	ColdstartOff ColdstartMode = "off"

	// ColdstartShadow scores a plan, records it, and settles which files were
	// read, but fetches nothing. It is the default: it collects the evidence
	// that a decision needs at zero risk.
	ColdstartShadow ColdstartMode = "shadow"

	// ColdstartOn fetches the plan, after the cold-start gates pass.
	ColdstartOn ColdstartMode = "on"
)

// Config configures one session. The field names follow the implementation
// spec, so a flag can be mapped one to one.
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

	// Policy is the cache replacement policy the caller configured. It is
	// recorded, not enforced: the cache belongs to the core.
	Policy string

	// CacheMaxBytes is the cache quota. It derives the prefetch budget, the hot
	// set cap, and the cold-start budget. Zero means the caller did not say, and
	// the gates that need it cannot pass.
	CacheMaxBytes int64

	// L2Bytes is the persistent cache quota the retention mask competes with.
	// Retention is a pin inside L2, so its budget follows L2's capacity rather
	// than the hot-set cap, which only bounds the model table in memory. Zero
	// falls back to CacheMaxBytes, and then to HotSetCapBytes.
	L2Bytes int64

	// RetentionCapRatio is the share of L2 the mask may pin. Zero derives
	// DefaultRetentionRatio.
	RetentionCapRatio float64

	// DecayHalfLifeSessions is the half-life of the hot score, in sessions.
	DecayHalfLifeSessions float64

	// BudgetBytes caps prefetch traffic. Defaults to max(256 KiB, cache/8) and
	// is never more than cache/4.
	BudgetBytes int64

	// MaxFiles caps how many files one plan may prefetch.
	MaxFiles int

	// Concurrency is how many prefetch workers run. Defaults to 2, leaving
	// cores for the foreground read.
	Concurrency int

	// Prefetch selects the prefetch strategy: off, hybrid, or sequence.
	Prefetch string

	// HotSetCap bounds the hot table by entry count. It is the memory bound of
	// the fold heap and has no flag of its own; the cap a user sets with
	// --hot-set-cap is the byte cap below.
	HotSetCap int

	// HotSetCapBytes bounds it by bytes. Zero derives min(32 MiB, cache/4).
	HotSetCapBytes int64

	// MinScore is the lowest score that enters a plan.
	MinScore float64

	// MaxPrefetchFileBytes prefetches small files whole; larger files prefetch
	// their hot blocks only.
	MaxPrefetchFileBytes int64

	// AffinityBudgetBytes caps the bytes the affinity prefetch may pull in one
	// session.
	AffinityBudgetBytes int64

	// Retention asks the cache to keep the hot set. It is recomputed at the
	// start of every session, so a hot set that shrinks releases its pins.
	Retention bool

	// Coldstart selects the cold-start heuristic: off, shadow, or on.
	Coldstart ColdstartMode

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

	// Gate lists the prefetch gates that failed, if any. A non-empty list means
	// the plan is empty by decision, not because nothing was hot.
	Gate []string `json:"gate,omitempty"`
}

// Session is the recording and policy state of one run.
type Session struct {
	cfg    Config
	core   Core
	rec    *Recorder
	layout stateLayout
	state  bool

	model            *Model
	modelCorrupt     bool
	modelExact       bool
	modelStatDropped bool
	modelFeatureNew  bool
	modelSessions    int
	originID         string
	chunkConfig      string

	cold        *coldState
	coldPlan    []coldPlanItem
	coldGated   []string
	coldTrunc   bool
	coldSettled bool

	pool *prefetcher
	plan Plan

	started        time.Time
	mu             sync.Mutex
	seen           map[string]struct{}
	read           map[string]struct{}
	fetched        map[string]int64
	retainedFiles  int
	retainedBytes  int64
	retentionPaths []string
	gateNotes      []string

	// candidatesReady caches the hot candidates for one Start: buildPlan and
	// applyRetention both need them, and resolving hundreds of paths twice is
	// pure waste.
	candidatesReady bool
	candidateList   []candidate
	closeOnce       sync.Once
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
	// The origin ID identifies the instance that observed an entry. It hashes
	// the state directory, not the workspace, because every instance of a
	// workspace shares the workspace ID.
	session.originID = keyOf("origin:" + layout.workspaceDir())
	session.loadModel()
	if session.coldstartWanted() {
		session.buildColdstart(ctx)
	}
	session.plan = session.buildPlan(ctx)
	session.applyRetention(ctx)
	return session, nil
}

// applyDefaults fills in the tuning parameters.
func applyDefaults(cfg *Config) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Policy == "" {
		cfg.Policy = PolicyLRU
	}
	if cfg.Prefetch == "" {
		cfg.Prefetch = PrefetchOff
	}
	if cfg.Coldstart == "" {
		cfg.Coldstart = ColdstartShadow
	}
	if cfg.DecayHalfLifeSessions <= 0 {
		cfg.DecayHalfLifeSessions = DefaultDecayHalfLifeSessions
	}
	if cfg.BudgetBytes <= 0 {
		// A budget larger than an eighth of the cache only evicts what it just
		// fetched; an absolute default would mean something different on every
		// machine.
		cfg.BudgetBytes = max(256<<10, cfg.CacheMaxBytes/8)
	}
	if cfg.CacheMaxBytes > 0 && cfg.BudgetBytes > cfg.CacheMaxBytes/4 {
		cfg.BudgetBytes = cfg.CacheMaxBytes / 4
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
	if cfg.HotSetCapBytes <= 0 {
		cfg.HotSetCapBytes = DefaultHotSetCapBytes
		if cfg.CacheMaxBytes > 0 {
			cfg.HotSetCapBytes = min(cfg.HotSetCapBytes, cfg.CacheMaxBytes/4)
		}
	}
	if cfg.MinScore <= 0 {
		cfg.MinScore = DefaultMinScore
	}
	if cfg.RetentionCapRatio <= 0 {
		cfg.RetentionCapRatio = DefaultRetentionRatio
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
// workspace model. The fallback expires after fourteen days; a snapshot model
// never expires, because it describes one content-addressed snapshot.
func (s *Session) loadModel() {
	s.chunkConfig = ""
	if source, ok := s.core.(chunkConfiger); ok {
		s.chunkConfig = source.ChunkConfig()
	}
	exact, exactState := loadModel(s.layout.snapshotModelPath(s.rec.cfg.SnapshotID), s.chunkConfig, 0, s.cfg.Now(), s.cfg.DecayHalfLifeSessions)
	fallback, fallbackState := loadModel(s.layout.workspaceModelPath(), s.chunkConfig, DefaultModelTTL, s.cfg.Now(), s.cfg.DecayHalfLifeSessions)
	s.modelCorrupt = exactState.Invalid || fallbackState.Invalid
	s.modelStatDropped = exactState.StatDropped || fallbackState.StatDropped
	s.modelFeatureNew = exactState.FeatureReset || fallbackState.FeatureReset
	switch {
	case exact != nil:
		s.model = exact
		s.modelExact = true
	case fallback != nil:
		s.model = fallback
	}
	if s.model != nil {
		s.modelSessions = s.model.SessionsObserved
	}
}

// coldstartWanted reports whether this session scores a cold-start plan.
//
// The rule: run when no exact snapshot model exists, even when a workspace
// fallback model does. The fallback describes another snapshot, so it can only
// contribute the history feature, not this snapshot's block usage. Once the
// snapshot has a model of its own, the heuristic stops and the hot-set plan
// takes over.
func (s *Session) coldstartWanted() bool {
	return s.cfg.Coldstart != ColdstartOff && !s.modelExact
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
	if s.cfg.Prefetch == PrefetchOff {
		plan.Gate = []string{"prefetch_off"}
		return plan
	}
	hotBytes := s.model.Totals.HotBytes
	candidates := s.candidates()
	if len(candidates) == 0 {
		return plan
	}
	gates := s.gate(hotBytes)
	if len(gates) > 0 {
		plan.Gate = gates
		return plan
	}
	if s.cfg.Mode == ModeAuto {
		s.pool = s.ensurePool(ctx)
	}
	budget := s.cfg.BudgetBytes
	if twentieth := s.core.TotalBytes() / 10; twentieth > 0 && twentieth < budget {
		budget = twentieth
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

// gate evaluates the four prefetch gates of the implementation spec. It
// returns the gates that failed; an empty result means the plan may run.
//
// Every gate is evidence-based. A gate whose evidence does not exist yet passes
// and is named in the session metrics, so a first session can collect the data
// the next ones are judged on.
func (s *Session) gate(hotBytes int64) []string {
	var failed []string
	totals := s.model.Totals
	if totals.OverlapSessions == 0 {
		s.gateNotes = append(s.gateNotes, "g1_warmup")
	} else if totals.Overlap < 0.75 {
		failed = append(failed, "g1_overlap")
	}
	switch {
	case s.cfg.CacheMaxBytes <= 0:
		s.gateNotes = append(s.gateNotes, "g2_unknown_cache")
	case s.cfg.CacheMaxBytes < 2*hotBytes:
		failed = append(failed, "g2_cache_fit")
	}
	switch {
	case s.cfg.CacheMaxBytes <= 0:
		s.gateNotes = append(s.gateNotes, "g3_unknown_cache")
	case s.cfg.BudgetBytes > s.cfg.CacheMaxBytes/8:
		failed = append(failed, "g3_budget")
	}
	switch {
	case totals.PrefetchSession == 0:
		s.gateNotes = append(s.gateNotes, "g4_warmup")
	case totals.PrefetchBytes > 0 && float64(totals.PrefetchWasted)/float64(totals.PrefetchBytes) > 0.20:
		failed = append(failed, "g4_waste")
	}
	return failed
}

// ensurePool starts the prefetch workers once.
func (s *Session) ensurePool(ctx context.Context) *prefetcher {
	if s.pool != nil {
		return s.pool
	}
	s.pool = newPrefetcher(ctx, s.core, s.cfg.Concurrency, s.onPrefetched)
	return s.pool
}

// applyRetention tells the cache which files to keep. The mask is recomputed at
// the start of every session, and whatever the previous session pinned but this
// one does not need is released: a mask that were never rewritten would leak
// pins forever.
func (s *Session) applyRetention(ctx context.Context) {
	if s.cfg.Mode != ModeAuto || !s.cfg.Retention || s.model == nil || s.core == nil {
		return
	}
	budget := s.retentionBudget()
	keep := make(map[string]struct{})
	var selected []candidate
	var bytes int64
	for _, item := range s.candidates() {
		// Byte budget, not prefix: skip an entry that does not fit so smaller
		// entries below it are still pinned. Stopping at the first overflow
		// would let one large file evict every small file from the mask.
		if bytes+item.size > budget {
			continue
		}
		selected = append(selected, item)
		bytes += item.size
	}
	if len(selected) > 0 {
		paths := make([]string, len(selected))
		for i, item := range selected {
			paths[i] = item.path
		}
		if batch, ok := s.core.(BatchCore); ok {
			errs := batch.SetRetentionBatch(ctx, paths, 2)
			for i, err := range errs {
				if err != nil {
					continue
				}
				keep[paths[i]] = struct{}{}
				s.retainedFiles++
			}
		} else {
			for _, path := range paths {
				// A failed hint only changes which cache entry eviction prefers.
				if err := s.core.SetRetention(ctx, path, 2); err != nil {
					continue
				}
				keep[path] = struct{}{}
				s.retainedFiles++
			}
		}
	}
	release := make([]string, 0, len(s.model.Retention.Paths))
	for _, path := range s.model.Retention.Paths {
		if _, ok := keep[path]; ok {
			continue
		}
		release = append(release, path)
	}
	if len(release) > 0 {
		if batch, ok := s.core.(BatchCore); ok {
			batch.SetRetentionBatch(ctx, release, 0)
		} else {
			for _, path := range release {
				_ = s.core.SetRetention(ctx, path, 0)
			}
		}
	}
	s.retentionPaths = make([]string, 0, len(keep))
	var retained int64
	for _, item := range selected {
		if _, ok := keep[item.path]; !ok {
			continue
		}
		s.retentionPaths = append(s.retentionPaths, item.path)
		retained += item.size
	}
	slices.Sort(s.retentionPaths)
	s.retainedBytes = retained
}

// retentionBudget is the share of the persistent cache the mask may pin. The
// retention hint protects entries from L2 eviction, so the budget follows the
// L2 quota and not the hot-set byte cap: the latter bounds the model table in
// memory, and a workspace that fits its hot set in memory but not in L2 would
// otherwise pin a set the cache cannot hold.
func (s *Session) retentionBudget() int64 {
	quota := s.cfg.L2Bytes
	if quota <= 0 {
		quota = s.cfg.CacheMaxBytes
	}
	if quota <= 0 {
		// Without a reported quota the hot-set cap is the only bound available.
		return s.cfg.HotSetCapBytes
	}
	return int64(float64(quota) * s.cfg.RetentionCapRatio)
}

// candidates lists files the model believes are hot, in deterministic order,
// with sizes checked against the current snapshot.
func (s *Session) candidates() []candidate {
	if s.candidatesReady {
		return s.candidateList
	}
	hot := make([]HotEntry, len(s.model.Hot))
	copy(hot, s.model.Hot)
	slices.SortFunc(hot, func(a, b HotEntry) int {
		if order := cmp.Compare(b.Score, a.Score); order != 0 {
			return order
		}
		return cmp.Compare(a.Path, b.Path)
	})
	var out []candidate
	lookup := func(_ int, path string) (int64, string, bool) {
		return s.core.Lookup(path)
	}
	if batch, ok := s.core.(BatchCore); ok {
		paths := make([]string, 0, len(hot))
		index := make([]int, 0, len(hot))
		for i, entry := range hot {
			if entry.Score < s.cfg.MinScore {
				continue
			}
			paths = append(paths, entry.Path)
			index = append(index, i)
		}
		sizes, hashes, exists, err := batch.LookupBatch(paths)
		if err == nil && len(sizes) == len(paths) && len(hashes) == len(paths) && len(exists) == len(paths) {
			cached := make(map[int]struct {
				size int64
				hash string
				ok   bool
			}, len(index))
			for j, i := range index {
				cached[i] = struct {
					size int64
					hash string
					ok   bool
				}{sizes[j], hashes[j], exists[j]}
			}
			lookup = func(i int, _ string) (int64, string, bool) {
				entry := cached[i]
				return entry.size, entry.hash, entry.ok
			}
		}
	}
	for i, entry := range hot {
		if entry.Score < s.cfg.MinScore {
			continue
		}
		size, hash, ok := lookup(i, entry.Path)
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
	s.candidateList = out
	s.candidatesReady = true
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
	if s.cfg.Mode != ModeAuto || s.cfg.Prefetch != PrefetchSequence || s.pool == nil || s.model == nil {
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

// onPrefetched records what a completed prefetch pulled in. Retention hints are
// not sent here: they are a plan-level decision recomputed at session start, so
// a plan that shrinks releases its pins instead of leaking them.
func (s *Session) onPrefetched(_ context.Context, job prefetchJob) {
	s.mu.Lock()
	s.fetched[job.path] += job.bytes
	s.mu.Unlock()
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
		s.settleColdstart(ctx)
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
		Policy:         s.cfg.Policy,
		Ops:            counters.Ops,
		Reads:          counters.Reads,
		Hits:           counters.Hits,
		BytesRequested: counters.BytesRequested,
		BytesFetched:   counters.BytesFetched,
		RecordsDropped: counters.RecordsDropped,
		ModelSessions:  s.modelSessions,
		ModelCorrupt:   s.modelCorrupt,
		ModelStatDrop:  s.modelStatDropped,
		ModelFeatReset: s.modelFeatureNew,
		PlanFiles:      s.plan.Files,
		PlanBytes:      s.plan.Bytes,
		GateBlocked:    strings.Join(s.plan.Gate, ","),
		GateNotes:      strings.Join(s.gateNotes, ","),
		RetentionFiles: s.retainedFiles,
		RetentionBytes: s.retainedBytes,
		Coldstart:      string(s.cfg.Coldstart),
		ColdFiles:      len(s.coldPlan),
		ColdTruncated:  s.coldTruncated(),
		ColdGate:       strings.Join(s.coldGated, ","),
	}
	if s.model != nil {
		metrics.HotBytes = s.model.Totals.HotBytes
	}
	for _, item := range s.coldPlan {
		metrics.ColdBytes += item.Bytes
	}
	s.mu.Lock()
	for _, item := range s.coldPlan {
		if _, read := s.read[item.Path]; read {
			metrics.ColdHitFiles++
			metrics.ColdHitBytes += item.Bytes
		} else {
			metrics.ColdWastedBytes += item.Bytes
		}
	}
	s.mu.Unlock()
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
	// Prefetch counters describe the prefetch strategy only. Cold-start traffic
	// runs through the same pool, so reporting it here would make a prefetch-off
	// session look like it prefetched; its own Cold* fields carry those numbers.
	if s.cfg.Prefetch != PrefetchOff {
		metrics.PrefetchWasted = wasted
		if s.pool != nil {
			files, bytes, failed, dropped := s.pool.stats()
			metrics.PrefetchFiles = files
			metrics.PrefetchBytes = bytes
			metrics.PrefetchFailed = failed
			metrics.PrefetchDropped = dropped
		}
	}
	return metrics
}

// coldTruncated reports whether the cold-start plan hit one of its caps.
func (s *Session) coldTruncated() bool {
	return s.coldPlan != nil && s.coldTrunc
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
	model, state := loadModel(s.layout.snapshotModelPath(s.rec.cfg.SnapshotID), s.chunkConfig, 0, s.cfg.Now(), s.cfg.DecayHalfLifeSessions)
	_ = state
	if model == nil {
		model = &Model{
			ModelVersion:   ModelVersion,
			StatVersion:    StatVersion,
			FeatureVersion: FeatureVersion,
			ChunkConfig:    s.chunkConfig,
			OriginID:       s.originID,
			Scope:          ScopeSnapshot,
			WorkspaceID:    s.cfg.WorkspaceID,
			SnapshotID:     s.rec.cfg.SnapshotID,
		}
	}
	model.ChunkConfig = s.chunkConfig
	model.OriginID = s.originID
	folded := make(map[string]struct{}, len(model.FoldedJournals))
	for _, name := range model.FoldedJournals {
		folded[name] = struct{}{}
	}
	sessionNumber := model.SessionsObserved
	prefetchFiles, poolBytes, _, _ := s.pool.stats()
	_ = prefetchFiles
	coldBytes, coldWasted := s.coldVolumes()
	// The cold-start plan runs through the same pool, so its bytes are already
	// inside poolBytes and s.fetched. Subtract them: the prefetch counters and
	// gate G4 describe the prefetch decision only.
	params := foldParams{
		hotSetCap:      s.cfg.HotSetCap,
		hotSetCapBytes: s.cfg.HotSetCapBytes,
		halfLife:       s.cfg.DecayHalfLifeSessions,
		maxAffinity:    2048,
		originID:       s.originID,
		prefetchBytes:  poolBytes - coldBytes,
		prefetchWasted: s.wastedBytes() - coldWasted,
		coldBytes:      coldBytes,
		coldWasted:     coldWasted,
	}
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
	// The retention mask is rewritten even when the session read nothing: it is
	// the only record of what the cache was asked to pin, and a stale record is
	// a leaked pin.
	maskChanged := s.cfg.Mode == ModeAuto && s.cfg.Retention && s.retentionPaths != nil
	if !foldedAny && !maskChanged {
		return nil
	}
	model.Scope = ScopeSnapshot
	model.SnapshotID = s.rec.cfg.SnapshotID
	model.UpdatedAt = s.cfg.Now().UTC()
	if s.cfg.Mode == ModeAuto && s.cfg.Retention {
		model.Retention = Retention{CapBytes: s.retentionBudget(), Paths: s.retentionPaths}
	}
	if err := saveModel(s.layout.snapshotModelPath(s.rec.cfg.SnapshotID), model); err != nil {
		return err
	}
	fallback := *model
	fallback.Scope = ScopeWorkspace
	if err := saveModel(s.layout.workspaceModelPath(), &fallback); err != nil {
		return err
	}
	s.modelSessions = model.SessionsObserved
	pruneSnapModels(s.layout, DefaultMaxSnapModels)
	s.pruneJournals(journals)
	return nil
}

// wastedBytes sums the prefetched bytes of files this session never read.
func (s *Session) wastedBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var wasted int64
	for path, bytes := range s.fetched {
		if _, read := s.read[path]; !read {
			wasted += bytes
		}
	}
	return wasted
}

// coldVolumes reports the cold-start traffic this session caused and the part
// the session never read. Only mode on fetches; shadow writes a plan but no
// bytes. The numbers are kept apart from the prefetch counters so the G4 ratio
// is not diluted by the cold-start decision.
func (s *Session) coldVolumes() (fetched, wasted int64) {
	if s.cfg.Mode != ModeAuto || s.cfg.Coldstart != ColdstartOn || len(s.coldPlan) == 0 {
		return 0, 0
	}
	if len(s.coldGated) > 0 {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.coldPlan {
		fetched += item.Bytes
		if _, read := s.read[item.Path]; !read {
			wasted += item.Bytes
		}
	}
	return fetched, wasted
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
