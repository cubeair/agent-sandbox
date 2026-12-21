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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// smallSpec is a workload small enough for a unit test.
func smallSpec() Spec {
	return Spec{Name: WorkloadHarness, Files: 30, TargetBytes: 30 << 10, Dirs: 4, Seed: 7}
}

func TestGenerateIsDeterministic(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	one, err := Generate(context.Background(), smallSpec(), first)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	two, err := Generate(context.Background(), smallSpec(), second)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(one.Files) != len(two.Files) || one.Bytes != two.Bytes {
		t.Fatalf("workloads differ: %d/%d files, %d/%d bytes", len(one.Files), len(two.Files), one.Bytes, two.Bytes)
	}
	for i := range one.Files {
		if one.Files[i] != two.Files[i] {
			t.Fatalf("file %d differs: %+v vs %+v", i, one.Files[i], two.Files[i])
		}
	}
	// The same seed must produce the same bytes.
	probe := one.Files[0]
	left, err := os.ReadFile(filepath.Join(first, filepath.FromSlash(probe.Path)))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	right, err := os.ReadFile(filepath.Join(second, filepath.FromSlash(probe.Path)))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(left) != string(right) {
		t.Fatal("generation is not deterministic")
	}
}

func TestTracesAreDeterministicAndShaped(t *testing.T) {
	root := t.TempDir()
	info, err := Generate(context.Background(), smallSpec(), filepath.Join(root, "src"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	opts := DefaultTraceOptions()
	opts.RepeatPool = 20
	opts.RepeatPerSession = 10
	opts.RepeatSessions = 4

	sparseDir := filepath.Join(root, "t1")
	sparse, err := GenerateTraces(TraceSparse, info, sparseDir, opts)
	if err != nil {
		t.Fatalf("GenerateTraces T1: %v", err)
	}
	again, err := GenerateTraces(TraceSparse, info, filepath.Join(root, "t1b"), opts)
	if err != nil {
		t.Fatalf("GenerateTraces T1 again: %v", err)
	}
	left, _ := os.ReadFile(sparse[0].Path)
	right, _ := os.ReadFile(again[0].Path)
	if string(left) != string(right) {
		t.Fatal("trace generation is not deterministic")
	}
	ops, err := ReadTrace(sparse[0].Path)
	if err != nil {
		t.Fatalf("ReadTrace: %v", err)
	}
	if len(ops) != sparse[0].Ops {
		t.Fatalf("trace has %d ops, expected %d", len(ops), sparse[0].Ops)
	}
	if ops[0].Op != "list" {
		t.Fatalf("first op = %q", ops[0].Op)
	}
	// The sparse trace must touch a small share of the workspace.
	if sparse[0].Files > len(info.Files)/2 {
		t.Fatalf("sparse trace touched %d of %d files", sparse[0].Files, len(info.Files))
	}

	repeatDir := filepath.Join(root, "t3")
	repeat, err := GenerateTraces(TraceRepeat, info, repeatDir, opts)
	if err != nil {
		t.Fatalf("GenerateTraces T3: %v", err)
	}
	if len(repeat) != opts.RepeatSessions {
		t.Fatalf("T3 wrote %d sessions", len(repeat))
	}
	if repeat[0].Overlap != 0 {
		t.Fatalf("first session overlap = %v", repeat[0].Overlap)
	}
	for _, trace := range repeat[1:] {
		if trace.Overlap < 0.4 || trace.Overlap > 0.9 {
			t.Fatalf("session %d overlap = %v, expected about half", trace.Session, trace.Overlap)
		}
	}
}

func TestIndexSourceSkipsNonFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(root, "a", "one.txt"):      "one",
		filepath.Join(root, "a", "b", "two.txt"): "two-two",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "a", "one.txt"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	info, err := IndexSource(context.Background(), root, "fixture")
	if err != nil {
		t.Fatalf("IndexSource: %v", err)
	}
	if len(info.Files) != 2 {
		t.Fatalf("files = %+v", info.Files)
	}
	if info.Files[0].Path != "a/b/two.txt" || info.Files[1].Path != "a/one.txt" {
		t.Fatalf("paths are not sorted: %+v", info.Files)
	}
	if info.Bytes != int64(len("one")+len("two-two")) {
		t.Fatalf("bytes = %d", info.Bytes)
	}
	// The root and both nested directories count; the symlink does not.
	if info.Dirs != 3 {
		t.Fatalf("dirs = %d", info.Dirs)
	}
	if info.Spec.Name != "fixture" {
		t.Fatalf("name = %q", info.Spec.Name)
	}
}

func TestBundleOptionIsOffByDefault(t *testing.T) {
	info, local, build := buildTestSnapshot(t, smallSpec())
	trace := traceInfo(oneTrace(t, info, "t1-s1.jsonl"), "T1", 1)
	run := func(bundle bool) SessionResult {
		work := t.TempDir()
		result, err := RunSession(context.Background(), RunOptions{
			Snapshots:   local,
			Source:      local,
			Writes:      local,
			SnapshotID:  build.ID,
			Trace:       trace,
			Variant:     VariantOnDemand,
			Rep:         1,
			WorkDir:     work,
			CacheDir:    filepath.Join(work, "cache"),
			CacheBytes:  8 << 20,
			MemoryBytes: 8 << 20,
			SessionID:   "bundle",
			BundleTree:  bundle,
		})
		if err != nil {
			t.Fatalf("RunSession(bundle=%t): %v", bundle, err)
		}
		return result
	}
	plain := run(false)
	bundled := run(true)
	if plain.Bundle != (vfs.BundleStats{}) {
		t.Fatalf("the default run used the bundle loader: %+v", plain.Bundle)
	}
	if bundled.Bundle.Objects == 0 || bundled.Bundle.Batches == 0 {
		t.Fatalf("the bundled run reported no traffic: %+v", bundled.Bundle)
	}
	if plain.Metrics.Reads != bundled.Metrics.Reads || plain.ReadErrors != 0 || bundled.ReadErrors != 0 {
		t.Fatalf("reads differ: plain %+v, bundled %+v", plain.Metrics, bundled.Metrics)
	}
	if plain.Metrics.BytesRequested != bundled.Metrics.BytesRequested {
		t.Fatalf("bytes differ: %d vs %d", plain.Metrics.BytesRequested, bundled.Metrics.BytesRequested)
	}
}

func TestSummarize(t *testing.T) {
	results := []SessionResult{
		{Variant: VariantOnDemand, TraceKind: "T1", Session: 1, Metrics: metricsWith(100, 1000).Metrics, DiskPeakBytes: 10},
		{Variant: VariantOnDemand, TraceKind: "T1", Session: 1, Metrics: metricsWith(200, 2000).Metrics, DiskPeakBytes: 20},
		{Variant: VariantOnDemand, TraceKind: "T1", Session: 1, Metrics: metricsWith(300, 3000).Metrics, DiskPeakBytes: 30},
	}
	rows := Summarize(results)
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	row := rows[0]
	if row.Reps != 3 || row.FirstReadUs.Median != 200 || row.FirstReadUs.Min != 100 || row.FirstReadUs.Max != 300 {
		t.Fatalf("row = %+v", row)
	}
	if row.SessionMs.Median != 2000 {
		t.Fatalf("session median = %v", row.SessionMs.Median)
	}
}

// metricsWith builds a result with a given first-read latency and session time.
func metricsWith(firstReadUs, sessionMs int64) SessionResult {
	return SessionResult{Metrics: access.Metrics{FirstReadUs: firstReadUs, SessionMs: sessionMs}}
}

// TestSessionsCSVCarriesSource checks that every artifact names the commit and
// tree it was measured on, so a file copied elsewhere still says which code
// produced it.
func TestSessionsCSVCarriesSource(t *testing.T) {
	dir := t.TempDir()
	meta := Meta{PocCommit: "abc1234", PocTree: "def5678"}
	results := []SessionResult{
		{Variant: "C", Workload: "W1", TraceKind: "T3", Session: 1, Rep: 1},
		{Variant: "H", Workload: "W1", TraceKind: "T3", Session: 2, Rep: 1},
	}
	if err := WriteReport(dir, meta, results, nil); err != nil {
		t.Fatalf("WriteReport: %v", err)
	}
	csv, err := os.ReadFile(filepath.Join(dir, "sessions.csv"))
	if err != nil {
		t.Fatalf("read sessions.csv: %v", err)
	}
	if !strings.HasPrefix(string(csv), "pocCommit,pocTree,") {
		t.Fatalf("sessions.csv does not start with the source columns:\n%s", csv)
	}
	if got := strings.Count(string(csv), "abc1234,def5678,"); got != len(results) {
		t.Fatalf("source columns appear %d times, want %d", got, len(results))
	}
	markdown, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatalf("read report.md: %v", err)
	}
	if !strings.Contains(string(markdown), "Source: commit `abc1234`, tree `def5678`.") {
		t.Fatalf("report.md does not name the source:\n%s", markdown)
	}
}

// TestCacheSizingRule checks the L1 ≥ hot-set p50 rule and the report line it
// renders. A hot set that does not fit L1 is served from L2 every session.
func TestCacheSizingRule(t *testing.T) {
	rows := []Row{
		{Variant: "C", HotBytes: Stat{Median: 1000, N: 3}},
		{Variant: "C", HotBytes: Stat{Median: 3000, N: 3}},
		{Variant: "H", HotBytes: Stat{Median: 2000, N: 3}},
	}
	p50, ok := HotSetP50(rows)
	if !ok || p50 != 2000 {
		t.Fatalf("hot-set p50 = %v (%v), want 2000", p50, ok)
	}
	pass := RenderMarkdown(Meta{L1Bytes: 4096}, rows)
	if !strings.Contains(pass, "The rule L1 ≥ hot-set p50 holds.") {
		t.Fatalf("passing run was not reported as passing:\n%s", pass)
	}
	fail := RenderMarkdown(Meta{L1Bytes: 1024}, rows)
	if !strings.Contains(fail, "FAILS") {
		t.Fatalf("overfull L1 was not reported as failing:\n%s", fail)
	}
	if _, ok := HotSetP50([]Row{{Variant: "B"}}); ok {
		t.Fatal("a row without a model produced a p50")
	}
}

// TestHotSetP50IgnoresVariantsWithoutAModel is the regression for a rule that
// could never fail: A and B report zero hot bytes, so averaging them in pulled
// the p50 below any L1 and the check always held.
func TestHotSetP50IgnoresVariantsWithoutAModel(t *testing.T) {
	rows := []Row{
		{Variant: "A", HotBytes: Stat{Median: 0, N: 3}},
		{Variant: "B", HotBytes: Stat{Median: 0, N: 3}},
		{Variant: "B", HotBytes: Stat{Median: 0, N: 3}},
		{Variant: "C", HotBytes: Stat{Median: 3000, N: 3}},
	}
	p50, ok := HotSetP50(rows)
	if !ok || p50 != 3000 {
		t.Fatalf("hot-set p50 = %v (%v), want the C row only", p50, ok)
	}
	report := RenderMarkdown(Meta{L1Bytes: 1024}, rows)
	if !strings.Contains(report, "FAILS") {
		t.Fatalf("an L1 below the C hot set was not reported as failing:\n%s", report)
	}
	onlyModelLess := []Row{
		{Variant: "A", HotBytes: Stat{Median: 0, N: 3}},
		{Variant: "B", HotBytes: Stat{Median: 0, N: 3}},
	}
	if _, ok := HotSetP50(onlyModelLess); ok {
		t.Fatal("rows without a model produced a p50")
	}
}

func TestRunSessionEndToEnd(t *testing.T) {
	root := t.TempDir()
	info, err := Generate(context.Background(), smallSpec(), filepath.Join(root, "src"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	local, err := store.OpenLocal(filepath.Join(root, "store"))
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	build, err := vfs.Build(context.Background(), local, local, filepath.Join(root, "src"), vfs.BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	traces, err := GenerateTraces(TraceSparse, info, filepath.Join(root, "traces"), DefaultTraceOptions())
	if err != nil {
		t.Fatalf("GenerateTraces: %v", err)
	}
	for _, variant := range []Variant{VariantOnDemand, VariantFull} {
		result, err := RunSession(context.Background(), RunOptions{
			Snapshots:   local,
			Source:      local,
			Writes:      local,
			SnapshotID:  build.ID,
			Trace:       traces[0],
			Variant:     variant,
			Rep:         1,
			WorkDir:     filepath.Join(root, "run", string(variant)),
			CacheDir:    filepath.Join(root, "run", string(variant), "cache"),
			StateDir:    filepath.Join(root, "run", string(variant), "state"),
			CacheBytes:  1 << 20,
			MemoryBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("%s: %v", variant, err)
		}
		if result.Metrics.Reads == 0 || result.ReadErrors != 0 {
			t.Fatalf("%s: %+v", variant, result)
		}
		if result.Metrics.FirstReadUs <= 0 {
			t.Fatalf("%s first read = %d", variant, result.Metrics.FirstReadUs)
		}
		if result.DiskPeakBytes <= 0 {
			t.Fatalf("%s disk peak = %d", variant, result.DiskPeakBytes)
		}
	}
}

// TestRunSessionPersistsPolicyState is the regression for the missing state
// directory: C and H used to run with mode=off, fold no model, and collect no
// cold-start judgement data, so the benchmark compared B with B.
func TestRunSessionPersistsPolicyState(t *testing.T) {
	root := t.TempDir()
	info, err := Generate(context.Background(), smallSpec(), filepath.Join(root, "src"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	local, err := store.OpenLocal(filepath.Join(root, "store"))
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	build, err := vfs.Build(context.Background(), local, local, filepath.Join(root, "src"), vfs.BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	traces, err := GenerateTraces(TraceSparse, info, filepath.Join(root, "traces"), DefaultTraceOptions())
	if err != nil {
		t.Fatalf("GenerateTraces: %v", err)
	}
	for _, variant := range []Variant{VariantAdaptive, VariantColdstart} {
		stateDir := filepath.Join(root, "run", string(variant), "state")
		result, err := RunSession(context.Background(), RunOptions{
			Snapshots:   local,
			Source:      local,
			Writes:      local,
			SnapshotID:  build.ID,
			Trace:       traces[0],
			Variant:     variant,
			Rep:         1,
			WorkDir:     filepath.Join(root, "run", string(variant), "work"),
			CacheDir:    filepath.Join(root, "run", string(variant), "cache"),
			StateDir:    stateDir,
			CacheBytes:  8 << 20,
			MemoryBytes: 8 << 20,
			Policy:      access.Config{Mode: access.ModeAuto, Coldstart: access.ColdstartShadow},
		})
		if err != nil {
			t.Fatalf("%s: %v", variant, err)
		}
		if result.Metrics.Mode == "off" {
			t.Fatalf("%s ran with mode=off; the state directory was dropped", variant)
		}
		workspaces, err := filepath.Glob(filepath.Join(stateDir, "ws-*"))
		if err != nil || len(workspaces) == 0 {
			t.Fatalf("%s wrote no workspace state under %s: %v", variant, stateDir, err)
		}
		models, err := filepath.Glob(filepath.Join(workspaces[0], "snap-*", "model.json"))
		if err != nil || len(models) == 0 {
			t.Fatalf("%s folded no snapshot model: %v", variant, err)
		}
		cold, err := filepath.Glob(filepath.Join(workspaces[0], "coldstart", "cold-*.json"))
		if err != nil || len(cold) == 0 {
			t.Fatalf("%s wrote no cold-start judgement record: %v", variant, err)
		}
		if result.Metrics.ColdFiles == 0 {
			t.Fatalf("%s scored an empty cold-start plan: %+v", variant, result.Metrics)
		}
	}
}

// TestSummarizeSkipsInvalidGroup checks that an arm marked invalid by the
// isolation assertion is left out of the summary instead of being averaged in.
func TestSummarizeSkipsInvalidGroup(t *testing.T) {
	results := []SessionResult{
		{Variant: VariantOnDemand, TraceKind: "T1", Session: 1, Metrics: access.Metrics{FirstReadUs: 100}},
		{Variant: VariantOnDemand, TraceKind: "T1", Session: 1, Metrics: access.Metrics{FirstReadUs: 200}},
		{Variant: VariantOnDemand, TraceKind: "T1", Session: 1, Metrics: access.Metrics{FirstReadUs: 300}, Invalid: true},
	}
	rows := Summarize(results)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].Reps != 2 || rows[0].FirstReadUs.Max != 200 {
		t.Fatalf("row = %+v, want two valid sessions", rows[0])
	}
}

// TestRunSessionIsolation asserts the cold-start rule the benchmark depends on:
// a first session that finds cache or spool data invalidates the arm, while a
// later session of the same arm may reuse its cache on purpose.
func TestRunSessionIsolation(t *testing.T) {
	root := t.TempDir()
	info, err := Generate(context.Background(), smallSpec(), filepath.Join(root, "src"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	local, err := store.OpenLocal(filepath.Join(root, "store"))
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	build, err := vfs.Build(context.Background(), local, local, filepath.Join(root, "src"), vfs.BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	traces, err := GenerateTraces(TraceSparse, info, filepath.Join(root, "traces"), DefaultTraceOptions())
	if err != nil {
		t.Fatalf("GenerateTraces: %v", err)
	}
	run := func(trace TraceInfo, cacheDir string) SessionResult {
		t.Helper()
		result, err := RunSession(context.Background(), RunOptions{
			Snapshots:   local,
			Source:      local,
			Writes:      local,
			SnapshotID:  build.ID,
			Trace:       trace,
			Variant:     VariantOnDemand,
			Rep:         1,
			WorkDir:     t.TempDir(),
			CacheDir:    cacheDir,
			StateDir:    filepath.Join(root, "state"),
			CacheBytes:  1 << 20,
			MemoryBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("RunSession: %v", err)
		}
		return result
	}

	dirty := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(dirty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirty, "leftover"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run(traces[0], dirty); got.IsolationOK || got.CacheStartBytes == 0 {
		t.Fatalf("first session over a non-empty cache: ok=%v start=%d", got.IsolationOK, got.CacheStartBytes)
	}

	clean := filepath.Join(t.TempDir(), "cache")
	first := run(traces[0], clean)
	if !first.IsolationOK {
		t.Fatalf("cold first session marked invalid: %s", first.IsolationNote)
	}
	later := traces[0]
	later.Session = 2
	if got := run(later, clean); !got.IsolationOK {
		t.Fatalf("later session over a warm cache marked invalid: %s", got.IsolationNote)
	}
}

// TestRenderIsolationMarksInvalid checks the report text carries both the
// directories and the invalidation reason.
func TestRenderIsolationMarksInvalid(t *testing.T) {
	results := []SessionResult{{
		Variant:         VariantOnDemand,
		TraceKind:       "T1",
		Session:         1,
		CacheDir:        "/tmp/cache",
		SpoolDir:        "/tmp/spool",
		CacheStartBytes: 12,
		Invalid:         true,
		IsolationNote:   "cache directory was not empty: 12 bytes",
	}}
	text := renderIsolation(results)
	for _, want := range []string{"/tmp/cache", "/tmp/spool", "12", "INVALID"} {
		if !strings.Contains(text, want) {
			t.Fatalf("report lacks %q:\n%s", want, text)
		}
	}
}
