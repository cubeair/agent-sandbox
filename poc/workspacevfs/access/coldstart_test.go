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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// fakeTree adds directory metadata to the fake core. A cold-start plan reads
// nothing but names, sizes, and times, so this is all a plan can see.
type fakeTree struct {
	*fakeCore
	dirs  map[string][]ListEntry
	chunk int64
}

// List reports one directory of the fake tree.
func (f fakeTree) List(_ context.Context, dir string) ([]ListEntry, error) {
	entries, ok := f.dirs[dir]
	if !ok {
		return nil, os.ErrNotExist
	}
	return entries, nil
}

// ChunkSize reports the block size the plan should assume.
func (f fakeTree) ChunkSize() int64 { return f.chunk }

// ChunkConfig identifies the block layout.
func (f fakeTree) ChunkConfig() string { return "1048576/65536" }

// retentionOf returns a copy of the retention grades the core was told.
func (c *fakeCore) retentionOf() map[string]uint8 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]uint8, len(c.retention))
	for path, grade := range c.retention {
		out[path] = grade
	}
	return out
}

// flatTree builds a root directory with the given files.
func flatTree(files map[string]int64) fakeTree {
	core := newFakeCore(files)
	entries := make([]ListEntry, 0, len(files))
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for path, size := range files {
		entries = append(entries, ListEntry{Path: path, Name: path, Size: size, ModTime: now})
	}
	slices.SortFunc(entries, func(a, b ListEntry) int { return strings.Compare(a.Name, b.Name) })
	return fakeTree{fakeCore: core, dirs: map[string][]ListEntry{"": entries}, chunk: 1 << 20}
}

func TestColdstartPlanIsDeterministicAndShadowFetchesNothing(t *testing.T) {
	stateDir := t.TempDir()
	core := flatTree(map[string]int64{
		"make":      4096,
		"main.go":   8192,
		"helper.go": 2048,
		"notes.txt": 1024,
	})
	tune := func(cfg *Config) {
		cfg.CacheMaxBytes = 512 << 20
		cfg.Coldstart = ColdstartShadow
	}
	first := newSession(t, stateDir, ModeDryRun, core, tune)
	second := newSession(t, stateDir, ModeDryRun, core, tune)
	if len(first.coldPlan) == 0 {
		t.Fatal("shadow mode produced no plan")
	}
	if got := core.attemptCount(); got != 0 {
		t.Fatalf("shadow mode fetched %d times", got)
	}
	if !slices.EqualFunc(first.coldPlan, second.coldPlan, func(a, b coldPlanItem) bool {
		return a.Path == b.Path && a.Score == b.Score && a.Bytes == b.Bytes
	}) {
		t.Fatalf("plans differ:\n%+v\n%+v", first.coldPlan, second.coldPlan)
	}
	for i := 1; i < len(first.coldPlan); i++ {
		previous, current := first.coldPlan[i-1], first.coldPlan[i]
		if current.Score > previous.Score || (current.Score == previous.Score && current.Path < previous.Path) {
			t.Fatalf("plan order is not (-score, path): %q before %q", previous.Path, current.Path)
		}
	}
	if _, err := first.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := second.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// The settlement is the shadow decision record.
	matches, err := filepath.Glob(filepath.Join(first.layout.coldstartDir(), "cold-*"+coldstartFileExt))
	if err != nil || len(matches) == 0 {
		t.Fatalf("no cold-start report: %v %v", matches, err)
	}
	if _, err := os.Stat(first.layout.coldstartPath()); err != nil {
		t.Fatalf("cold-start state was not written: %v", err)
	}
}

func TestColdstartBudgetCaps(t *testing.T) {
	files := make(map[string]int64, 100)
	for i := range 100 {
		files[fmt.Sprintf("f%03d", i)] = 1 << 20
	}
	core := flatTree(files)
	tune := func(cfg *Config) {
		cfg.CacheMaxBytes = 16 << 20 // budget = min(4 MiB, 2 MiB)
		cfg.Coldstart = ColdstartShadow
	}
	session := newSession(t, t.TempDir(), ModeDryRun, core, tune)
	if len(session.coldPlan) == 0 {
		t.Fatal("no plan")
	}
	if len(session.coldPlan) > coldMaxFiles {
		t.Fatalf("plan holds %d files, want at most %d", len(session.coldPlan), coldMaxFiles)
	}
	var bytes int64
	ops := 0
	for _, item := range session.coldPlan {
		bytes += item.Bytes
		ops += max(1, int((item.Bytes+core.chunk-1)/core.chunk))
		if item.Bytes > coldPerFileCap {
			t.Fatalf("%s plans %d bytes, over the per-file cap", item.Path, item.Bytes)
		}
	}
	if bytes > 2<<20 {
		t.Fatalf("plan bytes = %d, over the cache-derived budget", bytes)
	}
	if ops > coldMaxOps {
		t.Fatalf("plan ops = %d, over %d", ops, coldMaxOps)
	}
	if !session.coldTrunc {
		t.Fatal("a truncated plan was not flagged")
	}
	if _, err := session.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestColdstartLearningRollbackClampAndReset(t *testing.T) {
	state, fresh := loadColdState(filepath.Join(t.TempDir(), "missing"+".json"))
	if fresh {
		t.Fatal("a missing state was reported as corrupt")
	}
	if state.Weights != universalPrior() {
		t.Fatalf("a fresh state did not start from the universal prior: %+v", state.Weights)
	}

	hit := []coldPlanItem{{
		Path: "a", Hit: true,
		Features: []coldFeatureValue{{coldManifest, 1}, {coldSize, 1}},
	}}
	updateColdWeights(state, hit)
	if state.Weights.Manifest <= universalPrior().Manifest {
		t.Fatalf("a hit did not raise the manifest weight: %+v", state.Weights)
	}
	if state.Stats[coldManifest].Hits != 1 {
		t.Fatalf("stats = %+v", state.Stats)
	}

	// Every weight stays inside its own clamp, however many sessions agree. The
	// penalty has a negative interval: clamping it to the positive one would
	// turn the exclude feature into a bonus.
	for range 200 {
		updateColdWeights(state, hit)
	}
	for _, name := range coldFeatureNames {
		low, high := coldWeightMin, coldWeightMax
		if name == coldPenalty {
			low, high = coldPenaltyMin, coldPenaltyMax
		}
		if value := state.Weights.get(name); value > high || value < low {
			t.Fatalf("%s = %v, outside [%v, %v]", name, value, low, high)
		}
	}
	if state.Weights.Penalty >= 0 {
		t.Fatalf("the penalty weight became non-negative: %v", state.Weights.Penalty)
	}

	// Three sessions in a row that lose hit ratio roll the weights back.
	state.Weights = universalPrior()
	state.WeightsPrev = nil
	state.LastHitRatio = 1
	state.DropStreak = coldRollbackAt - 1
	state.SessionsObserved = 10
	before := state.Weights
	updateColdWeights(state, []coldPlanItem{{Path: "a", Hit: false, Features: []coldFeatureValue{{coldManifest, 1}}}})
	if state.Weights != before {
		t.Fatalf("weights were not rolled back: %+v vs %+v", state.Weights, before)
	}
	if state.DropStreak != 0 {
		t.Fatalf("the streak was not cleared: %d", state.DropStreak)
	}

	// A feature version change resets the weights and keeps the counters.
	path := filepath.Join(t.TempDir(), coldstartFileBase+coldstartFileExt)
	stale := *state
	stale.FeatureVersion = coldFeatureVersion - 1
	stale.Weights.Manifest = 4.5
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	reloaded, _ := loadColdState(path)
	if reloaded.Weights != universalPrior() {
		t.Fatalf("weights survived a feature version change: %+v", reloaded.Weights)
	}
	if reloaded.Stats[coldManifest].Plans == 0 {
		t.Fatal("the diagnostic counters were dropped with the weights")
	}
}

// TestColdstartPenaltyLowersScore is the counter-proof to the clamp bug: an
// excluded path must rank below an otherwise identical one, and learning from a
// wasted exclude hit must push the penalty further negative, never positive.
func TestColdstartPenaltyLowersScore(t *testing.T) {
	session := &Session{}
	files := []coldFile{
		{path: "vendor/gen.go", depth: 1, size: 1024},
		{path: "src/gen.go", depth: 1, size: 1024},
	}
	scores := make(map[string]float64)
	for _, item := range session.scoreColdFiles(files) {
		scores[item.path] = item.score
	}
	if scores["vendor/gen.go"] >= scores["src/gen.go"] {
		t.Fatalf("vendor scored %v, src scored %v: the exclude feature did not lower the score",
			scores["vendor/gen.go"], scores["src/gen.go"])
	}

	state, _ := loadColdState(filepath.Join(t.TempDir(), "missing"+".json"))
	for range 50 {
		updateColdWeights(state, []coldPlanItem{{
			Path:     "vendor/gen.go",
			Features: []coldFeatureValue{{coldPenalty, 1}},
		}})
	}
	if state.Weights.Penalty >= 0 {
		t.Fatalf("learning from a wasted exclude hit turned the penalty positive: %v", state.Weights.Penalty)
	}
	if state.Weights.Penalty < coldPenaltyMin || state.Weights.Penalty > coldPenaltyMax {
		t.Fatalf("penalty = %v, outside [%v, %v]", state.Weights.Penalty, coldPenaltyMin, coldPenaltyMax)
	}
}

// TestColdstartRankingSurvivesRename is the over-fitting guard: replacing every
// file name with a random one must keep the relative order (Kendall tau at least
// 0.8), which is only possible if structure, not names, drives the plan.
func TestColdstartRankingSurvivesRename(t *testing.T) {
	session := &Session{}
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	files := make([]coldFile, 0, 24)
	for i := range 24 {
		name := fmt.Sprintf("file%02d.go", i)
		switch i {
		case 0:
			name = "make"
		case 1:
			name = "package"
		}
		files = append(files, coldFile{
			path:    fmt.Sprintf("pkg%02d/%s", i%4, name),
			depth:   1,
			size:    int64(4096 * (i + 1)),
			modTime: base.Add(-time.Duration(i) * time.Minute),
		})
	}
	original := session.scoreColdFiles(files)
	renamed := make([]coldFile, len(files))
	for i, file := range files {
		renamed[i] = file
		renamed[i].path = fmt.Sprintf("pkg%02d/x%04d", i%4, (i*37)%101)
	}
	shuffled := session.scoreColdFiles(renamed)
	originalRank := make([]int, len(files))
	shuffledRank := make([]int, len(files))
	originalIndex := make(map[string]int, len(files))
	shuffledIndex := make(map[string]int, len(files))
	for i := range files {
		originalIndex[files[i].path] = i
		shuffledIndex[renamed[i].path] = i
	}
	for position, item := range original {
		originalRank[originalIndex[item.path]] = position
	}
	for position, item := range shuffled {
		shuffledRank[shuffledIndex[item.path]] = position
	}
	if tau := kendallTau(originalRank, shuffledRank); tau < 0.8 {
		t.Fatalf("Kendall tau after renaming = %.3f, want at least 0.8", tau)
	}
}

// kendallTau compares two rankings of the same indexed items.
func kendallTau(a, b []int) float64 {
	var concordant, discordant float64
	for i := range a {
		for j := i + 1; j < len(a); j++ {
			first, second := a[i]-a[j], b[i]-b[j]
			switch {
			case first*second > 0:
				concordant++
			case first*second < 0:
				discordant++
			}
		}
	}
	if concordant+discordant == 0 {
		return 1
	}
	return (concordant - discordant) / (concordant + discordant)
}

// TestColdstartTokensAreGeneric is the anti-overfit assertion the design asks
// for: the scoring files hold no repository file name, and every token is a
// short lower case word.
func TestColdstartTokensAreGeneric(t *testing.T) {
	fileName := regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)+$`)
	for _, file := range []string{"coldstart.go", "tokens.go", "core.go"} {
		source, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(source, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			value := strings.Trim(literal.Value, "`\"")
			if fileName.MatchString(value) {
				t.Errorf("%s hard codes the file name %q", file, value)
			}
			return true
		})
	}
	forbidden := map[string]bool{"readme": true, "agents": true, "claude": true, "license": true}
	tables := map[string][]string{
		"manifest": manifestTokens,
		"entry":    entryTokens,
		"dir":      dirTokens,
		"exclude":  excludeTokens,
	}
	for name, table := range tables {
		for _, token := range table {
			if token != strings.ToLower(token) || len(token) > 12 || strings.ContainsAny(token, "./\\") {
				t.Errorf("%s token %q is not a short lower case word", name, token)
			}
			if forbidden[token] {
				t.Errorf("%s token %q names a repository file", name, token)
			}
		}
	}
}

func TestPrefetchGateBlocksPlan(t *testing.T) {
	stateDir := t.TempDir()
	layout, err := newStateLayout(stateDir, "ws-test")
	if err != nil {
		t.Fatalf("newStateLayout: %v", err)
	}
	model := &Model{
		ModelVersion:     ModelVersion,
		StatVersion:      StatVersion,
		FeatureVersion:   FeatureVersion,
		Scope:            ScopeSnapshot,
		SessionsObserved: 2,
		Hot:              []HotEntry{{Path: "a.txt", Freq: 3, LastSession: 2, Size: 10, Hash: "hash-a.txt"}},
		Totals:           Totals{Overlap: 0.30, OverlapSessions: 1, HotBytes: 10},
	}
	if err := saveModel(layout.snapshotModelPath("snap-1"), model); err != nil {
		t.Fatalf("saveModel: %v", err)
	}
	core := newFakeCore(map[string]int64{"a.txt": 10})
	core.total = 1 << 30
	session := newSession(t, stateDir, ModeAuto, core, func(cfg *Config) {
		cfg.MinScore = 0.1
		cfg.CacheMaxBytes = 512 << 20
	})
	if session.plan.Files != 0 || !slices.Contains(session.plan.Gate, "g1_overlap") {
		t.Fatalf("plan = %+v, want an overlap block", session.plan)
	}
	if got := core.prefetched(); len(got) != 0 {
		t.Fatalf("a blocked plan prefetched %v", got)
	}
	if _, err := session.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPrefetchOffIsTheDefault(t *testing.T) {
	cfg := Config{}
	applyDefaults(&cfg)
	if cfg.Prefetch != PrefetchOff {
		t.Fatalf("default prefetch = %q", cfg.Prefetch)
	}
	if cfg.Coldstart != ColdstartShadow {
		t.Fatalf("default coldstart = %q", cfg.Coldstart)
	}
	if cfg.Policy != PolicyLRU {
		t.Fatalf("default policy = %q", cfg.Policy)
	}
	if cfg.BudgetBytes != 256<<10 {
		t.Fatalf("budget without a cache = %d, want 256 KiB", cfg.BudgetBytes)
	}
	cfg = Config{CacheMaxBytes: 1 << 30}
	applyDefaults(&cfg)
	if cfg.BudgetBytes != 128<<20 {
		t.Fatalf("budget for a 1 GiB cache = %d, want cache/8", cfg.BudgetBytes)
	}
	if cfg.HotSetCapBytes != 32<<20 {
		t.Fatalf("hot set cap = %d, want 32 MiB", cfg.HotSetCapBytes)
	}
}

// TestRetentionBudgetFollowsL2 checks that the retention mask is sized from the
// persistent cache it protects entries in, not from the in-memory hot-set cap.
func TestRetentionBudgetFollowsL2(t *testing.T) {
	session := &Session{cfg: Config{
		L2Bytes:           1 << 30,
		CacheMaxBytes:     4 << 20,
		HotSetCapBytes:    8 << 20,
		RetentionCapRatio: 0.25,
	}}
	if got := session.retentionBudget(); got != 256<<20 {
		t.Fatalf("retention budget = %d, want 25%% of L2", got)
	}

	// A caller that reports only the generic quota still gets an L2-sized budget.
	session = &Session{cfg: Config{CacheMaxBytes: 1 << 30, HotSetCapBytes: 8 << 20, RetentionCapRatio: 0.25}}
	if got := session.retentionBudget(); got != 256<<20 {
		t.Fatalf("retention budget without L2 = %d, want 25%% of the quota", got)
	}

	// With no quota at all, the hot-set cap is the only bound left.
	session = &Session{cfg: Config{HotSetCapBytes: 3 << 20, RetentionCapRatio: 0.25}}
	if got := session.retentionBudget(); got != 3<<20 {
		t.Fatalf("retention budget without a quota = %d, want the hot-set cap", got)
	}

	cfg := Config{}
	applyDefaults(&cfg)
	if cfg.RetentionCapRatio != DefaultRetentionRatio {
		t.Fatalf("default retention ratio = %v", cfg.RetentionCapRatio)
	}
}

func TestRetentionMaskIsRecomputed(t *testing.T) {
	stateDir := t.TempDir()
	layout, err := newStateLayout(stateDir, "ws-test")
	if err != nil {
		t.Fatalf("newStateLayout: %v", err)
	}
	model := &Model{
		ModelVersion:     ModelVersion,
		StatVersion:      StatVersion,
		FeatureVersion:   FeatureVersion,
		Scope:            ScopeSnapshot,
		SessionsObserved: 2,
		Hot:              []HotEntry{{Path: "a.txt", Freq: 3, LastSession: 2, Size: 10, Hash: "hash-a.txt"}},
		Totals:           Totals{HotBytes: 10},
		Retention:        Retention{CapBytes: 1024, Paths: []string{"gone.txt"}},
	}
	if err := saveModel(layout.snapshotModelPath("snap-1"), model); err != nil {
		t.Fatalf("saveModel: %v", err)
	}
	core := newFakeCore(map[string]int64{"a.txt": 10})
	core.total = 1 << 30
	session := newSession(t, stateDir, ModeAuto, core, func(cfg *Config) {
		cfg.MinScore = 0.1
		cfg.CacheMaxBytes = 512 << 20
		cfg.Retention = true
	})
	grades := core.retentionOf()
	if grades["a.txt"] != 2 {
		t.Fatalf("hot path was not retained: %+v", grades)
	}
	if grade, ok := grades["gone.txt"]; !ok || grade != 0 {
		t.Fatalf("stale pin was not released: %+v", grades)
	}
	if _, err := session.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reloaded, _ := loadModel(layout.snapshotModelPath("snap-1"), "", 0, time.Now(), DefaultDecayHalfLifeSessions)
	if reloaded == nil || !slices.Equal(reloaded.Retention.Paths, []string{"a.txt"}) {
		t.Fatalf("retention mask was not rewritten: %+v", reloaded)
	}
}

func TestModelPersistsNoScoreAndRecomputesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model"+coldstartFileExt)
	model := &Model{
		ModelVersion:     ModelVersion,
		StatVersion:      StatVersion,
		FeatureVersion:   FeatureVersion,
		Scope:            ScopeSnapshot,
		SessionsObserved: 4,
		Hot:              []HotEntry{{Path: "a.txt", Freq: 3, Score: 99, LastSession: 2, Size: 1}},
	}
	if err := saveModel(path, model); err != nil {
		t.Fatalf("saveModel: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(data), `"score"`) {
		t.Fatalf("score was persisted: %s", data)
	}
	loaded, _ := loadModel(path, "", 0, time.Now(), DefaultDecayHalfLifeSessions)
	if loaded == nil {
		t.Fatal("model did not load")
	}
	want := scoreOf(3, 2, DefaultDecayHalfLifeSessions)
	if math.Abs(loaded.Hot[0].Score-want) > 1e-9 {
		t.Fatalf("derived score = %v, want %v", loaded.Hot[0].Score, want)
	}
}

func TestModelVersionBits(t *testing.T) {
	dir := t.TempDir()
	base := &Model{
		ModelVersion:   ModelVersion,
		StatVersion:    StatVersion,
		FeatureVersion: FeatureVersion,
		Scope:          ScopeSnapshot,
		Hot:            []HotEntry{{Path: "a", Freq: 2, LastSession: 1, Size: 1}},
		Totals:         Totals{Sessions: 1, HotBytes: 1},
		ChunkConfig:    "1048576/65536",
	}
	write := func(name string, mutate func(*Model)) string {
		model := *base
		mutate(&model)
		data, err := json.Marshal(model)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return path
	}
	if model, _ := loadModel(write("struct.json", func(m *Model) { m.ModelVersion = 99 }), "", 0, time.Now(), DefaultDecayHalfLifeSessions); model != nil {
		t.Fatal("a struct version bump did not invalidate the model")
	}
	if model, _ := loadModel(write("chunk.json", func(m *Model) { m.ChunkConfig = "65536/65536" }), "1048576/65536", 0, time.Now(), DefaultDecayHalfLifeSessions); model != nil {
		t.Fatal("a chunk layout change did not invalidate the model")
	}
	model, state := loadModel(write("stat.json", func(m *Model) { m.StatVersion = 1 }), "", 0, time.Now(), DefaultDecayHalfLifeSessions)
	if model == nil || !state.StatDropped || len(model.Hot) != 0 || model.Totals.Sessions != 0 {
		t.Fatalf("a stat version bump did not drop the statistics: %+v %+v", model, state)
	}
	model, state = loadModel(write("feature.json", func(m *Model) { m.FeatureVersion = 9 }), "", 0, time.Now(), DefaultDecayHalfLifeSessions)
	if model == nil || !state.FeatureReset || len(model.Hot) != 1 {
		t.Fatalf("a feature version bump did not keep the statistics: %+v %+v", model, state)
	}
	model, _ = loadModel(write("expired.json", func(m *Model) { m.UpdatedAt = time.Now().Add(-15 * 24 * time.Hour) }), "", DefaultModelTTL, time.Now(), DefaultDecayHalfLifeSessions)
	if model != nil {
		t.Fatal("an expired workspace model was used")
	}
}

func TestJudgeRows(t *testing.T) {
	metrics := func(session, fetched, prefetch, wasted, disk int64) Metrics {
		return Metrics{SessionMs: session, BytesFetched: fetched, PrefetchBytes: prefetch, PrefetchWasted: wasted, DiskPeakBytes: disk}
	}
	pairs := []Pair{
		{Trace: "T2", Session: 1, Adaptive: metrics(800, 700, 1000, 100, 1000), Baseline: metrics(1000, 1000, 0, 0, 990)},
	}
	// The cold-start row only counts a session that actually scored a plan.
	pairs[0].Adaptive.Coldstart = string(ColdstartOn)
	pairs[0].Adaptive.ColdFiles = 3
	rows := Judge(pairs)
	if len(rows) != 6 {
		t.Fatalf("judgement has %d rows, want 6", len(rows))
	}
	for _, row := range rows {
		if !row.Pass {
			t.Fatalf("row %s did not pass: %+v", row.Name, row)
		}
	}
	rows = Judge(nil)
	for _, row := range rows {
		if row.Pass || row.Note == "" {
			t.Fatalf("an unmeasured row passed or has no note: %+v", row)
		}
	}
	// A session that fetches more than the baseline fails the byte row.
	rows = Judge([]Pair{{Trace: "T1", Session: 2, Adaptive: metrics(500, 2000, 0, 0, 1), Baseline: metrics(1000, 1000, 0, 0, 1)}})
	for _, row := range rows {
		if row.Name == "bytes_fetched" && row.Pass {
			t.Fatalf("a byte regression passed: %+v", row)
		}
	}
}

func TestObserveStillRecordsWhenColdstartRuns(t *testing.T) {
	core := flatTree(map[string]int64{"main.go": 4096})
	session := newSession(t, t.TempDir(), ModeDryRun, core, func(cfg *Config) {
		cfg.CacheMaxBytes = 64 << 20
		cfg.Coldstart = ColdstartShadow
	})
	session.Observe(vfs.Event{Op: vfs.OpReadAt, Path: "main.go", Length: 10, BytesFetched: 0, CacheHit: true})
	metrics, err := session.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.ColdHitFiles != 1 || metrics.ColdWastedBytes != 0 {
		t.Fatalf("the shadow plan did not settle its hits: %+v", metrics)
	}
}

// TestColdstartTrafficStaysOutOfPrefetchTotals checks the fold does not report
// cold-start fetches as prefetch traffic: they share a worker pool, and mixing
// them would make gate G4 read a ratio that describes another decision.
func TestColdstartTrafficStaysOutOfPrefetchTotals(t *testing.T) {
	stateDir := t.TempDir()
	core := flatTree(map[string]int64{"make": 8192, "main.go": 4096})
	cfg := Config{
		Mode: ModeAuto, StateDir: stateDir, WorkspaceID: "ws-cold",
		SessionID: "cold-1", SnapshotID: "snap-cold", CacheMaxBytes: 8 << 20,
		Coldstart: ColdstartOn, Prefetch: PrefetchOff, Now: time.Now,
	}
	session, err := Start(context.Background(), cfg, core)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for core.attemptCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if core.attemptCount() == 0 {
		t.Fatal("the cold-start plan fetched nothing")
	}
	// One read gives the session a journal, which is what fold persists.
	observeRead(session, "make", 10, 0)
	metrics, err := session.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.PrefetchBytes != 0 || metrics.PrefetchWasted != 0 {
		t.Fatalf("cold-start traffic was reported as prefetch: %+v", metrics)
	}
	layout, err := newStateLayout(stateDir, "ws-cold")
	if err != nil {
		t.Fatalf("newStateLayout: %v", err)
	}
	model, _ := loadModel(layout.snapshotModelPath("snap-cold"), "", 0, time.Now(), DefaultDecayHalfLifeSessions)
	if model == nil {
		t.Fatal("the session folded no model")
	}
	if model.Totals.ColdBytes == 0 || model.Totals.ColdSessions != 1 {
		t.Fatalf("cold totals = %+v", model.Totals)
	}
	if model.Totals.PrefetchBytes != 0 || model.Totals.PrefetchSession != 0 {
		t.Fatalf("cold traffic leaked into prefetch totals: %+v", model.Totals)
	}
}
