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
	"bytes"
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

// chooserWith returns a chooser whose read estimate is already known.
func chooserWith(ratio float64) *AutoChooser {
	c := NewAutoChooser()
	c.ratio = ratio
	c.known = true
	return c
}

func TestAutoHardRules(t *testing.T) {
	cases := []struct {
		name       string
		stats      ManifestStats
		ratio      float64
		known      bool
		cacheBytes int64
		want       AutoMode
		text       string
	}{
		{"tiny manifest", ManifestStats{Bytes: mib, Files: 5000, Dirs: 100}, 0.01, true, 0, AutoOnDemand, "<= 4194304"},
		{"tiny unknown starts on demand", ManifestStats{Bytes: mib, Files: 5000, Dirs: 100}, 0, false, 0, AutoOnDemand, "<= 4194304"},
		{"tiny boundary", ManifestStats{Bytes: 4 * mib, Files: 5000, Dirs: 100}, 0.01, true, 0, AutoOnDemand, "<= 4194304"},
		{"just above tiny is on demand", ManifestStats{Bytes: 4*mib + 1, Files: 5000, Dirs: 100}, 0, false, 0, AutoOnDemand, "unknown"},
		{"unknown ratio starts on demand", ManifestStats{Bytes: 8 * mib, Files: 5000, Dirs: 100}, 0, false, 0, AutoOnDemand, "unknown"},
		{"above the restore ceiling", ManifestStats{Bytes: 65 * mib, Files: 5000, Dirs: 100}, 0.9, true, 0, AutoOnDemand, "> 67108864"},
		{"shadow ceiling boundary", ManifestStats{Bytes: 512 * mib, Files: 5000, Dirs: 100}, 0.9, true, 0, AutoOnDemand, "> 67108864"},
		{"medium high ratio", ManifestStats{Bytes: 32 * mib, Files: 5000, Dirs: 100}, 0.7, true, 0, AutoRestore, "read ratio"},
		{"small tree", ManifestStats{Bytes: 20 * mib, Files: 1200, Dirs: 100}, 0.2, true, 0, AutoRestore, "files"},
		{"larger tree low ratio", ManifestStats{Bytes: 20 * mib, Files: 1201, Dirs: 100}, 0.2, true, 0, AutoOnDemand, "read ratio"},
		{"low ratio", ManifestStats{Bytes: 48 * mib, Files: 5000, Dirs: 100}, 0.35, true, 0, AutoOnDemand, "read ratio"},
		{"cost model chooses on demand", ManifestStats{Bytes: 48 * mib, Files: 2000, Dirs: 100}, 0.5, true, 0, AutoOnDemand, "cost model"},
		{"cost model chooses restore", ManifestStats{Bytes: 48 * mib, Files: 20000, Dirs: 100}, 0.5, true, 0, AutoRestore, "cost model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewAutoChooser()
			if tc.known {
				c.ratio, c.known = tc.ratio, true
			}
			if tc.cacheBytes > 0 {
				c.ObserveCache("cache", tc.cacheBytes)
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

func TestAutoCacheShareSkipsRestore(t *testing.T) {
	stats := ManifestStats{Bytes: 48 * mib, Files: 20000, Dirs: 100}
	c := chooserWith(0.7)
	c.ObserveCache("cache", int64(0.83*float64(stats.Bytes)))
	decision := c.Choose(AutoInput{Stats: stats, SnapshotID: "snap", CacheID: "cache"})
	if decision.Mode != AutoOnDemand {
		t.Fatalf("mode = %s, want on demand when the cache already covers the snapshot", decision.Mode)
	}
	if !strings.Contains(decision.Reason, "cache share") {
		t.Fatalf("reason = %q", decision.Reason)
	}

	// Half-covered is not enough: the rule must not suppress a useful restore.
	c = chooserWith(0.7)
	c.ObserveCache("cache", stats.Bytes/2)
	decision = c.Choose(AutoInput{Stats: stats, SnapshotID: "snap", CacheID: "cache"})
	if decision.Mode != AutoRestore {
		t.Fatalf("mode = %s, want a restore at 50%% coverage", decision.Mode)
	}
	// A cache under a different ID says nothing about this session.
	c = chooserWith(0.7)
	c.ObserveCache("other-cache", stats.Bytes)
	decision = c.Choose(AutoInput{Stats: stats, SnapshotID: "snap", CacheID: "cache"})
	if decision.Mode != AutoRestore || decision.CacheKnown {
		t.Fatalf("decision = %+v, want a restore with no coverage signal", decision)
	}

	// A fully cached tiny snapshot is on demand too: the tiny rule wins.
	tiny := ManifestStats{Bytes: mib, Files: 100, Dirs: 10}
	c = chooserWith(0.1)
	c.ObserveCache("cache", tiny.Bytes)
	decision = c.Choose(AutoInput{Stats: tiny, SnapshotID: "snap", CacheID: "cache"})
	if decision.Mode != AutoOnDemand {
		t.Fatalf("tiny mode = %s, want on demand at full coverage", decision.Mode)
	}
}

func TestAutoLargeSnapshotRecordsShadowOnly(t *testing.T) {
	stats := ManifestStats{Bytes: 100 * mib, Files: 20000, Dirs: 100}
	decision := chooserWith(0.7).Choose(AutoInput{Stats: stats, SnapshotID: "snap", CacheID: "cache"})
	if decision.Mode != AutoOnDemand {
		t.Fatalf("mode = %s, want on demand", decision.Mode)
	}
	if decision.ShadowMode != AutoRestore {
		t.Fatalf("shadow = %s, want a restore for a 100 MiB snapshot at ratio 0.7", decision.ShadowMode)
	}
	if !strings.Contains(decision.ShadowReason, "cost model") {
		t.Fatalf("shadow reason = %q", decision.ShadowReason)
	}

	// Beyond the shadow ceiling there is no useful comparison to record.
	stats.Bytes = 600 * mib
	decision = chooserWith(0.7).Choose(AutoInput{Stats: stats, SnapshotID: "snap", CacheID: "cache"})
	if decision.Mode != AutoOnDemand || decision.ShadowMode != "" {
		t.Fatalf("decision = %+v", decision)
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
		Stats:      ManifestStats{Bytes: 48 * mib, Files: 20000, Dirs: 100},
		SnapshotID: "snap",
		CacheID:    "cache",
	}
	if decision := c.Choose(input); decision.Mode != AutoOnDemand {
		t.Fatalf("first decision = %s, want on demand because the ratio is unknown", decision.Mode)
	}

	// At 0.5 the cost model prefers a restore for this tree, but not immediately.
	c.ratio, c.known = 0.5, true
	first := c.Choose(input)
	if first.Mode != AutoOnDemand {
		t.Fatalf("switched without confirmation: %s", first)
	}
	if first.Target != AutoRestore || first.Streak != 1 {
		t.Fatalf("first hold = %+v", first)
	}
	if !strings.Contains(first.Reason, "hold") {
		t.Fatalf("reason = %q", first.Reason)
	}
	second := c.Choose(input)
	if second.Mode != AutoOnDemand || second.Streak != 2 {
		t.Fatalf("second decision = %+v, want a second hold", second)
	}
	third := c.Choose(input)
	if third.Mode != AutoRestore || third.Forced {
		t.Fatalf("third decision = %+v, want the switch", third)
	}
}

func TestAutoHysteresisHonorsMinimumResidence(t *testing.T) {
	c := NewAutoChooser()
	input := AutoInput{
		Stats:      ManifestStats{Bytes: 48 * mib, Files: 19000, Dirs: 100},
		SnapshotID: "snap",
		CacheID:    "cache",
	}
	// A hard rule switches immediately: session one is on demand, session two
	// restores at a high ratio.
	c.Choose(input)
	c.ratio, c.known = 0.7, true
	if decision := c.Choose(input); decision.Mode != AutoRestore {
		t.Fatalf("hard rule did not switch: %+v", decision)
	}
	// A cost-model switch back must wait three sessions. At 0.36 on demand is
	// about 11% cheaper, just outside the dead zone.
	c.ratio = 0.36
	for session := 3; session <= 4; session++ {
		if decision := c.Choose(input); decision.Mode != AutoRestore {
			t.Fatalf("session %d switched inside the residence window: %+v", session, decision)
		}
	}
	if decision := c.Choose(input); decision.Mode != AutoOnDemand {
		t.Fatalf("after the residence window = %+v, want the switch", decision)
	}
}

func TestAutoDeadZoneKeepsTheCurrentPath(t *testing.T) {
	c := NewAutoChooser()
	input := AutoInput{
		Stats:      ManifestStats{Bytes: 48 * mib, Files: 19000, Dirs: 100},
		SnapshotID: "snap",
		CacheID:    "cache",
	}
	c.Choose(input)
	c.ratio, c.known = 0.7, true
	if decision := c.Choose(input); decision.Mode != AutoRestore {
		t.Fatalf("high ratio did not switch: %+v", decision)
	}
	// At 0.4 a restore costs 49.9 MiB and on demand 48.9 MiB: within 2%, inside the
	// dead zone, so the current path stays.
	c.ratio = 0.4
	decision := c.Choose(input)
	if decision.Target != AutoRestore {
		t.Fatalf("target = %s, want the current path inside the dead zone", decision.Target)
	}
	if !strings.Contains(decision.TargetReason, "dead zone") {
		t.Fatalf("reason = %q", decision.TargetReason)
	}
}

func TestAutoForcedRecompute(t *testing.T) {
	c := NewAutoChooser()
	input := AutoInput{
		Stats:      ManifestStats{Bytes: 48 * mib, Files: 20000, Dirs: 100},
		SnapshotID: "snap-a",
		CacheID:    "cache-a",
	}
	c.Choose(input)
	c.ratio, c.known = 0.5, true
	c.Choose(input)

	// A twofold file count decides immediately.
	input.Stats.Files = 40000
	if decision := c.Choose(input); !decision.Forced || decision.Mode != AutoRestore {
		t.Fatalf("a twofold change did not force the decision: %+v", decision)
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
	if decision := c.Choose(input); decision.Mode != AutoRestore || !decision.Forced {
		t.Fatalf("cache change = %+v, want an immediate switch", decision)
	}
	// A different snapshot is one too.
	input.SnapshotID = "snap-b"
	c.ratio = 0.3
	if decision := c.Choose(input); decision.Mode != AutoOnDemand || !decision.Forced {
		t.Fatalf("snapshot change = %+v, want an immediate switch", decision)
	}
}

func TestPrewarmTimeoutFallsBack(t *testing.T) {
	// A sparse tree: 21 files over 8 MiB is well under the density limit, so
	// the gate allows the prewarm and the deadline is what stops it.
	spec := sparseSpec()
	info, local, build := buildTestSnapshot(t, spec)
	work := t.TempDir()
	result, err := RunSession(context.Background(), RunOptions{
		Snapshots:      local,
		Source:         local,
		Writes:         local,
		SnapshotID:     build.ID,
		Trace:          traceInfo(oneTrace(t, info, "t1-s1.jsonl"), "T1", 1),
		Variant:        VariantPrewarm,
		Rep:            1,
		WorkDir:        work,
		CacheDir:       filepath.Join(work, "cache"),
		CacheBytes:     8 * mib,
		MemoryBytes:    8 * mib,
		SessionID:      "prewarm-timeout",
		PrewarmTimeout: time.Nanosecond,
	})
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	if result.Prewarm == nil || !result.Prewarm.Allowed {
		t.Fatalf("prewarm = %+v, want the density gate to allow it", result.Prewarm)
	}
	if !result.Prewarm.Warm.Attempted || result.Prewarm.Warm.Fallback != "timeout" {
		t.Fatalf("warm = %+v, want a timeout", result.Prewarm.Warm)
	}
	if result.ReadErrors != 0 || result.Metrics.Reads == 0 || result.Metrics.BytesFetched == 0 {
		t.Fatalf("the session did not fall back to on-demand reads: %+v", result)
	}
}

func TestPrewarmContentMatchesOnDemand(t *testing.T) {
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
			warm := warmSnapshot(ctx, volume, 64*mib, PrewarmTimeout)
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
	if left.Prewarm != nil || right.Prewarm != nil {
		t.Fatal("an auto session ran a prewarm")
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

func TestAutoShortCircuitSkipsTheModel(t *testing.T) {
	cases := []struct {
		name    string
		stats   ManifestStats
		chooser *AutoChooser
		text    string
	}{
		{"above the restore ceiling", ManifestStats{Bytes: 65 * mib, Files: 10, Dirs: 1}, chooserWith(0.9), "> 67108864"},
		{"first session", ManifestStats{Bytes: 8 * mib, Files: 100, Dirs: 4}, NewAutoChooser(), "no session history"},
		{"tiny manifest", ManifestStats{Bytes: 4 * mib, Files: 100, Dirs: 4}, chooserWith(0.9), "<= 4194304"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := *tc.chooser
			decision, short := shortCircuit(tc.stats, tc.chooser)
			if !short {
				t.Fatal("shortCircuit = false, want a decision without the model")
			}
			if decision.Mode != AutoOnDemand || decision.Target != AutoOnDemand || !decision.ShortCircuit {
				t.Fatalf("decision = %+v, want on demand marked as a short circuit", decision)
			}
			if !strings.Contains(decision.Reason, tc.text) {
				t.Fatalf("reason %q does not mention %q", decision.Reason, tc.text)
			}
			if *tc.chooser != before {
				t.Fatal("the short circuit touched the model")
			}
		})
	}

	// A medium manifest with history still needs the model.
	if _, short := shortCircuit(ManifestStats{Bytes: 8 * mib, Files: 100}, chooserWith(0.5)); short {
		t.Fatal("a medium manifest with history must use the model")
	}
}

func TestAutoShortCircuitHandsOffToTheModel(t *testing.T) {
	medium := ManifestStats{Bytes: 8 * mib, Files: 5000, Dirs: 100}
	cases := []struct {
		name    string
		stats   ManifestStats
		chooser *AutoChooser
	}{
		{"above the ceiling", ManifestStats{Bytes: 65 * mib, Files: 100, Dirs: 4}, chooserWith(0.5)},
		{"tiny manifest", ManifestStats{Bytes: 2 * mib, Files: 100, Dirs: 4}, chooserWith(0.5)},
		{"first session", medium, NewAutoChooser()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, short := shortCircuit(tc.stats, tc.chooser); !short {
				t.Fatal("the first session did not short circuit")
			}
			// The short-circuited session still feeds the model.
			tc.chooser.Observe(0.5)
			if decision, short := shortCircuit(medium, tc.chooser); short {
				t.Fatalf("a medium manifest was short-circuited: %+v", decision)
			}
			decision := tc.chooser.Choose(AutoInput{Stats: medium, SnapshotID: "snap", CacheID: "cache"})
			if decision.Mode == "" || decision.Reason == "" || decision.ShortCircuit {
				t.Fatalf("Choose returned no model decision: %+v", decision)
			}
			if decision.Stats != medium {
				t.Fatalf("decision lost its inputs: %+v", decision.Stats)
			}
		})
	}
}

func TestAutoFirstSessionRunsOnDemandWithoutRestore(t *testing.T) {
	spec := sparseSpec()
	info, local, build := buildTestSnapshot(t, spec)
	work := t.TempDir()
	result, err := RunSession(context.Background(), RunOptions{
		Snapshots:   local,
		Source:      local,
		Writes:      local,
		SnapshotID:  build.ID,
		Trace:       traceInfo(oneTrace(t, info, "t1-s1.jsonl"), "T1", 1),
		Variant:     VariantAuto,
		Rep:         1,
		WorkDir:     work,
		CacheDir:    filepath.Join(work, "cache"),
		CacheBytes:  64 * mib,
		MemoryBytes: 16 * mib,
		SessionID:   "auto-first",
		Auto:        NewAutoChooser(),
	})
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	if result.Auto == nil || !result.Auto.Decision.ShortCircuit {
		t.Fatalf("decision = %+v, want a short circuit on the first session", result.Auto)
	}
	if result.Auto.Decision.Mode != AutoOnDemand {
		t.Fatalf("mode = %s, want on demand", result.Auto.Decision.Mode)
	}
	if result.RestoreBytes != 0 {
		t.Fatalf("the first session restored %d bytes", result.RestoreBytes)
	}
	if result.ReadErrors != 0 || result.Metrics.Reads == 0 {
		t.Fatalf("the session did not read: %+v", result)
	}
	if result.CacheBytes == 0 {
		t.Fatal("the on-demand session fetched nothing into the cache")
	}
}

func TestAutoRestorePathRestoresTheSnapshot(t *testing.T) {
	spec := sparseSpec()
	info, local, build := buildTestSnapshot(t, spec)
	work := t.TempDir()
	result, err := RunSession(context.Background(), RunOptions{
		Snapshots:   local,
		Source:      local,
		Writes:      local,
		SnapshotID:  build.ID,
		Trace:       traceInfo(oneTrace(t, info, "t1-s1.jsonl"), "T1", 1),
		Variant:     VariantAuto,
		Rep:         1,
		WorkDir:     work,
		CacheDir:    filepath.Join(work, "cache"),
		CacheBytes:  64 * mib,
		MemoryBytes: 16 * mib,
		SessionID:   "auto-restore",
		Auto:        chooserWith(0.9),
	})
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	if result.Auto == nil || result.Auto.Decision.Mode != AutoRestore {
		t.Fatalf("decision = %+v, want a restore", result.Auto)
	}
	if result.Metrics.Mode != "full" || result.RestoreBytes == 0 {
		t.Fatalf("A did not restore the snapshot: mode=%q restore=%d bytes", result.Metrics.Mode, result.RestoreBytes)
	}
	if result.CacheBytes != 0 {
		t.Fatalf("A populated the VFS cache with %d bytes", result.CacheBytes)
	}
	if result.ReadErrors != 0 || result.Metrics.Reads == 0 {
		t.Fatalf("the restored session did not read: %+v", result)
	}
	// A restore is not a prewarm: no bounded prefetch ran.
	if result.Prewarm != nil {
		t.Fatalf("the auto path reported a prewarm: %+v", result.Prewarm)
	}
}

func TestPrewarmDensityGate(t *testing.T) {
	// 101*2.36-119 = 119.36: 119 files pass, 120 do not.
	size := 2.36 * float64(mib)
	bytes := int64(size)
	if allowed, reason := AllowPrewarm(ManifestStats{Bytes: bytes, Files: 119}); !allowed {
		t.Fatalf("119 files at 2.36 MiB refused: %s", reason)
	}
	allowed, reason := AllowPrewarm(ManifestStats{Bytes: bytes, Files: 120})
	if allowed {
		t.Fatal("120 files at 2.36 MiB allowed, want a refusal")
	}
	if !strings.Contains(reason, "density") {
		t.Fatalf("reason = %q, want it to name the density", reason)
	}

	// A manifest under about 1.18 MiB has a negative limit, so nothing passes.
	if allowed, _ := AllowPrewarm(ManifestStats{Bytes: mib, Files: 1}); allowed {
		t.Fatal("a 1 MiB manifest allowed a prewarm")
	}
}

func TestPrewarmDensityGateAtEightMiB(t *testing.T) {
	// 101*8-119 = 689 at 8 MiB: 688 files pass and 689 do not.
	if allowed, reason := AllowPrewarm(ManifestStats{Bytes: 8 * mib, Files: 688}); !allowed {
		t.Fatalf("688 files at 8 MiB refused: %s", reason)
	}
	allowed, reason := AllowPrewarm(ManifestStats{Bytes: 8 * mib, Files: 689})
	if allowed {
		t.Fatal("689 files at 8 MiB allowed, want a refusal")
	}
	if !strings.Contains(reason, "density") {
		t.Fatalf("reason = %q, want it to name the density", reason)
	}
}

func TestPrewarmRefusedMatchesOnDemand(t *testing.T) {
	// The generator writes 1-40 KiB files, so a dense tree comes from indexing
	// a directory of small files instead: 400 files over 800 KiB is far above
	// the density limit.
	root := t.TempDir()
	source := filepath.Join(root, "src")
	for i := range 400 {
		file := filepath.Join(source, fmt.Sprintf("d%02d", i%7), fmt.Sprintf("f-%03d.txt", i))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(file, bytes.Repeat([]byte("x"), 2048), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	info, err := IndexSource(context.Background(), source, string(WorkloadHarness))
	if err != nil {
		t.Fatalf("IndexSource: %v", err)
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

	trace := traceInfo(writeTrace(t, "dense.jsonl", info.Files[:20]), "T1", 1)
	run := func(variant Variant, name string) SessionResult {
		work := t.TempDir()
		result, err := RunSession(context.Background(), RunOptions{
			Snapshots:   local,
			Source:      local,
			Writes:      local,
			SnapshotID:  build.ID,
			Trace:       trace,
			Variant:     variant,
			Rep:         1,
			WorkDir:     work,
			CacheDir:    filepath.Join(work, "cache"),
			CacheBytes:  64 * mib,
			MemoryBytes: 16 * mib,
			SessionID:   name,
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return result
	}
	prewarm := run(VariantPrewarm, "prewarm")
	plain := run(VariantOnDemand, "plain")

	if prewarm.Prewarm == nil {
		t.Fatal("the prewarm variant reported no gate decision")
	}
	if prewarm.Prewarm.Allowed {
		t.Fatalf("prewarm allowed on a dense tree: %+v", prewarm.Prewarm)
	}
	if prewarm.Prewarm.Warm.Attempted {
		t.Fatalf("a refused prewarm still ran: %+v", prewarm.Prewarm.Warm)
	}
	// A refused prewarm is the on-demand path: same reads, same bytes.
	if prewarm.Metrics.Reads != plain.Metrics.Reads ||
		prewarm.Metrics.BytesRequested != plain.Metrics.BytesRequested {
		t.Fatalf("refused prewarm reads %d/%d bytes, on demand reads %d/%d bytes",
			prewarm.Metrics.Reads, prewarm.Metrics.BytesRequested,
			plain.Metrics.Reads, plain.Metrics.BytesRequested)
	}
}

// sparseSpec returns a workload with one 8 MiB file and 20 small ones. It is
// above the tiny threshold and sparse enough for the prewarm density gate.
func sparseSpec() Spec {
	return Spec{
		Name:           WorkloadHarness,
		Files:          20,
		Dirs:           4,
		LargeFiles:     1,
		LargeFileBytes: 8 * mib,
		Seed:           5,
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
