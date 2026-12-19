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
	"encoding/json"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// The cold-start heuristic. It runs when a snapshot has no exact model, scores
// the files it can see from metadata alone, and either fetches the best few
// (mode on) or just records what it would have done (mode shadow, the default).
// It never guesses a repository's file names: the only priors are the generic
// token tables in tokens.go and per-workspace learned weights.
const (
	coldstartFileBase = "coldstart"
	coldstartFileExt  = ".json"

	// coldBudgetMax bounds one plan. The budget is also capped at cacheMax/8 so
	// a plan cannot evict what it just fetched.
	coldBudgetMax int64 = 4 << 20

	coldMaxFiles   = 64
	coldMaxOps     = 200
	coldPerFileCap = 1 << 20
	coldMaxDirs    = 64
	coldMaxDepth   = 2

	// coldEta is the learning rate, and the clamp keeps one repository from
	// dragging the weights away from the universal prior.
	coldEta       = 0.05
	coldWeightMin = 0.2
	coldWeightMax = 5.0

	// coldPenaltyMin and coldPenaltyMax bound the exclude feature. It stays
	// negative: a path under vendor/ or node_modules must never gain score.
	coldPenaltyMin = -5.0
	coldPenaltyMax = -0.2
	coldNormalize  = 5
	coldRollbackAt = 3

	// coldSizeTarget is the file size the size feature considers ideal.
	coldSizeTarget = 64 << 10
)

// Names of the nine features. The strings are the keys of the persisted weight
// table, so they are also the schema.
const (
	coldManifest   = "manifest"
	coldRootDist   = "root_dist"
	coldEntryToken = "entry_token"
	coldDirToken   = "dir_token"
	coldSize       = "size"
	coldRecency    = "recency"
	coldLangFit    = "lang_fit"
	coldPenalty    = "penalty"
	coldHistory    = "history"
)

// coldWeights is the linear model. It is learned per workspace and never
// travels with a model exchange.
type coldWeights struct {
	Manifest   float64 `json:"manifest"`
	RootDist   float64 `json:"root_dist"`
	EntryToken float64 `json:"entry_token"`
	DirToken   float64 `json:"dir_token"`
	Size       float64 `json:"size"`
	Recency    float64 `json:"recency"`
	LangFit    float64 `json:"lang_fit"`
	Penalty    float64 `json:"penalty"`
	History    float64 `json:"history"`
}

// universalPrior is the starting point for every workspace. It comes from the
// design, not from any repository.
func universalPrior() coldWeights {
	return coldWeights{
		Manifest:   3.0,
		RootDist:   1.5,
		EntryToken: 1.5,
		DirToken:   1.0,
		Size:       0.8,
		Recency:    1.2,
		LangFit:    1.0,
		Penalty:    -1.0,
		History:    2.0,
	}
}

func (w coldWeights) get(name string) float64 {
	switch name {
	case coldManifest:
		return w.Manifest
	case coldRootDist:
		return w.RootDist
	case coldEntryToken:
		return w.EntryToken
	case coldDirToken:
		return w.DirToken
	case coldSize:
		return w.Size
	case coldRecency:
		return w.Recency
	case coldLangFit:
		return w.LangFit
	case coldPenalty:
		return w.Penalty
	case coldHistory:
		return w.History
	default:
		return 0
	}
}

func (w *coldWeights) set(name string, value float64) {
	switch name {
	case coldManifest:
		w.Manifest = value
	case coldRootDist:
		w.RootDist = value
	case coldEntryToken:
		w.EntryToken = value
	case coldDirToken:
		w.DirToken = value
	case coldSize:
		w.Size = value
	case coldRecency:
		w.Recency = value
	case coldLangFit:
		w.LangFit = value
	case coldPenalty:
		w.Penalty = value
	case coldHistory:
		w.History = value
	}
}

// clamp keeps every weight inside the documented bounds. The penalty is a
// negative feature: clamping it to the positive interval would turn "this path
// looks like vendor code" into a bonus, so it keeps its own negative interval.
func (w coldWeights) clamp() coldWeights {
	for _, name := range coldFeatureNames {
		low, high := coldWeightMin, coldWeightMax
		if name == coldPenalty {
			low, high = coldPenaltyMin, coldPenaltyMax
		}
		value := w.get(name)
		if value > high {
			value = high
		}
		if value < low {
			value = low
		}
		w.set(name, value)
	}
	return w
}

// sumAbs is the denominator of the periodic normalization.
func (w coldWeights) sumAbs() float64 {
	var total float64
	for _, name := range coldFeatureNames {
		total += math.Abs(w.get(name))
	}
	return total
}

// normalized rescales the weights so their absolute sum is ten. Without it a
// long series of positive updates would inflate every weight and the scores
// would stop being comparable with minScore.
func (w coldWeights) normalized() coldWeights {
	total := w.sumAbs()
	if total == 0 {
		return w
	}
	for _, name := range coldFeatureNames {
		w.set(name, w.get(name)/total*10)
	}
	return w
}

// coldFeatureNames is the fixed evaluation order. It keeps learning and
// normalization deterministic.
var coldFeatureNames = []string{
	coldManifest, coldRootDist, coldEntryToken, coldDirToken, coldSize,
	coldRecency, coldLangFit, coldPenalty, coldHistory,
}

// coldStat is the diagnostic counter of one feature.
type coldStat struct {
	Plans  int `json:"plans"`
	Hits   int `json:"hits"`
	Wasted int `json:"wasted"`
}

// coldState is the persisted per-workspace state.
type coldState struct {
	V                int                 `json:"v"`
	FeatureVersion   int                 `json:"feature_version"`
	Weights          coldWeights         `json:"weights"`
	WeightsPrev      *coldWeights        `json:"weights_prev,omitempty"`
	Stats            map[string]coldStat `json:"stats,omitempty"`
	SessionsObserved int                 `json:"sessions_observed"`
	LastHitRatio     float64             `json:"last_coldstart_hit_ratio"`
	DropStreak       int                 `json:"drop_streak,omitempty"`
}

// coldFile is one metadata record the walk collected.
type coldFile struct {
	path    string
	depth   int
	size    int64
	modTime time.Time
}

// coldScored is one scored candidate before truncation.
type coldScored struct {
	path     string
	score    float64
	depth    int
	size     int64
	features []coldFeatureValue
}

// coldFeatureValue is one feature's value for one file, kept so learning can
// apply the same x_i the score used.
type coldFeatureValue struct {
	Name  string  `json:"name"`
	Value float64 `json:"x"`
}

// coldPlanItem is one entry of a cold-start plan. The JSON form is the shadow
// judgement record: it says what was planned, and after settlement, what was
// read.
type coldPlanItem struct {
	Path     string             `json:"path"`
	Score    float64            `json:"score"`
	Bytes    int64              `json:"bytes"`
	Blocks   []uint32           `json:"blocks,omitempty"`
	Depth    int                `json:"depth"`
	Features []coldFeatureValue `json:"features"`
	Hit      bool               `json:"hit"`
}

// coldReport is the file a shadow session writes next to its metrics.
type coldReport struct {
	SessionID   string         `json:"sessionID"`
	Mode        string         `json:"mode"`
	Plan        []coldPlanItem `json:"plan"`
	HitFiles    int            `json:"hitFiles"`
	WastedBytes int64          `json:"wastedBytes"`
	Truncated   bool           `json:"truncated"`
	Gate        string         `json:"gate,omitempty"`
}

// loadColdState reads the learned weights. A missing or unreadable file starts
// from the universal prior, and a feature version change resets the weights
// while keeping the diagnostic counters.
func loadColdState(path string) (*coldState, bool) {
	state := &coldState{V: 1, FeatureVersion: coldFeatureVersion, Weights: universalPrior()}
	data, err := os.ReadFile(path)
	if err != nil {
		return state, false
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(state); err != nil {
		fresh := &coldState{V: 1, FeatureVersion: coldFeatureVersion, Weights: universalPrior()}
		return fresh, true
	}
	if state.V != 1 {
		fresh := &coldState{V: 1, FeatureVersion: coldFeatureVersion, Weights: universalPrior()}
		return fresh, true
	}
	if state.FeatureVersion != coldFeatureVersion {
		// The weights describe a feature table that no longer exists. The
		// counters stay useful as diagnostics.
		state.FeatureVersion = coldFeatureVersion
		state.Weights = universalPrior()
		state.WeightsPrev = nil
		state.DropStreak = 0
		return state, false
	}
	if state.Stats == nil {
		state.Stats = make(map[string]coldStat)
	}
	return state, false
}

// saveColdState writes the state atomically.
func saveColdState(file string, state *coldState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return store.WriteAtomicNoSync(file, append(data, '\n'), 0o644)
}

// buildColdstart scores a plan from metadata and, in mode on, starts fetching
// it. It never runs when an exact snapshot model exists.
func (s *Session) buildColdstart(ctx context.Context) {
	state, _ := loadColdState(s.layout.coldstartPath())
	s.cold = state
	var (
		files []coldFile
		err   error
	)
	if batch, ok := s.core.(BatchLister); ok {
		files = s.collectTreeBatch(ctx, batch)
	} else {
		lister, ok := s.core.(Lister)
		if !ok {
			s.coldGated = append(s.coldGated, "no_lister")
			return
		}
		files, err = s.collectTree(ctx, lister)
	}
	if err != nil || len(files) == 0 {
		return
	}
	scored := s.scoreColdFiles(files)
	budget := coldBudgetMax
	if s.cfg.CacheMaxBytes > 0 {
		budget = min(budget, s.cfg.CacheMaxBytes/8)
	}
	chunk := int64(1 << 20)
	if source, ok := s.core.(chunkSizer); ok && source.ChunkSize() > 0 {
		chunk = source.ChunkSize()
	}
	var (
		items     []coldPlanItem
		bytes     int64
		ops       int
		truncated bool
	)
	for _, candidate := range scored {
		if len(items) >= coldMaxFiles {
			truncated = true
			break
		}
		item := coldPlanItem{
			Path:     candidate.path,
			Score:    candidate.score,
			Depth:    candidate.depth,
			Features: candidate.features,
		}
		item.Bytes, item.Blocks = coldFetchShape(candidate.size, chunk)
		if item.Bytes == 0 {
			continue
		}
		itemOps := max(1, int((item.Bytes+chunk-1)/chunk))
		if len(item.Blocks) > 0 {
			itemOps = len(item.Blocks)
		}
		if bytes+item.Bytes > budget || ops+itemOps > coldMaxOps {
			truncated = true
			continue
		}
		items = append(items, item)
		bytes += item.Bytes
		ops += itemOps
	}
	s.coldPlan = items
	s.coldTrunc = truncated
	if s.cfg.Coldstart != ColdstartOn || len(items) == 0 {
		return
	}
	if gates := s.coldGate(bytes); len(gates) > 0 {
		s.coldGated = append(s.coldGated, gates...)
		return
	}
	if s.cfg.Mode != ModeAuto {
		return
	}
	pool := s.ensurePool(ctx)
	for _, item := range items {
		pool.enqueueWithin(prefetchJob{path: item.Path, blocks: item.Blocks, bytes: item.Bytes, grade: 2}, budget)
	}
}

// coldGate applies the prefetch gates that make sense without history. G1 needs
// two sessions and does not apply here; G2, G3, and G4 do.
func (s *Session) coldGate(planBytes int64) []string {
	var failed []string
	switch {
	case s.cfg.CacheMaxBytes <= 0:
		failed = append(failed, "cold_g2_unknown_cache")
	case s.cfg.CacheMaxBytes < 2*planBytes:
		failed = append(failed, "cold_g2_cache_fit")
	}
	switch {
	case s.cfg.CacheMaxBytes <= 0:
		failed = append(failed, "cold_g3_unknown_cache")
	case planBytes > s.cfg.CacheMaxBytes/8:
		failed = append(failed, "cold_g3_budget")
	}
	if s.model != nil && s.model.Totals.ColdSessions > 0 && s.model.Totals.ColdBytes > 0 {
		if ratio := float64(s.model.Totals.ColdWasted) / float64(s.model.Totals.ColdBytes); ratio > 0.20 {
			failed = append(failed, "cold_g4_waste")
		}
	}
	return failed
}

// collectTreeBatch is collectTree with one batched listing per level. The two
// levels are still the same; only the round trips overlap. It exists because
// listing a few hundred small directories one at a time dominated Start.
func (s *Session) collectTreeBatch(ctx context.Context, lister BatchLister) []coldFile {
	frontier := []string{""}
	listed := 0
	var files []coldFile
	for depth := 0; depth <= coldMaxDepth && len(frontier) > 0; depth++ {
		if remaining := coldMaxDirs - listed; remaining <= 0 {
			break
		} else if len(frontier) > remaining {
			frontier = frontier[:remaining]
		}
		entries, errs := lister.ListMany(ctx, frontier)
		if len(entries) != len(frontier) || len(errs) != len(frontier) {
			return files
		}
		var next []string
		for i, dir := range frontier {
			listed++
			if errs[i] != nil {
				continue
			}
			for _, entry := range entries[i] {
				if entry.IsDir {
					if depth < coldMaxDepth {
						next = append(next, joinName(dir, entry.Name))
					}
					continue
				}
				files = append(files, coldFile{
					path:    joinName(dir, entry.Name),
					depth:   depth,
					size:    entry.Size,
					modTime: entry.ModTime,
				})
			}
		}
		frontier = next
	}
	return files
}

// collectTree lists the root, its direct children, and their children. That is
// two levels, not one: the walk queues directories at depth < coldMaxDepth and
// keeps files at depth <= coldMaxDepth. Directory metadata is nearly free
// compared with content, and the plan never needs to descend further.
// It runs only for a core that cannot report its decoded tree.
func (s *Session) collectTree(ctx context.Context, lister Lister) ([]coldFile, error) {
	dirs := []string{""}
	listed := 0
	var files []coldFile
	for index := 0; index < len(dirs) && listed < coldMaxDirs; index++ {
		dir := dirs[index]
		entries, err := lister.List(ctx, dir)
		if err != nil {
			continue
		}
		listed++
		depth := 0
		if dir != "" {
			depth = strings.Count(dir, "/") + 1
		}
		for _, entry := range entries {
			child := joinName(dir, entry.Name)
			if entry.IsDir {
				if depth < coldMaxDepth {
					dirs = append(dirs, child)
				}
				continue
			}
			if depth > coldMaxDepth {
				continue
			}
			files = append(files, coldFile{path: child, depth: depth, size: entry.Size, modTime: entry.ModTime})
		}
	}
	return files, nil
}

// scoreColdFiles turns metadata into the nine-feature score and sorts it.
// Ordering is score descending, then path ascending, so two processes that see
// the same tree plan the same files.
func (s *Session) scoreColdFiles(files []coldFile) []coldScored {
	language := detectLanguage(coldPaths(files))
	// Recency is a percentile: 0 is the newest file in the tree.
	order := make([]int, len(files))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		if files[order[a]].modTime.Equal(files[order[b]].modTime) {
			return files[order[a]].path < files[order[b]].path
		}
		return files[order[a]].modTime.After(files[order[b]].modTime)
	})
	rank := make(map[string]float64, len(files))
	for position, index := range order {
		if len(files) == 1 {
			rank[files[index].path] = 0
			continue
		}
		rank[files[index].path] = float64(position) / float64(len(files)-1)
	}
	history := make(map[string]float64)
	var historyMax float64
	if s.model != nil {
		for _, hot := range s.model.Hot {
			history[hot.Path] = hot.Score
			historyMax = max(historyMax, hot.Score)
		}
	}
	out := make([]coldScored, 0, len(files))
	for _, file := range files {
		base := path.Base(file.path)
		parent := path.Base(path.Dir(file.path))
		if parent == "." {
			parent = ""
		}
		values := []coldFeatureValue{
			{coldManifest, boolFeature(matchesToken(base, manifestTokens))},
			{coldRootDist, 1 / (1 + float64(file.depth))},
			{coldEntryToken, boolFeature(matchesToken(stripExtension(base), entryTokens))},
			{coldDirToken, boolFeature(parent != "" && matchesToken(parent, dirTokens))},
			{coldSize, sizeFeature(file.size)},
			{coldRecency, 1 - rank[file.path]},
			{coldLangFit, boolFeature(language != "" && languageOfName(base) == language)},
			{coldPenalty, boolFeature(hasTokenElement(file.path, excludeTokens))},
			{coldHistory, historyFraction(history[file.path], historyMax)},
		}
		score := 0.0
		for _, value := range values {
			score += s.coldWeights().get(value.Name) * value.Value
		}
		out = append(out, coldScored{
			path:     file.path,
			score:    math.Round(score*1000) / 1000,
			depth:    file.depth,
			size:     file.size,
			features: values,
		})
	}
	slices.SortFunc(out, func(a, b coldScored) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.path, b.path)
	})
	return out
}

// coldWeights returns the weights in force, or the universal prior.
func (s *Session) coldWeights() coldWeights {
	if s.cold != nil {
		return s.cold.Weights
	}
	return universalPrior()
}

// coldFetchShape returns the bytes and block indices one plan entry fetches. A
// file up to the per-file cap is fetched whole; a larger file contributes at
// most eight leading blocks within the cap.
func coldFetchShape(size, chunk int64) (int64, []uint32) {
	if size <= 0 {
		return 0, nil
	}
	if size <= coldPerFileCap {
		return size, nil
	}
	if chunk <= 0 {
		chunk = 1 << 20
	}
	count := max(1, min(8, int(coldPerFileCap/chunk)))
	blocks := make([]uint32, 0, count)
	for i := 0; i < count; i++ {
		blocks = append(blocks, uint32(i))
	}
	return min(size, chunk*int64(count)), blocks
}

func coldPaths(files []coldFile) []string {
	out := make([]string, len(files))
	for i, file := range files {
		out[i] = file.path
	}
	return out
}

func boolFeature(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

// sizeFeature prefers files at or below the target size.
func sizeFeature(size int64) float64 {
	if size <= 0 {
		return 1
	}
	return math.Min(1, float64(coldSizeTarget)/float64(size))
}

// historyFraction normalizes a model score into [0, 1].
func historyFraction(score, maximum float64) float64 {
	if maximum <= 0 || score <= 0 {
		return 0
	}
	return math.Min(1, score/maximum)
}

func stripExtension(name string) string {
	ext := path.Ext(name)
	if ext == "" {
		return name
	}
	return strings.TrimSuffix(name, ext)
}

// hasTokenElement reports whether any element of a path matches a token.
func hasTokenElement(p string, tokens []string) bool {
	for _, element := range strings.Split(p, "/") {
		if matchesToken(element, tokens) {
			return true
		}
	}
	return false
}

// joinName joins a directory and a name, treating empty as the root.
func joinName(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// settleColdstart applies the session's outcome to the learned weights and
// writes the shadow judgement record. It runs under the same advisory lock as
// folding, so two sessions cannot interleave their updates.
func (s *Session) settleColdstart(ctx context.Context) {
	if s.cold == nil || len(s.coldPlan) == 0 || s.coldSettled {
		return
	}
	s.coldSettled = true
	s.mu.Lock()
	for i := range s.coldPlan {
		_, s.coldPlan[i].Hit = s.read[s.coldPlan[i].Path]
	}
	plan := slices.Clone(s.coldPlan)
	s.mu.Unlock()
	s.writeColdstartReport(plan)
	release, ok := acquireLock(s.layout.lockPath(), 2*time.Second)
	if !ok {
		return
	}
	defer release()
	state, _ := loadColdState(s.layout.coldstartPath())
	updateColdWeights(state, plan)
	_ = saveColdState(s.layout.coldstartPath(), state)
}

// updateColdWeights applies one session's outcome to the weights. It is a pure
// state update so a test can drive the learning rules without a file system.
//
// A feature is updated once per planned file, by its own value, so a feature
// that fired for a file the session never read loses weight and one that fired
// for a file it read gains it.
func updateColdWeights(state *coldState, plan []coldPlanItem) {
	if state.Stats == nil {
		state.Stats = make(map[string]coldStat)
	}
	hits := 0
	for _, item := range plan {
		if item.Hit {
			hits++
		}
	}
	ratio := 0.0
	if len(plan) > 0 {
		ratio = float64(hits) / float64(len(plan))
	}
	previous := state.Weights
	state.WeightsPrev = &previous
	for _, item := range plan {
		gradient := -1.0
		if item.Hit {
			gradient = 1.0
		}
		for _, feature := range item.Features {
			if feature.Value == 0 {
				continue
			}
			stat := state.Stats[feature.Name]
			stat.Plans++
			if item.Hit {
				stat.Hits++
			} else {
				stat.Wasted++
			}
			state.Stats[feature.Name] = stat
			state.Weights.set(feature.Name, state.Weights.get(feature.Name)+coldEta*gradient*feature.Value)
		}
	}
	state.Weights = state.Weights.clamp()
	state.SessionsObserved++
	if state.SessionsObserved%coldNormalize == 0 {
		state.Weights = state.Weights.normalized().clamp()
	}
	switch {
	case state.SessionsObserved > 1 && ratio < state.LastHitRatio:
		state.DropStreak++
	default:
		state.DropStreak = 0
	}
	if state.DropStreak >= coldRollbackAt && state.WeightsPrev != nil {
		state.Weights = *state.WeightsPrev
		state.DropStreak = 0
	}
	state.LastHitRatio = ratio
}

// writeColdstartReport records what the plan would have fetched and which of
// those files the session actually read. It is the evidence a shadow run
// exists to collect.
func (s *Session) writeColdstartReport(plan []coldPlanItem) {
	if !s.state || s.cfg.Coldstart == ColdstartOff {
		return
	}
	report := coldReport{
		SessionID: s.rec.cfg.SessionID,
		Mode:      string(s.cfg.Coldstart),
		Plan:      plan,
		Truncated: s.coldTrunc,
		Gate:      strings.Join(s.coldGated, ","),
	}
	for _, item := range plan {
		if item.Hit {
			report.HitFiles++
		} else {
			report.WastedBytes += item.Bytes
		}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return
	}
	dir := s.layout.coldstartDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = store.WriteAtomicNoSync(path.Join(dir, "cold-"+secureName(s.rec.cfg.SessionID)+coldstartFileExt), append(data, '\n'), 0o644)
}

// coldstartDir holds the per-session judgement records.
func (l stateLayout) coldstartDir() string {
	return path.Join(l.workspaceDir(), "coldstart")
}
