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
