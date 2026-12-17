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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// ModelVersion is the schema version of model.json.
const ModelVersion = 1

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
	DefaultDecay          = 0.7
	DefaultMinScore       = 1.5
	DefaultMaxPrefetchSet = 256
	DefaultRetentionRatio = 0.25
	DefaultModelTTL       = 14 * 24 * time.Hour
	DefaultMaxSnapModels  = 8
	DefaultKeepJournals   = 5
)

// Model is what the policy reads. It is derived from journals and replaced
// atomically, so a reader sees an older or newer complete model, never a
// partial one.
type Model struct {
	ModelVersion     int        `json:"model_version"`
	Scope            string     `json:"scope"`
	WorkspaceID      string     `json:"workspace_id"`
	SnapshotID       string     `json:"snapshot_id"`
	SessionsObserved int        `json:"sessions_observed"`
	UpdatedAt        time.Time  `json:"updated_at"`
	FoldedJournals   []string   `json:"folded_journals"`
	Hot              []HotEntry `json:"hot"`
	Affinity         []Affinity `json:"affinity"`
	Totals           Totals     `json:"totals"`
}

// HotEntry is one file the model expects to be read.
type HotEntry struct {
	Path         string   `json:"path"`
	Freq         float64  `json:"freq"`
	Score        float64  `json:"score"`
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

// snapshotDir returns the directory holding one snapshot's model.
func (l stateLayout) snapshotDir(snapshotID string) string {
	return filepath.Join(l.workspaceDir(), "snap-"+keyOf(snapshotID))
}

// workspaceModelPath returns the fallback model.
func (l stateLayout) workspaceModelPath() string {
	return filepath.Join(l.workspaceDir(), "ws-model.json")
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

// loadModel reads and validates one model file. A missing file, an unknown
// version, or malformed JSON all mean "no model": the session starts cold
// instead of failing.
func loadModel(path string) (*Model, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	model := &Model{}
	if err := decoder.Decode(model); err != nil {
		return nil, true
	}
	if model.ModelVersion != ModelVersion || model.Scope == "" {
		return nil, true
	}
	return model, false
}

// saveModel writes a model atomically.
func saveModel(path string, model *Model) error {
	if model.UpdatedAt.IsZero() {
		model.UpdatedAt = time.Now().UTC()
	}
	data, err := json.Marshal(model)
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
	hotSetCap   int
	decay       float64
	maxAffinity int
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
	if !h.ranksBelow(c, h.items[0]) {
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
// noisy session from dominating the set.
func foldSummary(model *Model, summary sessionSummary, sessionNumber int, lookup lookupFunc, params foldParams) {
	if params.hotSetCap <= 0 {
		params.hotSetCap = DefaultHotSetCap
	}
	if params.decay <= 0 || params.decay >= 1 {
		params.decay = DefaultDecay
	}
	if params.maxAffinity <= 0 {
		params.maxAffinity = 2048
	}
	previous := make(map[string]HotEntry, len(model.Hot))
	for _, hot := range model.Hot {
		hot.Freq *= params.decay
		previous[hot.Path] = hot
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
		candidate.score = candidate.freq * recency(candidate.lastSession, sessionNumber)
		candidates.push(candidate)
	}
	for _, hot := range previous {
		if hot.Freq < 0.3 || sessionNumber-hot.LastSession > 3 {
			continue
		}
		candidate := hotCandidate{
			path:         hot.Path,
			freq:         hot.Freq,
			lastSession:  hot.LastSession,
			readSessions: hot.ReadSessions,
		}
		candidate.previous = &hot
		candidate.score = candidate.freq * recency(candidate.lastSession, sessionNumber)
		candidates.push(candidate)
	}
	kept := candidates.sorted()
	// Resolve only the entries that survive the cap. A file that is gone from
	// this snapshot is dropped: a prediction about it can only produce wasted
	// prefetch.
	hot := make([]HotEntry, 0, len(kept))
	for _, candidate := range kept {
		entry := HotEntry{
			Path:         candidate.path,
			Freq:         candidate.freq,
			Score:        candidate.score,
			LastSession:  candidate.lastSession,
			ReadSessions: candidate.readSessions,
		}
		switch {
		case candidate.blocks != nil:
			entry.HotBlocks = topBlocks(candidate.blocks, 64)
		case candidate.previous != nil:
			entry.HotBlocks = candidate.previous.HotBlocks
		}
		size, hash, ok := lookup(candidate.path)
		if !ok {
			continue
		}
		entry.Size = size
		entry.Hash = hash
		hot = append(hot, entry)
	}
	model.Hot = hot
	foldAffinity(model, summary, sessionNumber, params.maxAffinity)
	model.Totals.Sessions = sessionNumber
	model.Totals.Reads += summary.reads
	model.Totals.BytesFetched += summary.fetched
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

// recency weights an entry seen in the previous session fully and older ones
// less, so a stale hot set decays out of the plan.
func recency(lastSession, current int) float64 {
	if lastSession >= current-1 {
		return 1.0
	}
	return 0.8
}

// pruneSnapModels deletes old snapshot models of a workspace, keeping the most
// recently modified ones. It also removes models older than ttl.
func pruneSnapModels(layout stateLayout, keep int, ttl time.Duration, now time.Time) {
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
		if i >= keep || now.Sub(model.mod) > ttl {
			_ = os.Remove(model.path)
		}
	}
}
