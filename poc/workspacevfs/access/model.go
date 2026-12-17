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
	data, err := json.MarshalIndent(model, "", "  ")
	if err != nil {
		return fmt.Errorf("encode model: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create model directory: %w", err)
	}
	if err := store.WriteAtomic(path, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return nil
}

// usage is what one session did to one path.
type usage struct {
	read    bool
	written bool
	reads   int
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

// summarize folds one journal's records into path usage and first-read order.
func summarize(journal string, records []Record) sessionSummary {
	summary := sessionSummary{journal: journal, paths: make(map[string]*usage)}
	seenRead := make(map[string]struct{})
	for _, record := range records {
		if record.Err != "" {
			continue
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
	return summary
}

// lookupFunc reports the current size and content hash of a path.
type lookupFunc func(path string) (size int64, hash string, ok bool)

// foldParams are the tuning parameters of a fold.
type foldParams struct {
	hotSetCap   int
	decay       float64
	maxAffinity int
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
	entries := make(map[string]HotEntry, len(model.Hot))
	for _, hot := range model.Hot {
		hot.Freq *= params.decay
		entries[hot.Path] = hot
	}
	for path, used := range summary.paths {
		if !used.read {
			continue
		}
		size, hash, ok := lookup(path)
		if !ok {
			// The file is gone from this snapshot; a prediction about it can
			// only produce wasted prefetch.
			delete(entries, path)
			continue
		}
		hot, exists := entries[path]
		if !exists {
			hot = HotEntry{Path: path}
		}
		hot.Freq++
		hot.LastSession = sessionNumber
		hot.ReadSessions++
		hot.Size = size
		hot.Hash = hash
		hot.HotBlocks = topBlocks(used.blocks, 64)
		entries[path] = hot
	}
	kept := make([]HotEntry, 0, len(entries))
	for _, hot := range entries {
		if hot.Freq < 0.3 || sessionNumber-hot.LastSession > 3 {
			continue
		}
		hot.Score = hot.Freq * recency(hot.LastSession, sessionNumber)
		kept = append(kept, hot)
	}
	slices.SortFunc(kept, func(a, b HotEntry) int {
		if order := cmp.Compare(b.Score, a.Score); order != 0 {
			return order
		}
		return cmp.Compare(a.Path, b.Path)
	})
	if len(kept) > params.hotSetCap {
		kept = kept[:params.hotSetCap]
	}
	model.Hot = kept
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
