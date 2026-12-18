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
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// The four version bits of a model, checked in this order. model_version
// describes the file structure, stat_version the meaning of the counters,
// FeatureVersion the weight table and half-life, and chunk_config the block
// numbering. A mismatch has a different consequence at every bit, so a reader
// cannot collapse them into one number.
const (
	// ModelVersion is the schema version of model.json.
	ModelVersion = 1

	// StatVersion says what freq counts: session occurrences, with block
	// indices deduplicated per session. A file written under another meaning
	// cannot be compared with minScore.
	StatVersion = 2

	// FeatureVersion covers the weight table, the token tables, and the decay
	// half-life. A mismatch keeps the statistics and resets derived weights.
	FeatureVersion = 1
)

// DefaultDecayHalfLifeSessions is the decay half-life in sessions. Decay is
// applied when a plan is built, never when a model is written, so repeated
// folds cannot decay the same evidence twice.
const DefaultDecayHalfLifeSessions = 1.5

// Model scopes. A snapshot-scoped model is exact; a workspace-scoped model is
// the fallback when a new snapshot has no model yet, and every entry is guarded
// by the content hash it was learned with.
const (
	ScopeSnapshot  = "snapshot"
	ScopeWorkspace = "workspace"
)

// Defaults from the access design.
const (
	DefaultHotSetCap      = 512
	DefaultMinScore       = 1.5
	DefaultMaxPrefetchSet = 256
	DefaultRetentionRatio = 0.25
	DefaultModelTTL       = 14 * 24 * time.Hour
	DefaultMaxSnapModels  = 8
	DefaultKeepJournals   = 5

	// DefaultHotSetCapBytes bounds the hot table by bytes. The effective cap is
	// min(this, cacheMaxBytes/4), because a hot set that does not fit the
	// cache only competes with itself.
	DefaultHotSetCapBytes int64 = 32 << 20
)

// Model is what the policy reads. It is derived from journals and replaced
// atomically, so a reader sees an older or newer complete model, never a
// partial one.
type Model struct {
	ModelVersion     int        `json:"model_version"`
	StatVersion      int        `json:"stat_version"`
	FeatureVersion   int        `json:"feature_version"`
	ChunkConfig      string     `json:"chunk_config,omitempty"`
	OriginID         string     `json:"origin_id,omitempty"`
	Scope            string     `json:"scope"`
	WorkspaceID      string     `json:"workspace_id"`
	SnapshotID       string     `json:"snapshot_id"`
	SessionsObserved int        `json:"sessions_observed"`
	UpdatedAt        time.Time  `json:"updated_at"`
	FoldedJournals   []string   `json:"folded_journals"`
	Hot              []HotEntry `json:"hot"`
	Affinity         []Affinity `json:"affinity"`
	Totals           Totals     `json:"totals"`
	Retention        Retention  `json:"retention"`

	// LastReadHashes is the complete read set of the last folded session as
	// 64-bit path hashes, and LastReadSession says which session it belongs to.
	// Gate G1 compares this set with the current session's reads. The hot table
	// cannot stand in for it: the hot table is truncated to the byte cap, so its
	// Jaccard against a larger read set can never reach the gate threshold.
	//
	// Hashes instead of paths keep the model small: 32 768 entries is 256 KiB,
	// and the file is written both per snapshot and per workspace. A collision
	// between two paths would count one shared path extra, which is harmless for
	// a ratio.
	LastReadHashes []uint64 `json:"last_read_hashes,omitempty"`

	// LastReadSet is the pre-hash representation. It is read only to convert an
	// older model and is never written.
	LastReadSet     []string `json:"last_read_set,omitempty"`
	LastReadSession int      `json:"last_read_session,omitempty"`
}

// Retention is the mask a session asked the cache to keep. The next session
// recomputes it and releases what dropped out; a mask that were never rewritten
// would leak pins forever.
type Retention struct {
	CapBytes int64    `json:"cap_bytes"`
	Paths    []string `json:"paths"`
}

// HotEntry is one file the model expects to be read.
//
// Score is derived, never persisted, and never compared across models: a
// reader recomputes it from freq and the session distance. Writing it back
// would freeze a stale decay and would make "keep the statistics, reset the
// weights" impossible to implement correctly.
type HotEntry struct {
	Path         string   `json:"path"`
	OriginID     string   `json:"origin_id,omitempty"`
	Freq         float64  `json:"freq"`
	Score        float64  `json:"score,omitempty"`
	LastSession  int      `json:"last_session"`
	Size         int64    `json:"size"`
	Hash         string   `json:"hash"`
	HotBlocks    []uint32 `json:"hot_blocks,omitempty"`
	ReadSessions int      `json:"read_sessions"`
}

// Affinity is one edge of the "read A then B" table.
type Affinity struct {
	From        string  `json:"from"`
	To          string  `json:"to"`
	Count       int     `json:"count"`
	Sessions    int     `json:"sessions"`
	Prob        float64 `json:"prob"`
	LastSession int     `json:"last_session"`
}

// Totals are the lifetime counters of the model.
type Totals struct {
	Sessions     int   `json:"sessions"`
	Reads        int64 `json:"reads"`
	BytesFetched int64 `json:"bytes_fetched"`

	// HotBytes is the size of the hot set after the byte cap truncated it.
	HotBytes int64 `json:"hot_bytes"`

	// Overlap is the Jaccard overlap of the last two sessions' read sets, and
	// OverlapSessions says how many times it has been observed. Gate G1 needs
	// both: a measured zero is different from no measurement.
	Overlap         float64 `json:"overlap"`
	OverlapSessions int     `json:"overlap_sessions"`

	// PrefetchBytes and PrefetchWasted are the measured volume and the part of
	// it the session never read. Gate G4 divides one by the other. Cold-start
	// traffic has its own counters: it runs through the same pool, but it is a
	// different decision with a different gate.
	PrefetchBytes   int64 `json:"prefetch_bytes"`
	PrefetchWasted  int64 `json:"prefetch_wasted"`
	PrefetchSession int   `json:"prefetch_sessions"`

	ColdBytes    int64 `json:"cold_bytes"`
	ColdWasted   int64 `json:"cold_wasted"`
	ColdSessions int   `json:"cold_sessions"`
}

// stateLayout is the directory layout of one workspace's state.
type stateLayout struct {
	root string
	key  string
}

// newStateLayout builds the layout for a workspace. Every path element is
// derived from a hash, so a workspace name cannot inject a path.
func newStateLayout(root, workspaceID string) (stateLayout, error) {
	if root == "" {
		return stateLayout{}, errors.New("state directory is required")
	}
	return stateLayout{root: root, key: keyOf(workspaceID)}, nil
}

// keyOf returns the 16 hex character key of an identifier.
func keyOf(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

// workspaceDir is the per-workspace directory.
func (l stateLayout) workspaceDir() string {
	return filepath.Join(l.root, "ws-"+l.key)
}

// journalDir holds unfurled journals.
func (l stateLayout) journalDir() string {
	return filepath.Join(l.workspaceDir(), "journals")
}

// journalPath returns the journal of one session.
func (l stateLayout) journalPath(sessionID string) string {
	return filepath.Join(l.journalDir(), "journal-"+secureName(sessionID)+".jsonl")
}

// snapshotModelPath returns the model of one snapshot.
func (l stateLayout) snapshotModelPath(snapshotID string) string {
	return filepath.Join(l.workspaceDir(), "snap-"+keyOf(snapshotID), "model.json")
}

// workspaceModelPath returns the fallback model.
func (l stateLayout) workspaceModelPath() string {
	return filepath.Join(l.workspaceDir(), "ws-model.json")
}

// coldstartPath returns the learned weights of the cold-start heuristic. They
// are per workspace and never leave it.
func (l stateLayout) coldstartPath() string {
	return filepath.Join(l.workspaceDir(), coldstartFileBase+coldstartFileExt)
}

// metricsDir holds per-session metrics files.
func (l stateLayout) metricsDir() string {
	return filepath.Join(l.workspaceDir(), "metrics")
}

// metricsPath returns the metrics file of one session.
func (l stateLayout) metricsPath(sessionID string) string {
	return filepath.Join(l.metricsDir(), secureName(sessionID)+".json")
}

// lockPath is the advisory lock that serializes folding.
func (l stateLayout) lockPath() string {
	return filepath.Join(l.workspaceDir(), ".lock")
}

// secureName keeps a caller supplied identifier from escaping the layout. An
// identifier with anything but letters, digits, dashes, dots, and underscores
// is hashed; normal timestamps pass through.
func secureName(value string) string {
	clean := true
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			clean = false
		}
	}
	if clean && value != "" && value != "." && value != ".." {
		return value
	}
	return "h-" + keyOf(value)
}

// modelState says why a model file was ignored or downgraded. A caller reports
// it; it never changes a read.
type modelState struct {
	// Invalid means a file was present but unusable: a struct version bump, a
	// changed chunk layout, or malformed JSON.
	Invalid bool
	// StatDropped means the counters were written under another definition and
	// were discarded, leaving the identity skeleton only.
	StatDropped bool
	// FeatureReset means the feature table changed, so derived weights must be
	// reset to the universal prior. The statistics stay valid.
	FeatureReset bool
}

// loadModel reads and validates one model file.
//
// The checks run in version order. A changed chunk config invalidates the whole
// file because block indices would point at different bytes. A changed counter
// definition drops the statistics but keeps the identity. A changed feature
// table keeps everything and only asks the cold-start weights to reset. An
// expired workspace model is treated as absent.
func loadModel(path, chunkConfig string, ttl time.Duration, now time.Time, halfLife float64) (*Model, modelState) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, modelState{}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	model := &Model{}
	if err := decoder.Decode(model); err != nil {
		return nil, modelState{Invalid: true}
	}
	state := modelState{}
	if model.ModelVersion != ModelVersion || model.Scope == "" {
		return nil, modelState{Invalid: true}
	}
	if model.ChunkConfig != "" && chunkConfig != "" && model.ChunkConfig != chunkConfig {
		return nil, modelState{Invalid: true}
	}
	if ttl > 0 && !model.UpdatedAt.IsZero() && now.Sub(model.UpdatedAt) > ttl {
		return nil, modelState{}
	}
	if model.StatVersion != StatVersion {
		// The paths are still usable as an identity skeleton, but no counter,
		// no block list and no edge survives: their meaning is unknown.
		model.Hot = nil
		model.Affinity = nil
		model.Totals = Totals{}
		model.Retention = Retention{}
		model.FoldedJournals = nil
		model.LastReadHashes = nil
		model.LastReadSet = nil
		model.LastReadSession = 0
		model.SessionsObserved = 0
		state.StatDropped = true
	}
	if model.FeatureVersion != FeatureVersion {
		state.FeatureReset = true
	}
	// A model written before the read set moved to hashes stores paths. Convert
	// it once so the next overlap uses the same representation.
	if len(model.LastReadHashes) == 0 && len(model.LastReadSet) > 0 {
		paths := make(map[string]struct{}, len(model.LastReadSet))
		for _, path := range model.LastReadSet {
			paths[path] = struct{}{}
		}
		model.LastReadHashes = readHashes(paths)
	}
	model.LastReadSet = nil
	// Score is derived: recompute it from the persisted counters so a plan
	// never uses a value a previous build wrote.
	for i := range model.Hot {
		model.Hot[i].Score = scoreOf(model.Hot[i].Freq, model.SessionsObserved-model.Hot[i].LastSession, halfLife)
	}
	return model, state
}

// scoreOf is the only place the decay half-life applies. It is a pure function
// of persisted counters, so a load, a fold, and a plan agree on the ordering.
func scoreOf(freq float64, deltaSessions int, halfLife float64) float64 {
	if freq <= 0 {
		return 0
	}
	if deltaSessions < 0 {
		deltaSessions = 0
	}
	if halfLife <= 0 {
		halfLife = DefaultDecayHalfLifeSessions
	}
	return freq * math.Pow(0.5, float64(deltaSessions)/halfLife)
}

// maxLastReadSet bounds the persisted read set. 32 768 hashes are 256 KiB; the
// model is written twice (snapshot and workspace), so the pair stays under
// 512 KiB. Past this many reads the overlap is measured on a uniform sample
// rather than on the exact set.
const maxLastReadSet = 32768

// saveModel writes a model atomically. Score is derived, so it is cleared from
// the copy that goes to disk.
func saveModel(path string, model *Model) error {
	if model.UpdatedAt.IsZero() {
		model.UpdatedAt = time.Now().UTC()
	}
	if model.StatVersion == 0 {
		model.StatVersion = StatVersion
	}
	if model.FeatureVersion == 0 {
		model.FeatureVersion = FeatureVersion
	}
	onDisk := *model
	onDisk.Hot = make([]HotEntry, len(model.Hot))
	copy(onDisk.Hot, model.Hot)
	onDisk.LastReadHashes = slices.Clone(model.LastReadHashes)
	onDisk.LastReadSet = nil
	for i := range onDisk.Hot {
		onDisk.Hot[i].Score = 0
	}
	data, err := json.Marshal(&onDisk)
	if err != nil {
		return fmt.Errorf("encode model: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create model directory: %w", err)
	}
	// A model is derived from journals that are still on disk: a crash can lose
	// the newest fold, and the next session folds them again.
	if err := store.WriteAtomicNoSync(path, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return nil
}

// usage is what one session did to one path.
type usage struct {
	read    bool
	written bool
	reads   int
	fetched int64
	blocks  map[uint32]int
}

// sessionSummary is the aggregated usage of one session.
type sessionSummary struct {
	journal    string
	paths      map[string]*usage
	firstReads []string
	reads      int64
	fetched    int64
}

// applyRecord folds one raw record into a summary. It is how loadSummary reads
// journals that an older build wrote as one line per event.
func applyRecord(summary *sessionSummary, seenRead map[string]struct{}, record Record) {
	if record.Err != "" {
		return
	}
	entry := summary.paths[record.Path]
	if entry == nil {
		entry = &usage{blocks: make(map[uint32]int)}
		summary.paths[record.Path] = entry
	}
	switch record.Op {
	case "read", "readat":
		entry.read = true
		entry.reads++
		entry.fetched += record.BytesFetched
		summary.reads++
		summary.fetched += record.BytesFetched
		for _, block := range record.Blocks {
			entry.blocks[block]++
		}
		if _, ok := seenRead[record.Path]; !ok {
			seenRead[record.Path] = struct{}{}
			summary.firstReads = append(summary.firstReads, record.Path)
		}
	case "write", "truncate", "create":
		entry.written = true
	}
}

// loadSummary reads one journal into the summary a fold consumes. It accepts
// both the compact journal and the raw record lines older builds wrote.
//
// A compact journal repeats a path whenever its usage changes; the last line
// wins. A torn last line is skipped: a killed process must not discard the rest.
func loadSummary(path string) (sessionSummary, error) {
	summary := sessionSummary{journal: filepath.Base(path), paths: make(map[string]*usage)}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return summary, nil
		}
		return sessionSummary{}, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	seenRead := make(map[string]struct{})
	first := make(map[string]int)
	legacy := false
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var probe struct {
			V    int    `json:"v"`
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(line, &probe); err != nil {
			continue
		}
		switch {
		case probe.V == JournalVersion && probe.Kind == "usage":
			var usageLine journalUsage
			if err := json.Unmarshal(line, &usageLine); err != nil {
				continue
			}
			entry := &usage{
				read:    usageLine.Reads > 0,
				written: usageLine.Written,
				reads:   usageLine.Reads,
				fetched: usageLine.BytesFetched,
				blocks:  make(map[uint32]int, len(usageLine.Blocks)),
			}
			for _, block := range usageLine.Blocks {
				entry.blocks[block.Index] = block.Count
			}
			summary.paths[usageLine.Path] = entry
			first[usageLine.Path] = usageLine.First
		case probe.V == RecordVersion:
			var record Record
			if err := json.Unmarshal(line, &record); err != nil {
				continue
			}
			legacy = true
			applyRecord(&summary, seenRead, record)
		}
	}
	if err := scanner.Err(); err != nil {
		return summary, err
	}
	if legacy {
		return summary, nil
	}
	// The compact format carries no running totals; the per-path lines hold
	// everything the fold needs.
	summary.reads = 0
	summary.fetched = 0
	for _, entry := range summary.paths {
		summary.reads += int64(entry.reads)
		summary.fetched += entry.fetched
	}
	ordered := make([]string, 0, len(first))
	for path := range first {
		ordered = append(ordered, path)
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if order := cmp.Compare(first[a], first[b]); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})
	for _, path := range ordered {
		if entry := summary.paths[path]; entry != nil && entry.read {
			summary.firstReads = append(summary.firstReads, path)
		}
	}
	return summary, nil
}

// lookupFunc reports the current size and content hash of a path.
type lookupFunc func(path string) (size int64, hash string, ok bool)

// foldParams are the tuning parameters of a fold.
type foldParams struct {
	hotSetCap      int
	hotSetCapBytes int64
	maxAffinity    int
	originID       string

	// halfLife is the configured decay half-life in sessions. Folding derives
	// the score, so the same evidence ranks differently under a different
	// half-life without touching the persisted counters.
	halfLife float64

	// prefetchBytes and prefetchWasted are this session's prefetch volume. The
	// fold adds them to the model so gate G4 can be evaluated from history
	// instead of from the current session alone.
	prefetchBytes  int64
	prefetchWasted int64

	// coldBytes and coldWasted are the cold-start volume, kept apart so H's
	// traffic never enters the prefetch ratio.
	coldBytes  int64
	coldWasted int64
}

// hotCandidate is one path the fold may keep, before the block list and content
// address are built for it. Building those for every read path would dominate a
// bulk fold, so the fold decides which paths survive first.
type hotCandidate struct {
	path         string
	freq         float64
	score        float64
	lastSession  int
	readSessions int
	blocks       map[uint32]int
	previous     *HotEntry
}

// hotHeap keeps the hotSetCap best candidates. Its root is the worst entry that
// still survives, so a new candidate is compared against one entry instead of
// sorting every path the session read.
type hotHeap struct {
	items []hotCandidate
	cap   int
}

// ranksBelow reports whether a ranks after b in the final order.
func (h *hotHeap) ranksBelow(a, b hotCandidate) bool {
	if a.score != b.score {
		return a.score < b.score
	}
	return a.path > b.path
}

// push offers one candidate to the heap.
func (h *hotHeap) push(c hotCandidate) {
	if h.cap <= 0 {
		return
	}
	if len(h.items) < h.cap {
		h.items = append(h.items, c)
		h.up(len(h.items) - 1)
		return
	}
	if h.ranksBelow(c, h.items[0]) {
		return
	}
	h.items[0] = c
	h.down(0)
}

// up restores the heap after an append.
func (h *hotHeap) up(index int) {
	for index > 0 {
		parent := (index - 1) / 2
		if !h.ranksBelow(h.items[index], h.items[parent]) {
			return
		}
		h.items[index], h.items[parent] = h.items[parent], h.items[index]
		index = parent
	}
}

// down restores the heap after the root was replaced.
func (h *hotHeap) down(index int) {
	for {
		left := 2*index + 1
		if left >= len(h.items) {
			return
		}
		worst := left
		if right := left + 1; right < len(h.items) && h.ranksBelow(h.items[right], h.items[left]) {
			worst = right
		}
		if !h.ranksBelow(h.items[worst], h.items[index]) {
			return
		}
		h.items[index], h.items[worst] = h.items[worst], h.items[index]
		index = worst
	}
}

// sorted drains the heap and returns the entries in model order.
func (h *hotHeap) sorted() []hotCandidate {
	kept := make([]hotCandidate, 0, len(h.items))
	for len(h.items) > 0 {
		kept = append(kept, h.items[0])
		last := len(h.items) - 1
		h.items[0] = h.items[last]
		h.items = h.items[:last]
		if last > 0 {
			h.down(0)
		}
	}
	slices.SortFunc(kept, func(a, b hotCandidate) int {
		if order := cmp.Compare(b.score, a.score); order != 0 {
			return order
		}
		return cmp.Compare(a.path, b.path)
	})
	return kept
}

// foldSummary applies one session to the model.
//
// Frequency counts sessions, not reads: reading one file a hundred times is
// still one session of evidence that the file is hot, which keeps a single
// noisy session from dominating the set. Frequency is never decayed here;
// scoreOf applies the half-life when a plan is built, so folding the same
// journal twice cannot decay the same evidence twice.
func foldSummary(model *Model, summary sessionSummary, sessionNumber int, lookup lookupFunc, params foldParams) {
	if params.hotSetCap <= 0 {
		params.hotSetCap = DefaultHotSetCap
	}
	if params.hotSetCapBytes <= 0 {
		params.hotSetCapBytes = DefaultHotSetCapBytes
	}
	if params.maxAffinity <= 0 {
		params.maxAffinity = 2048
	}
	previous := make(map[string]HotEntry, len(model.Hot))
	for _, hot := range model.Hot {
		previous[hot.Path] = hot
	}
	current := make(map[string]struct{}, len(summary.paths))
	for path, used := range summary.paths {
		if used.read {
			current[path] = struct{}{}
		}
	}
	if len(current) == 0 {
		// A session that read nothing says nothing about overlap. Keeping the
		// previous ratio would let G1 judge this session on stale evidence.
		model.Totals.Overlap = 0
		model.Totals.OverlapSessions = 0
		model.LastReadHashes = nil
		model.LastReadSession = sessionNumber
	} else {
		currentHashes := readHashes(current)
		if sessionNumber > 1 && model.LastReadSession == sessionNumber-1 && len(model.LastReadHashes) > 0 {
			model.Totals.Overlap = jaccardHashes(model.LastReadHashes, currentHashes)
			model.Totals.OverlapSessions++
		}
		model.LastReadHashes = currentHashes
		model.LastReadSession = sessionNumber
	}
	// A bulk session reads tens of thousands of paths while the model keeps at
	// most hotSetCap, so the fold keeps a bounded heap of the best candidates
	// instead of sorting every path it saw.
	candidates := &hotHeap{cap: params.hotSetCap}
	for path, used := range summary.paths {
		if !used.read {
			continue
		}
		candidate := hotCandidate{path: path, blocks: used.blocks, lastSession: sessionNumber, readSessions: 1}
		if hot, ok := previous[path]; ok {
			candidate.freq = hot.Freq
			candidate.readSessions = hot.ReadSessions + 1
			delete(previous, path)
		}
		candidate.freq++
		candidate.score = scoreOf(candidate.freq, 0, params.halfLife)
		candidates.push(candidate)
	}
	for _, hot := range previous {
		// Eight half-lives of distance: the entry cannot reach minScore again,
		// so it is dropped instead of being carried forever.
		if sessionNumber-hot.LastSession > 12 {
			continue
		}
		candidate := hotCandidate{
			path:         hot.Path,
			freq:         hot.Freq,
			lastSession:  hot.LastSession,
			readSessions: hot.ReadSessions,
		}
		candidate.previous = &hot
		candidate.score = scoreOf(candidate.freq, sessionNumber-candidate.lastSession, params.halfLife)
		candidates.push(candidate)
	}
	kept := candidates.sorted()
	// Resolve only the entries that survive the count cap and the byte cap. A
	// file that is gone from this snapshot is dropped: a prediction about it
	// can only produce wasted prefetch.
	hot := make([]HotEntry, 0, len(kept))
	var hotBytes int64
	for _, candidate := range kept {
		size, hash, ok := lookup(candidate.path)
		if !ok {
			continue
		}
		// The cap is a byte budget, not a prefix: a large entry that does not
		// fit is skipped so smaller entries behind it still get their chance.
		// Truncating at the first overflow would let one 10 MiB file crowd out
		// every 1 KiB file that scores below it.
		if hotBytes+size > params.hotSetCapBytes {
			continue
		}
		entry := HotEntry{
			Path:         candidate.path,
			OriginID:     params.originID,
			Freq:         candidate.freq,
			LastSession:  candidate.lastSession,
			ReadSessions: candidate.readSessions,
			Size:         size,
			Hash:         hash,
		}
		switch {
		case candidate.blocks != nil:
			entry.HotBlocks = topBlocks(candidate.blocks, 64)
		case candidate.previous != nil:
			entry.HotBlocks = candidate.previous.HotBlocks
		}
		hot = append(hot, entry)
		hotBytes += size
	}
	model.Hot = hot
	foldAffinity(model, summary, sessionNumber, params.maxAffinity)
	model.Totals.Sessions = sessionNumber
	model.Totals.Reads += summary.reads
	model.Totals.BytesFetched += summary.fetched
	model.Totals.HotBytes = hotBytes
	model.Totals.PrefetchBytes += params.prefetchBytes
	model.Totals.PrefetchWasted += params.prefetchWasted
	if params.prefetchBytes > 0 {
		model.Totals.PrefetchSession++
	}
	model.Totals.ColdBytes += params.coldBytes
	model.Totals.ColdWasted += params.coldWasted
	if params.coldBytes > 0 {
		model.Totals.ColdSessions++
	}
}

// readHashes turns a path set into the sorted hash slice the model persists.
// Keeping the smallest hashes when the set is larger than the cap is a
// deterministic uniform sample: two runs that see the same paths store the same
// slice. A capped set makes the next overlap an estimate, which is why the cap
// is far above the read sets the benchmark produces.
func readHashes(paths map[string]struct{}) []uint64 {
	out := make([]uint64, 0, len(paths))
	for path := range paths {
		out = append(out, pathHash(path))
	}
	slices.Sort(out)
	if len(out) > maxLastReadSet {
		out = out[:maxLastReadSet]
	}
	return out
}

// pathHash is the 64-bit identity of a path in the read-set record.
func pathHash(path string) uint64 {
	sum := sha256.Sum256([]byte(path))
	return binary.LittleEndian.Uint64(sum[:8])
}

// jaccardHashes returns the overlap of two sorted hash slices, in [0, 1].
func jaccardHashes(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	var shared int
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] == b[j]:
			shared++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	union := len(a) + len(b) - shared
	if union == 0 {
		return 1
	}
	return float64(shared) / float64(union)
}

// foldAffinity records the edges between consecutive first reads.
func foldAffinity(model *Model, summary sessionSummary, sessionNumber, maxEdges int) {
	if len(summary.firstReads) < 2 {
		return
	}
	type key struct {
		from, to string
	}
	edges := make(map[key]Affinity, len(model.Affinity))
	for _, edge := range model.Affinity {
		edges[key{edge.From, edge.To}] = edge
	}
	for i := 0; i+1 < len(summary.firstReads); i++ {
		from, to := summary.firstReads[i], summary.firstReads[i+1]
		if from == to {
			continue
		}
		index := key{from, to}
		edge := edges[index]
		edge.From, edge.To = from, to
		edge.Count++
		edge.Sessions++
		edge.LastSession = sessionNumber
		edges[index] = edge
	}
	outgoing := make(map[string]int, len(edges))
	for _, edge := range edges {
		outgoing[edge.From] += edge.Count
	}
	kept := make([]Affinity, 0, len(edges))
	for _, edge := range edges {
		// An edge seen once is evidence; it is kept for one more session so a
		// pattern can reach two occurrences. Pruning every single occurrence
		// would make that impossible.
		if edge.Count < 2 && sessionNumber-edge.LastSession > 1 {
			continue
		}
		if total := outgoing[edge.From]; total > 0 {
			edge.Prob = float64(edge.Count) / float64(total)
		}
		kept = append(kept, edge)
	}
	slices.SortFunc(kept, func(a, b Affinity) int {
		if order := cmp.Compare(b.Count, a.Count); order != 0 {
			return order
		}
		if order := cmp.Compare(a.From, b.From); order != 0 {
			return order
		}
		return cmp.Compare(a.To, b.To)
	})
	perSource := make(map[string]int, len(kept))
	final := kept[:0]
	for _, edge := range kept {
		if perSource[edge.From] >= 4 {
			continue
		}
		perSource[edge.From]++
		final = append(final, edge)
	}
	if len(final) > maxEdges {
		final = final[:maxEdges]
	}
	model.Affinity = final
}

// topBlocks returns the n most frequently read block indices, ascending.
func topBlocks(counts map[uint32]int, n int) []uint32 {
	if len(counts) == 0 {
		return nil
	}
	type pair struct {
		index uint32
		count int
	}
	pairs := make([]pair, 0, len(counts))
	for index, count := range counts {
		pairs = append(pairs, pair{index, count})
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		if order := cmp.Compare(b.count, a.count); order != 0 {
			return order
		}
		return cmp.Compare(a.index, b.index)
	})
	if len(pairs) > n {
		pairs = pairs[:n]
	}
	out := make([]uint32, len(pairs))
	for i, item := range pairs {
		out[i] = item.index
	}
	slices.Sort(out)
	return out
}

// pruneSnapModels deletes old snapshot models of a workspace, keeping the most
// recently modified ones. A snapshot model has no TTL: it describes exactly one
// content-addressed snapshot, so keeping it cannot go stale.
func pruneSnapModels(layout stateLayout, keep int) {
	entries, err := os.ReadDir(layout.workspaceDir())
	if err != nil {
		return
	}
	type candidate struct {
		path string
		mod  time.Time
	}
	var models []candidate
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "snap-") {
			continue
		}
		path := filepath.Join(layout.workspaceDir(), entry.Name(), "model.json")
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		models = append(models, candidate{path: path, mod: info.ModTime()})
	}
	slices.SortFunc(models, func(a, b candidate) int { return b.mod.Compare(a.mod) })
	for i, model := range models {
		if i >= keep {
			_ = os.Remove(model.path)
		}
	}
}
