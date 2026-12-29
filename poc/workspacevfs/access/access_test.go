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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// fakeCore stands in for the virtual file system, so policy tests do not need
// a snapshot.
type fakeCore struct {
	mu        sync.Mutex
	sizes     map[string]int64
	hashes    map[string]string
	prefetch  []string
	blocks    map[string][]uint32
	failAll   bool
	attempts  int
	retention map[string]uint8
	total     int64
}

func newFakeCore(files map[string]int64) *fakeCore {
	core := &fakeCore{
		sizes:     files,
		hashes:    make(map[string]string),
		blocks:    make(map[string][]uint32),
		retention: make(map[string]uint8),
	}
	for path, size := range files {
		core.hashes[path] = "hash-" + path
		core.total += size
	}
	return core
}

func (c *fakeCore) Lookup(path string) (int64, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	size, ok := c.sizes[path]
	if !ok {
		return 0, "", false
	}
	return size, c.hashes[path], true
}

func (c *fakeCore) TotalBytes() int64 { return c.total }

func (c *fakeCore) Prefetch(_ context.Context, path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts++
	if c.failAll {
		return errors.New("injected prefetch failure")
	}
	c.prefetch = append(c.prefetch, path)
	return nil
}

func (c *fakeCore) PrefetchBlocks(_ context.Context, path string, blocks []uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts++
	if c.failAll {
		return errors.New("injected prefetch failure")
	}
	c.prefetch = append(c.prefetch, path)
	c.blocks[path] = append([]uint32(nil), blocks...)
	return nil
}

func (c *fakeCore) SetRetention(_ context.Context, path string, grade uint8) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retention[path] = grade
	return nil
}

func (c *fakeCore) attemptCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attempts
}

func (c *fakeCore) prefetched() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.prefetch...)
}

// sessionCounter keeps session IDs unique within a test, the way separate
// processes would produce distinct IDs.
var sessionCounter atomic.Int64

// newSession starts a session against the fake core.
func newSession(t *testing.T, stateDir string, mode Mode, core Core, tune func(*Config)) *Session {
	t.Helper()
	cfg := Config{
		Mode:        mode,
		StateDir:    stateDir,
		WorkspaceID: "ws-test",
		SessionID:   fmt.Sprintf("%s-%d", t.Name(), sessionCounter.Add(1)),
		SnapshotID:  "snap-1",
		Now:         time.Now,
		// The prefetch gates need a cache quota; without one G2 and G3 cannot
		// be evaluated. Hybrid is what auto mode used before the flag existed.
		CacheMaxBytes: 512 << 20,
		Prefetch:      PrefetchHybrid,
	}
	if tune != nil {
		tune(&cfg)
	}
	session, err := Start(context.Background(), cfg, core)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return session
}

// observeRead feeds one successful read to a session.
func observeRead(session *Session, path string, length, fetched int64) {
	session.Observe(vfs.Event{
		Op:           vfs.OpReadAt,
		Path:         path,
		Length:       length,
		BytesFetched: fetched,
		CacheHit:     fetched == 0,
		Duration:     time.Millisecond,
	})
}

func TestOffModeRecordsNothingAndNeverPrefetches(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a.txt": 10, "b.txt": 20})
	session := newSession(t, stateDir, ModeOff, core, nil)
	observeRead(session, "a.txt", 10, 10)
	observeRead(session, "b.txt", 20, 0)
	metrics, err := session.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.Mode != string(ModeOff) || metrics.PlanFiles != 0 || metrics.PrefetchFiles != 0 {
		t.Fatalf("metrics = %+v", metrics)
	}
	if got := core.prefetched(); len(got) != 0 {
		t.Fatalf("off mode prefetched %v", got)
	}
	if metrics.Reads != 2 || metrics.Hits != 1 || metrics.BytesFetched != 10 {
		t.Fatalf("metrics = %+v", metrics)
	}
	// Off mode folds nothing, so it must not pay for a journal.
	if journal := session.JournalPath(); journal != "" {
		t.Fatalf("off mode configured a journal at %s", journal)
	}
}

// TestEOFShortReadIsASuccessfulRead is the regression test for the access layer
// counting a short read that carries io.EOF as a failed read. Metrics, hits, the
// journal and the learned model all have to treat it as a normal read.
func TestEOFShortReadIsASuccessfulRead(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a.txt": 100, "b.txt": 200})
	core.total = 1 << 30
	tune := func(cfg *Config) { cfg.MinScore = 1.0 }

	first := newSession(t, stateDir, ModeAuto, core, tune)
	shortRead := func(path string, length int64) {
		first.Observe(vfs.Event{
			Op:           vfs.OpReadAt,
			Path:         path,
			Length:       length,
			BytesFetched: length,
			Duration:     time.Millisecond,
			Err:          io.EOF,
		})
	}
	shortRead("a.txt", 100)
	shortRead("b.txt", 200)
	first.mu.Lock()
	_, seen := first.seen["a.txt"]
	_, read := first.read["a.txt"]
	first.mu.Unlock()
	if !seen || !read {
		t.Fatal("the policy did not learn a path read through a short EOF read")
	}
	// A read at the end of the file carries io.EOF with no bytes: a normal end,
	// neither a failed read nor a cache hit.
	first.Observe(vfs.Event{
		Op:       vfs.OpReadAt,
		Path:     "a.txt",
		Length:   0,
		Duration: time.Millisecond,
		Err:      io.EOF,
	})
	metrics, err := first.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.FirstReadUs == 0 {
		t.Fatalf("a short EOF read did not set the first read time: %+v", metrics)
	}
	if metrics.Reads != 3 || metrics.Hits != 0 || metrics.BytesRequested != 300 {
		t.Fatalf("metrics = %+v", metrics)
	}
	if metrics.ModelSessions != 1 {
		t.Fatalf("short EOF reads were not learned: %+v", metrics)
	}
	journal, err := os.ReadFile(first.JournalPath())
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if strings.Contains(string(journal), `"err"`) {
		t.Fatalf("journal recorded an error for a normal EOF: %s", journal)
	}

	// The model the first session learned drives prefetch in the next one.
	second := newSession(t, stateDir, ModeAuto, core, tune)
	if second.modelSessions != 1 {
		t.Fatalf("second session started with %d sessions of model", second.modelSessions)
	}
	observeRead(second, "a.txt", 100, 0)
	deadline := time.Now().Add(2 * time.Second)
	for core.attemptCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if _, err := second.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got := core.prefetched(); len(got) != 2 {
		t.Fatalf("prefetch driven by a model learned from EOF short reads = %v", got)
	}
}

func TestJournalToleratesTruncatedLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.jsonl")
	content := `{"v":1,"session_id":"s","op":"readat","path":"a.txt","len":4,"bytes_fetched":4}
{"v":1,"session_id":"s","op":"readat","path":"b.txt","len":4`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	records, bad, err := readJournal(path)
	if err != nil {
		t.Fatalf("readJournal: %v", err)
	}
	if len(records) != 1 || bad != 1 {
		t.Fatalf("records=%d bad=%d", len(records), bad)
	}
	if records[0].Path != "a.txt" {
		t.Fatalf("record = %+v", records[0])
	}
}

func TestFoldAccumulatesAndPrunesByDistance(t *testing.T) {
	lookup := func(path string) (int64, string, bool) {
		return 100, "hash-" + path, true
	}
	model := &Model{ModelVersion: ModelVersion, Scope: ScopeSnapshot}
	params := foldParams{hotSetCap: 10, hotSetCapBytes: DefaultHotSetCapBytes, maxAffinity: 10}
	foldSummary(model, sessionSummary{paths: map[string]*usage{"a.txt": {read: true}}, firstReads: []string{"a.txt"}}, 1, lookup, params)
	if len(model.Hot) != 1 || model.Hot[0].Freq != 1 {
		t.Fatalf("after session 1: %+v", model.Hot)
	}
	// Frequency counts sessions and is never decayed on write: folding twice
	// cannot decay the same evidence twice.
	foldSummary(model, sessionSummary{paths: map[string]*usage{"a.txt": {read: true}}, firstReads: []string{"a.txt"}}, 2, lookup, params)
	if model.Hot[0].Freq != 2 {
		t.Fatalf("freq = %v, want 2", model.Hot[0].Freq)
	}
	if model.Hot[0].Score != 0 {
		t.Fatalf("score was persisted: %+v", model.Hot[0])
	}
	// The score is derived: two sessions of evidence, no distance yet.
	if got := scoreOf(model.Hot[0].Freq, 0, DefaultDecayHalfLifeSessions); got != 2 {
		t.Fatalf("derived score = %v, want 2", got)
	}
	// Thirteen sessions without a read is more than eight half-lives, so the
	// entry cannot reach minScore again and is dropped.
	for session := 3; session <= 15; session++ {
		foldSummary(model, sessionSummary{paths: map[string]*usage{"other.txt": {read: true}}, firstReads: []string{"other.txt"}}, session, lookup, params)
	}
	for _, hot := range model.Hot {
		if hot.Path == "a.txt" {
			t.Fatalf("stale entry survived: %+v", hot)
		}
	}
	if model.Totals.Sessions != 15 {
		t.Fatalf("totals = %+v", model.Totals)
	}
}

func TestFoldAffinityNeedsEvidence(t *testing.T) {
	lookup := func(string) (int64, string, bool) { return 10, "hash", true }
	model := &Model{ModelVersion: ModelVersion}
	params := foldParams{hotSetCap: 10, hotSetCapBytes: DefaultHotSetCapBytes, maxAffinity: 10}
	summary := sessionSummary{paths: map[string]*usage{
		"a": {read: true}, "b": {read: true},
	}, firstReads: []string{"a", "b"}}
	foldSummary(model, summary, 1, lookup, params)
	if len(model.Affinity) != 1 {
		t.Fatalf("one occurrence was not remembered: %+v", model.Affinity)
	}
	if edge := model.Affinity[0]; edge.Count != 1 || edge.LastSession != 1 {
		t.Fatalf("edge = %+v", edge)
	}
	foldSummary(model, summary, 2, lookup, params)
	if len(model.Affinity) != 1 {
		t.Fatalf("edges = %+v", model.Affinity)
	}
	if edge := model.Affinity[0]; edge.From != "a" || edge.To != "b" || edge.Count != 2 || edge.Prob != 1 {
		t.Fatalf("edge = %+v", edge)
	}
}

func TestPrefetchPlanUsesLearnedModel(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a.txt": 100, "b.txt": 200})
	// The prefetch budget is capped at a tenth of the snapshot; make the
	// snapshot big enough that the cap does not dominate.
	core.total = 1 << 30
	tune := func(cfg *Config) { cfg.MinScore = 1.0 }

	first := newSession(t, stateDir, ModeAuto, core, tune)
	observeRead(first, "a.txt", 100, 100)
	observeRead(first, "b.txt", 200, 200)
	firstMetrics, err := first.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if firstMetrics.ModelSessions != 1 {
		t.Fatalf("first session model = %+v", firstMetrics)
	}
	if got := core.prefetched(); len(got) != 0 {
		t.Fatalf("the first session prefetched from no model: %v", got)
	}

	second := newSession(t, stateDir, ModeAuto, core, tune)
	if second.modelSessions != 1 {
		t.Fatalf("second session started with %d sessions of model", second.modelSessions)
	}
	observeRead(second, "a.txt", 100, 0)
	deadline := time.Now().Add(2 * time.Second)
	for core.attemptCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	metrics, err := second.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.PlanFiles != 2 {
		t.Fatalf("plan = %+v", metrics)
	}
	if metrics.PrefetchFiles != 2 || metrics.PrefetchBytes != 300 {
		t.Fatalf("prefetch = %+v", metrics)
	}
	if len(core.prefetched()) != 2 {
		t.Fatalf("core saw %v", core.prefetched())
	}
	if metrics.ModelSessions != 2 {
		t.Fatalf("model sessions = %d", metrics.ModelSessions)
	}
}

func TestPlanSkipsChangedContent(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a.txt": 100})
	core.total = 1 << 30
	tune := func(cfg *Config) { cfg.MinScore = 1.0 }
	first := newSession(t, stateDir, ModeAuto, core, tune)
	observeRead(first, "a.txt", 100, 100)
	if _, err := first.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The snapshot changed: same path, different content hash.
	core.mu.Lock()
	core.hashes["a.txt"] = "different"
	core.mu.Unlock()
	second := newSession(t, stateDir, ModeAuto, core, tune)
	metrics, err := second.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.PlanFiles != 0 || metrics.PrefetchFiles != 0 {
		t.Fatalf("a changed file was prefetched: %+v", metrics)
	}
}

func TestCorruptModelDegradesToColdStart(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a.txt": 100})
	layout, err := newStateLayout(stateDir, "ws-test")
	if err != nil {
		t.Fatalf("newStateLayout: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(layout.snapshotModelPath("snap-1")), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(layout.snapshotModelPath("snap-1"), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	session := newSession(t, stateDir, ModeAuto, core, nil)
	if !session.modelCorrupt {
		t.Fatal("a corrupt model was not flagged")
	}
	observeRead(session, "a.txt", 100, 100)
	metrics, err := session.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !metrics.ModelCorrupt {
		t.Fatalf("metrics = %+v", metrics)
	}
	if metrics.PlanFiles != 0 || metrics.PrefetchFiles != 0 {
		t.Fatalf("a corrupt model produced a plan: %+v", metrics)
	}
}

func TestPrefetchFailureDoesNotChangeReads(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a.txt": 100})
	core.total = 1 << 30
	tune := func(cfg *Config) { cfg.MinScore = 1.0 }
	first := newSession(t, stateDir, ModeAuto, core, tune)
	observeRead(first, "a.txt", 100, 100)
	if _, err := first.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	core.mu.Lock()
	core.failAll = true
	core.mu.Unlock()
	second := newSession(t, stateDir, ModeAuto, core, tune)
	observeRead(second, "a.txt", 100, 0)
	deadline := time.Now().Add(2 * time.Second)
	for core.attemptCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	metrics, err := second.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.PrefetchFailed == 0 {
		t.Fatalf("a failed prefetch was not counted: %+v", metrics)
	}
	if metrics.Reads != 1 || metrics.BytesFetched != 0 {
		t.Fatalf("reads changed: %+v", metrics)
	}
}

func TestPlanRespectsBudgetAndCaps(t *testing.T) {
	stateDir := t.TempDir()
	files := make(map[string]int64, 0)
	for i := range 20 {
		files[filepath.Join("dir", string(rune('a'+i))+".txt")] = 1 << 20
	}
	core := newFakeCore(files)
	// Dry-run records and folds but never prefetches, so it is how a session
	// learns a model without touching the cache.
	learn := newSession(t, stateDir, ModeDryRun, core, func(cfg *Config) { cfg.MinScore = 0.1 })
	for path := range files {
		observeRead(learn, path, 10, 10)
	}
	if _, err := learn.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	plan := newSession(t, stateDir, ModeDryRun, core, func(cfg *Config) {
		cfg.MinScore = 0.1
		cfg.BudgetBytes = 3 << 20
		cfg.MaxFiles = 100
	})
	metrics, err := plan.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.PlanFiles > 3 {
		t.Fatalf("plan exceeded the budget: %+v", metrics)
	}
	if metrics.PlanBytes > 3<<20 {
		t.Fatalf("plan bytes = %d", metrics.PlanBytes)
	}
	if metrics.PrefetchFiles != 0 {
		t.Fatalf("dry run prefetched %+v", metrics)
	}
}

func TestSlidingWindowAbsentMeansNoAffinity(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a": 10, "b": 10})
	cfg := Config{Mode: ModeAuto, StateDir: stateDir, WorkspaceID: "ws", SessionID: "s1", SnapshotID: "snap", MinScore: 0.1, CacheMaxBytes: 512 << 20, Prefetch: PrefetchHybrid}
	session, err := Start(context.Background(), cfg, core)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if session.pool != nil {
		t.Fatal("a session without a model started prefetch workers")
	}
	if _, err := session.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestLockIsExclusiveAndStale(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".lock")
	release, ok := acquireLock(path, time.Hour)
	if !ok {
		t.Fatal("first acquire failed")
	}
	if _, ok := acquireLock(path, time.Hour); ok {
		t.Fatal("second acquire succeeded while the lock was held")
	}
	release()
	release2, ok := acquireLock(path, time.Hour)
	if !ok {
		t.Fatal("acquire after release failed")
	}
	release2()

	// An old lock is broken so a crashed session cannot block folding forever.
	if err := os.WriteFile(path, []byte("1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	release3, ok := acquireLock(path, time.Minute)
	if !ok {
		t.Fatal("stale lock was not broken")
	}
	release3()
}

func TestNoStaticStartupWhitelist(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	forbidden := []string{"AGENTS.md", "CLAUDE.md", ".agent", "package.json", "README.md"}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", name, err)
		}
		for _, word := range forbidden {
			if strings.Contains(string(data), `"`+word+`"`) {
				t.Errorf("%s contains the startup file name %q", name, word)
			}
		}
	}
}

func TestSessionConcurrentObserve(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a": 10, "b": 20, "c": 30})
	session := newSession(t, stateDir, ModeAuto, core, func(cfg *Config) {
		cfg.MinScore = 0.1
		cfg.Concurrency = 2
	})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(_ int) {
			defer wg.Done()
			for range 50 {
				observeRead(session, "a", 10, 10)
				session.Observe(vfs.Event{Op: vfs.OpStat, Path: "b"})
			}
		}(i)
	}
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := session.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestOverlapUsesCompleteReadSets is the G1 regression. The gate compares the
// previous session's complete read set with the current one. Deriving the prior
// set from the hot table capped the Jaccard at hotEntries/readPaths, so a bulk
// trace could never open the gate.
func TestOverlapUsesCompleteReadSets(t *testing.T) {
	paths := make([]string, 2000)
	for i := range paths {
		paths[i] = fmt.Sprintf("p%04d", i)
	}
	lookup := func(path string) (int64, string, bool) { return 1024, "hash-" + path, true }
	// An 8 KiB byte cap keeps eight entries hot, far fewer than the read set.
	params := foldParams{hotSetCap: 512, hotSetCapBytes: 8 << 10, maxAffinity: 10, halfLife: DefaultDecayHalfLifeSessions}
	model := &Model{ModelVersion: ModelVersion}
	foldSummary(model, summaryReading(paths), 1, lookup, params)
	if len(model.Hot) >= len(paths) {
		t.Fatalf("the test needs a truncated hot table, got %d entries", len(model.Hot))
	}
	if model.Totals.OverlapSessions != 0 {
		t.Fatalf("one session cannot measure overlap: %+v", model.Totals)
	}
	foldSummary(model, summaryReading(paths), 2, lookup, params)
	if model.Totals.OverlapSessions != 1 {
		t.Fatalf("overlap was not measured: %+v", model.Totals)
	}
	if model.Totals.Overlap != 1 {
		t.Fatalf("two identical read sets overlapped %v, want 1", model.Totals.Overlap)
	}
	other := make([]string, 2000)
	for i := range other {
		other[i] = fmt.Sprintf("q%04d", i)
	}
	foldSummary(model, summaryReading(other), 3, lookup, params)
	if model.Totals.Overlap != 0 {
		t.Fatalf("disjoint read sets overlapped %v, want 0", model.Totals.Overlap)
	}
	if len(model.LastReadHashes) != len(other) || model.LastReadSession != 3 {
		t.Fatalf("last read set = %d hashes of session %d", len(model.LastReadHashes), model.LastReadSession)
	}
	// A session that reads nothing must not leave the previous ratio in place:
	// G1 would then judge the next session on stale evidence.
	before := model.Totals.Overlap
	foldSummary(model, sessionSummary{paths: map[string]*usage{}}, 4, lookup, params)
	if model.Totals.Overlap != 0 || model.Totals.OverlapSessions != 0 {
		t.Fatalf("a zero-read session kept overlap %v over %d observations (was %v)",
			model.Totals.Overlap, model.Totals.OverlapSessions, before)
	}
	if len(model.LastReadHashes) != 0 {
		t.Fatalf("a zero-read session kept %d hashes", len(model.LastReadHashes))
	}
}

// TestFoldKeepsColdTrafficApart checks the cold-start volume does not enter the
// prefetch ratio that gate G4 reads.
func TestFoldKeepsColdTrafficApart(t *testing.T) {
	model := &Model{ModelVersion: ModelVersion}
	lookup := func(path string) (int64, string, bool) { return 10, "hash-" + path, true }
	params := foldParams{
		hotSetCap: 10, hotSetCapBytes: DefaultHotSetCapBytes, maxAffinity: 10,
		halfLife: DefaultDecayHalfLifeSessions, coldBytes: 100, coldWasted: 40,
	}
	foldSummary(model, summaryReading([]string{"a"}), 1, lookup, params)
	if model.Totals.ColdBytes != 100 || model.Totals.ColdWasted != 40 || model.Totals.ColdSessions != 1 {
		t.Fatalf("cold totals = %+v", model.Totals)
	}
	if model.Totals.PrefetchBytes != 0 || model.Totals.PrefetchSession != 0 {
		t.Fatalf("cold traffic leaked into the prefetch totals: %+v", model.Totals)
	}
}

// TestHotSetCapSkipsOversizedEntry checks the byte cap is a budget, not a
// prefix: one large entry must not crowd out the small entries below it.
func TestHotSetCapSkipsOversizedEntry(t *testing.T) {
	sizes := map[string]int64{"big-a": 10 << 20, "big-b": 10 << 20, "tiny": 1 << 20}
	lookup := func(path string) (int64, string, bool) {
		size, ok := sizes[path]
		return size, "hash-" + path, ok
	}
	model := &Model{ModelVersion: ModelVersion, Hot: []HotEntry{
		{Path: "big-a", Freq: 5, LastSession: 1},
		{Path: "big-b", Freq: 4, LastSession: 1},
		{Path: "tiny", Freq: 3, LastSession: 1},
	}}
	summary := sessionSummary{paths: map[string]*usage{
		"big-a": {read: true}, "big-b": {read: true}, "tiny": {read: true},
	}}
	params := foldParams{hotSetCap: 10, hotSetCapBytes: 15 << 20, maxAffinity: 10, halfLife: DefaultDecayHalfLifeSessions}
	foldSummary(model, summary, 2, lookup, params)
	if len(model.Hot) != 2 {
		t.Fatalf("kept %d entries, want 2: %+v", len(model.Hot), model.Hot)
	}
	if model.Hot[1].Path != "tiny" {
		t.Fatalf("the small entry was crowded out: %+v", model.Hot)
	}
	if model.Totals.HotBytes != 11<<20 {
		t.Fatalf("hot bytes = %d, want %d", model.Totals.HotBytes, 11<<20)
	}
}

// TestScoreHonoursConfiguredHalfLife proves the flag reaches the arithmetic: a
// short half-life decays old evidence faster than a long one.
func TestScoreHonoursConfiguredHalfLife(t *testing.T) {
	fast := scoreOf(4, 3, 1.0)
	slow := scoreOf(4, 3, 1.5)
	if fast >= slow {
		t.Fatalf("half-life 1.0 scored %v, half-life 1.5 scored %v", fast, slow)
	}
	path := filepath.Join(t.TempDir(), "model.json")
	stored := &Model{
		ModelVersion: ModelVersion, StatVersion: StatVersion, FeatureVersion: FeatureVersion,
		Scope: ScopeSnapshot, SessionsObserved: 4,
		Hot: []HotEntry{{Path: "a", Freq: 4, LastSession: 1}},
	}
	if err := saveModel(path, stored); err != nil {
		t.Fatalf("saveModel: %v", err)
	}
	quick, _ := loadModel(path, "", 0, time.Now(), 1.0)
	slowLoad, _ := loadModel(path, "", 0, time.Now(), 1.5)
	if quick.Hot[0].Score != fast || slowLoad.Hot[0].Score != slow {
		t.Fatalf("loaded scores = %v / %v, want %v / %v", quick.Hot[0].Score, slowLoad.Hot[0].Score, fast, slow)
	}
}

// TestPlanOrdersByConfiguredHalfLife shows the ordering a session plans with
// depends on the configured half-life, not on a constant.
func TestPlanOrdersByConfiguredHalfLife(t *testing.T) {
	stateDir := t.TempDir()
	layout, err := newStateLayout(stateDir, "ws-test")
	if err != nil {
		t.Fatalf("newStateLayout: %v", err)
	}
	model := &Model{
		ModelVersion: ModelVersion, StatVersion: StatVersion, FeatureVersion: FeatureVersion,
		Scope: ScopeSnapshot, WorkspaceID: "ws-test", SnapshotID: "snap-1", SessionsObserved: 3,
		Hot: []HotEntry{
			{Path: "recent", Freq: 1.4, LastSession: 3},
			{Path: "old", Freq: 3, LastSession: 0},
		},
	}
	if err := saveModel(layout.snapshotModelPath("snap-1"), model); err != nil {
		t.Fatalf("saveModel: %v", err)
	}
	core := newFakeCore(map[string]int64{"recent": 10, "old": 10})
	core.total = 1 << 30
	short := newSession(t, stateDir, ModeAuto, core, func(cfg *Config) {
		cfg.DecayHalfLifeSessions = 1.0
		cfg.MinScore = 1.0
		cfg.Prefetch = PrefetchOff
	})
	if got := short.candidates(); len(got) != 1 || got[0].path != "recent" {
		t.Fatalf("half-life 1.0 planned %+v, want only the recent file", got)
	}
	long := newSession(t, stateDir, ModeAuto, core, func(cfg *Config) {
		cfg.DecayHalfLifeSessions = 10
		cfg.MinScore = 1.0
		cfg.Prefetch = PrefetchOff
	})
	got := long.candidates()
	if len(got) != 2 || got[0].path != "old" {
		t.Fatalf("half-life 10 planned %+v, want the older frequent file first", got)
	}
	if _, err := short.Close(context.Background()); err != nil {
		t.Fatalf("close short: %v", err)
	}
	if _, err := long.Close(context.Background()); err != nil {
		t.Fatalf("close long: %v", err)
	}
}

// TestColdstartRule covers the documented trigger: score a plan whenever the
// snapshot has no exact model, even if a workspace fallback exists.
func TestColdstartRule(t *testing.T) {
	session := &Session{cfg: Config{Coldstart: ColdstartShadow}}
	if !session.coldstartWanted() {
		t.Fatal("a session with no model did not score a cold-start plan")
	}
	session.model = &Model{Scope: ScopeWorkspace}
	session.modelExact = false
	if !session.coldstartWanted() {
		t.Fatal("a workspace fallback suppressed the cold-start plan")
	}
	session.modelExact = true
	if session.coldstartWanted() {
		t.Fatal("an exact snapshot model did not stop the cold-start plan")
	}
	session.modelExact = false
	session.cfg.Coldstart = ColdstartOff
	if session.coldstartWanted() {
		t.Fatal("--coldstart=off still scored a plan")
	}
}

// TestPrefetchWasteOnlyWithPrefetch checks a prefetch-off session does not
// report cold-start traffic as prefetch waste.
func TestPrefetchWasteOnlyWithPrefetch(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a": 10})
	session := newSession(t, stateDir, ModeAuto, core, func(cfg *Config) {
		cfg.Prefetch = PrefetchOff
	})
	session.fetched["a"] = 10
	metrics, err := session.Close(context.Background())
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if metrics.PrefetchWasted != 0 || metrics.PrefetchBytes != 0 {
		t.Fatalf("prefetch counters were reported with prefetch off: %+v", metrics)
	}
}
