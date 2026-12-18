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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// mib is one mebibyte as the chooser sees it.
const mib = int64(1 << 20)

// chooserWith returns a chooser whose estimate is already known.
func chooserWith(ratio float64) *AutoChooser {
	c := NewAutoChooser()
	c.ratio = ratio
	c.known = true
	return c
}

func TestAutoHardRules(t *testing.T) {
	cases := []struct {
		name  string
		stats ManifestStats
		ratio float64
		known bool
		want  AutoMode
		text  string
	}{
		{"tiny manifest", ManifestStats{Bytes: mib, Files: 5000, Dirs: 100}, 0.01, true, AutoWarm, "<= 4194304"},
		{"tiny boundary", ManifestStats{Bytes: 4 * mib, Files: 5000, Dirs: 100}, 0.01, true, AutoWarm, "<= 4194304"},
		{"just above tiny", ManifestStats{Bytes: 4*mib + 1, Files: 5000, Dirs: 100}, 0.01, true, AutoOnDemand, "read ratio"},
		{"huge manifest", ManifestStats{Bytes: 600 * mib, Files: 5000, Dirs: 100}, 0, false, AutoOnDemand, ">= 536870912"},
		{"huge boundary", ManifestStats{Bytes: 512 * mib, Files: 5000, Dirs: 100}, 0.9, true, AutoOnDemand, ">= 536870912"},
		{"unknown ratio", ManifestStats{Bytes: 8 * mib, Files: 5000, Dirs: 100}, 0, false, AutoWarm, "unknown"},
		{"medium high ratio", ManifestStats{Bytes: 32 * mib, Files: 5000, Dirs: 100}, 0.7, true, AutoWarm, "read ratio"},
		{"small tree", ManifestStats{Bytes: 20 * mib, Files: 1200, Dirs: 100}, 0.2, true, AutoWarm, "files"},
		{"large tree low ratio", ManifestStats{Bytes: 20 * mib, Files: 1201, Dirs: 100}, 0.2, true, AutoOnDemand, "read ratio"},
		{"low ratio", ManifestStats{Bytes: 100 * mib, Files: 5000, Dirs: 100}, 0.35, true, AutoOnDemand, "read ratio"},
		{"cost model chooses on demand", ManifestStats{Bytes: 100 * mib, Files: 5000, Dirs: 100}, 0.5, true, AutoOnDemand, "cost model"},
		{"cost model chooses warm", ManifestStats{Bytes: 100 * mib, Files: 50000, Dirs: 100}, 0.4, true, AutoWarm, "cost model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewAutoChooser()
			if tc.known {
				c.ratio, c.known = tc.ratio, true
			}
			decision := c.Choose(AutoInput{Stats: tc.stats, SnapshotID: "snap", CacheID: "cache"})
			if decision.Mode != tc.want {
				t.Fatalf("mode = %s, want %s (%s)", decision.Mode, tc.want, decision)
			}
			if !strings.Contains(decision.Reason, tc.text) {
				t.Fatalf("reason %q does not mention %q", decision.Reason, tc.text)
			}
			if decision.Stats != tc.stats {
				t.Fatalf("decision lost its inputs: %+v", decision.Stats)
			}
		})
	}
}

func TestAutoRatioIsAHalfLifeTwoEWMA(t *testing.T) {
	c := NewAutoChooser()
	if _, known := c.Ratio(); known {
		t.Fatal("a fresh chooser has no estimate")
	}
	c.Observe(1)
	if ratio, known := c.Ratio(); !known || ratio != 1 {
		t.Fatalf("first estimate = %v, %t", ratio, known)
	}
	c.Observe(0)
	if ratio, _ := c.Ratio(); ratio < 0.70 || ratio > 0.72 {
		t.Fatalf("one session later ratio = %v, want about 0.707", ratio)
	}
	c.Observe(0)
	if ratio, _ := c.Ratio(); ratio < 0.49 || ratio > 0.51 {
		t.Fatalf("two sessions later ratio = %v, want about 0.5", ratio)
	}
	// A ratio outside [0, 1] is a caller bug, not evidence of a read larger
	// than the snapshot.
	c.Observe(2)
	if ratio, _ := c.Ratio(); ratio > 1 {
		t.Fatalf("ratio = %v", ratio)
	}
}

func TestAutoHysteresisNeedsResidenceAndConfirmation(t *testing.T) {
	c := NewAutoChooser()
	input := AutoInput{
		Stats:      ManifestStats{Bytes: 100 * mib, Files: 30000, Dirs: 100},
		SnapshotID: "snap",
		CacheID:    "cache",
	}
	if decision := c.Choose(input); decision.Mode != AutoWarm {
		t.Fatalf("first decision = %s, want warm because the ratio is unknown", decision.Mode)
	}

	// At 0.5 the cost model still prefers warming this tree.
	c.ratio, c.known = 0.5, true
	for range 2 {
		if decision := c.Choose(input); decision.Mode != AutoWarm {
			t.Fatalf("decision = %s, want warm at ratio 0.5", decision.Mode)
		}
	}
	// At 0.4 on demand is 14% cheaper, but a switch needs confirmation.
	c.ratio = 0.4
	first := c.Choose(input)
	if first.Mode != AutoWarm {
		t.Fatalf("switched without confirmation: %s", first)
	}
	if first.Target != AutoOnDemand || first.Streak != 1 {
		t.Fatalf("first hold = %+v", first)
	}
	if !strings.Contains(first.Reason, "hold") {
		t.Fatalf("reason = %q", first.Reason)
	}
	second := c.Choose(input)
	if second.Mode != AutoOnDemand || second.Forced {
		t.Fatalf("second decision = %+v, want the switch", second)
	}
}

func TestAutoHysteresisHonorsMinimumResidence(t *testing.T) {
	c := NewAutoChooser()
	input := AutoInput{
		Stats:      ManifestStats{Bytes: 100 * mib, Files: 50000, Dirs: 100},
		SnapshotID: "snap",
		CacheID:    "cache",
	}
	// A hard rule switches immediately, so the switch is at session one.
	c.Choose(input)
	c.ratio, c.known = 0.2, true
	switched := c.Choose(input)
	if switched.Mode != AutoOnDemand {
		t.Fatalf("hard rule did not switch: %+v", switched)
	}
	// A cost-model switch back to warm must wait three sessions.
	c.ratio = 0.5
	for session := 2; session <= 3; session++ {
		decision := c.Choose(input)
		if decision.Mode != AutoOnDemand {
			t.Fatalf("session %d switched inside the residence window: %+v", session, decision)
		}
	}
	switchedBack := c.Choose(input)
	if switchedBack.Mode != AutoWarm {
		t.Fatalf("after the residence window = %+v, want the switch", switchedBack)
	}
}

func TestAutoDeadZoneKeepsTheCurrentPath(t *testing.T) {
	c := NewAutoChooser()
	input := AutoInput{
		Stats:      ManifestStats{Bytes: 100 * mib, Files: 42000, Dirs: 100},
		SnapshotID: "snap",
		CacheID:    "cache",
	}
	c.Choose(input)
	c.ratio, c.known = 0.3, true
	if decision := c.Choose(input); decision.Mode != AutoOnDemand {
		t.Fatalf("low ratio did not switch: %+v", decision)
	}
	// At 0.4 the costs are within 5%, inside the dead zone.
	c.ratio = 0.4
	decision := c.Choose(input)
	if decision.Target != AutoOnDemand {
		t.Fatalf("target = %s, want the current path inside the dead zone", decision.Target)
	}
	if !strings.Contains(decision.TargetReason, "dead zone") {
		t.Fatalf("reason = %q", decision.TargetReason)
	}
}

func TestAutoForcedRecompute(t *testing.T) {
	c := NewAutoChooser()
	input := AutoInput{
		Stats:      ManifestStats{Bytes: 50 * mib, Files: 15000, Dirs: 100},
		SnapshotID: "snap-a",
		CacheID:    "cache-a",
	}
	c.Choose(input)
	c.ratio, c.known = 0.5, true
	c.Choose(input)

	// A twofold manifest change decides immediately.
	input.Stats = ManifestStats{Bytes: 100 * mib, Files: 30000, Dirs: 200}
	if decision := c.Choose(input); !decision.Forced {
		t.Fatalf("a twofold change did not force a decision: %+v", decision)
	}

	// Get into on demand, then make on demand expensive again.
	c.ratio = 0.3
	if decision := c.Choose(input); decision.Mode != AutoOnDemand {
		t.Fatalf("low ratio = %+v", decision)
	}
	c.ratio = 0.5
	if decision := c.Choose(input); decision.Mode != AutoOnDemand || decision.Forced {
		t.Fatalf("unforced session should stay: %+v", decision)
	}
	// A different cache is a material change and decides now.
	input.CacheID = "cache-b"
	if decision := c.Choose(input); decision.Mode != AutoWarm || !decision.Forced {
		t.Fatalf("cache change = %+v, want an immediate switch", decision)
	}
	// A different snapshot is one too.
	input.SnapshotID = "snap-b"
	c.ratio = 0.3
	if decision := c.Choose(input); decision.Mode != AutoOnDemand || !decision.Forced {
		t.Fatalf("snapshot change = %+v, want an immediate switch", decision)
	}
}

func TestAutoWarmTimeoutFallsBack(t *testing.T) {
	info, local, build := buildTestSnapshot(t, smallSpec())
	work := t.TempDir()
	result, err := RunSession(context.Background(), RunOptions{
		Snapshots:       local,
		Source:          local,
		Writes:          local,
		SnapshotID:      build.ID,
		Trace:           traceInfo(oneTrace(t, info, "t1-s1.jsonl"), "T1", 1),
		Variant:         VariantAuto,
		Rep:             1,
		WorkDir:         work,
		CacheDir:        filepath.Join(work, "cache"),
		CacheBytes:      8 * mib,
		MemoryBytes:     8 * mib,
		SessionID:       "auto-timeout",
		AutoWarmTimeout: time.Nanosecond,
	})
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	if result.Auto == nil || result.Auto.Decision.Mode != AutoWarm {
		t.Fatalf("decision = %+v", result.Auto)
	}
	if !result.Auto.Warm.Attempted || result.Auto.Warm.Fallback != "timeout" {
		t.Fatalf("warm = %+v, want a timeout", result.Auto.Warm)
	}
	if result.ReadErrors != 0 || result.Metrics.Reads == 0 || result.Metrics.BytesFetched == 0 {
		t.Fatalf("the session did not fall back to on-demand reads: %+v", result)
	}
}

func TestAutoWarmContentMatchesOnDemand(t *testing.T) {
	info, local, build := buildTestSnapshot(t, smallSpec())
	ctx := context.Background()

	readAll := func(name string, cached bool) map[string]string {
		dir := t.TempDir()
		cache, err := store.OpenCache(store.CacheOptions{
			Source:         local,
			MemoryBytes:    8 * mib,
			DiskDir:        filepath.Join(dir, "cache"),
			DiskBytes:      32 * mib,
			VerifyDiskRead: true,
		})
		if err != nil {
			t.Fatalf("%s: OpenCache: %v", name, err)
		}
		defer cache.Close()
		volume, err := vfs.Open(ctx, vfs.Options{
			Snapshots: local,
			Objects:   cache,
			Writes:    local,
			ID:        build.ID,
			SpoolDir:  filepath.Join(dir, "spool"),
		})
		if err != nil {
			t.Fatalf("%s: Open: %v", name, err)
		}
		defer volume.Close()
		if cached {
			warm := warmSnapshot(ctx, volume, 64*mib, AutoWarmTimeout)
			if !warm.Complete || warm.Fallback != "" {
				t.Fatalf("%s: warm = %+v", name, warm)
			}
		}
		out := make(map[string]string, len(info.Files))
		for _, file := range info.Files {
			handle, err := volume.Open(ctx, file.Path, os.O_RDONLY, 0)
			if err != nil {
				t.Fatalf("%s: open %s: %v", name, file.Path, err)
			}
			buf := make([]byte, file.Size)
			n, err := handle.ReadAt(buf, 0)
			if err != nil && n == 0 {
				t.Fatalf("%s: read %s: %v", name, file.Path, err)
			}
			if n != len(buf) {
				t.Fatalf("%s: read %s returned %d of %d bytes", name, file.Path, n, len(buf))
			}
			handle.Close()
			out[file.Path] = string(buf)
		}
		return out
	}

	warm := readAll("warm", true)
	cold := readAll("cold", false)
	for _, file := range info.Files {
		if warm[file.Path] != cold[file.Path] {
			t.Fatalf("%s differs between the warm and on-demand paths", file.Path)
		}
		source, err := os.ReadFile(filepath.Join(info.Root, filepath.FromSlash(file.Path)))
		if err != nil {
			t.Fatalf("read source %s: %v", file.Path, err)
		}
		if warm[file.Path] != string(source) {
			t.Fatalf("%s differs from the source", file.Path)
		}
	}
}

func TestAutoDecisionIgnoresPathSets(t *testing.T) {
	spec := Spec{Name: WorkloadHarness, Files: 1500, TargetBytes: 8 * mib, Dirs: 60, Seed: 11}
	info, local, build := buildTestSnapshot(t, spec)
	if len(info.Files) < 40 {
		t.Fatalf("workload has %d files", len(info.Files))
	}
	first := writeTrace(t, "first.jsonl", info.Files[:10])
	second := writeTrace(t, "second.jsonl", info.Files[20:30])

	run := func(name string, trace string) SessionResult {
		work := t.TempDir()
		result, err := RunSession(context.Background(), RunOptions{
			Snapshots:   local,
			Source:      local,
			Writes:      local,
			SnapshotID:  build.ID,
			Trace:       traceInfo(trace, "T3", 1),
			Variant:     VariantAuto,
			Rep:         1,
			WorkDir:     work,
			CacheDir:    filepath.Join(work, "cache"),
			CacheBytes:  64 * mib,
			MemoryBytes: 16 * mib,
			SessionID:   name,
			Auto:        chooserWith(0.5),
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return result
	}
	left := run("left", first)
	right := run("right", second)
	if left.Auto == nil || right.Auto == nil {
		t.Fatal("auto result missing")
	}
	if left.Auto.Decision.Mode != right.Auto.Decision.Mode {
		t.Fatalf("decisions differ: %+v vs %+v", left.Auto.Decision, right.Auto.Decision)
	}
	if left.Auto.Decision.Mode != AutoOnDemand {
		t.Fatalf("mode = %s, want on demand for this manifest and ratio", left.Auto.Decision.Mode)
	}
	if left.Auto.Decision.Stats != right.Auto.Decision.Stats {
		t.Fatalf("stats differ: %+v vs %+v", left.Auto.Decision.Stats, right.Auto.Decision.Stats)
	}
	if left.Auto.Warm.Attempted || right.Auto.Warm.Attempted {
		t.Fatal("an on-demand session warmed")
	}

	// Without auto, the same run is the plain on-demand variant.
	work := t.TempDir()
	plain, err := RunSession(context.Background(), RunOptions{
		Snapshots:   local,
		Source:      local,
		Writes:      local,
		SnapshotID:  build.ID,
		Trace:       traceInfo(first, "T3", 1),
		Variant:     VariantOnDemand,
		Rep:         1,
		WorkDir:     work,
		CacheDir:    filepath.Join(work, "cache"),
		CacheBytes:  64 * mib,
		MemoryBytes: 16 * mib,
		SessionID:   "plain",
	})
	if err != nil {
		t.Fatalf("plain: %v", err)
	}
	if plain.Auto != nil {
		t.Fatalf("the on-demand variant grew an auto result: %+v", plain.Auto)
	}
	if plain.ReadErrors != 0 || plain.Metrics.Reads == 0 {
		t.Fatalf("plain on-demand run = %+v", plain)
	}
}

// buildTestSnapshot generates a workload, builds the snapshot, and returns the
// store the sessions read from.
func buildTestSnapshot(t *testing.T, spec Spec) (WorkloadInfo, *store.Local, vfs.BuildResult) {
	t.Helper()
	root := t.TempDir()
	info, err := Generate(context.Background(), spec, filepath.Join(root, "src"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	local, err := store.OpenLocal(filepath.Join(root, "store"))
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	build, err := vfs.Build(context.Background(), local, local, info.Root, vfs.BuildOptions{
		Layout: format.DefaultLayout(),
		Source: info.Root,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return info, local, build
}

// oneTrace writes a sparse trace over the first files of the workload.
func oneTrace(t *testing.T, info WorkloadInfo, name string) string {
	t.Helper()
	limit := min(8, len(info.Files))
	return writeTrace(t, name, info.Files[:limit])
}

// writeTrace writes one JSONL trace that reads the given files.
func writeTrace(t *testing.T, name string, files []FileInfo) string {
	t.Helper()
	var builder strings.Builder
	for _, file := range files {
		builder.WriteString(fmt.Sprintf("{\"op\":\"readat\",\"path\":%q,\"offset\":0,\"length\":4096}\n", file.Path))
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(builder.String()), 0o644); err != nil {
		t.Fatalf("write trace: %v", err)
	}
	return path
}

// traceInfo describes a trace file for RunOptions.
func traceInfo(path, kind string, session int) TraceInfo {
	return TraceInfo{Kind: TraceKind(kind), Session: session, Path: path}
}
