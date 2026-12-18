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

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/bench"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// runBench generates workloads and traces, runs the variants, and writes a
// report with the raw sessions next to the summary.
func runBench(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	work := fs.String("work", envDefault("WS_VFS_WORK"), "scratch directory (env WS_VFS_WORK)")
	out := fs.String("out", "", "report directory (default: <work>/reports)")
	workloadFlag := fs.String("workload", "W1", "workload: W1, W2, or all")
	traceFlag := fs.String("trace", "all", "traces: T1, T2, T3, or all")
	repeats := fs.Int("repeats", 3, "repetitions per variant")
	scale := fs.Float64("scale", 1, "workload scale; 1.0 is the documented size")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "persistent cache quota per variant")
	memoryBytes := fs.Int64("memory-bytes", 256<<20, "in-process cache size")
	treePrefetch := fs.Int("tree-prefetch", 0, "metadata-only child tree prefetch queue (0 disables)")
	pocCommit := fs.String("poc-commit", buildCommit(), "source commit the binary was built from (default: build info)")
	pocTree := fs.String("poc-tree", "", "source tree the binary was built from")
	variantsFlag := fs.String("variants", "A,B,C", "variants to run: A, B, C, H, W (W is the bounded prewarm experiment)")
	policy := &policyFlags{}
	policy.register(fs)
	auto := fs.Bool("auto", false, "add the auto A/B variant to the comparison")
	source := fs.String("source", "", "benchmark an existing directory instead of a generated workload")
	name := fs.String("name", "", "workload label for --source (default: the directory name)")
	bundle := fs.Bool("bundle", false, "load directory metadata in bundles when a VFS opens")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *repeats < 1 {
		return fmt.Errorf("--repeats must be at least 1")
	}
	traceKinds, err := parseTraces(*traceFlag)
	if err != nil {
		return err
	}
	variants, err := parseVariants(*variantsFlag)
	if err != nil {
		return err
	}
	basePolicy, err := policy.config(access.ModeAuto, *cacheBytes)
	if err != nil {
		return err
	}
	var workloads []bench.Workload
	if *source == "" {
		workloads, err = parseWorkloads(*workloadFlag)
		if err != nil {
			return err
		}
	} else {
		label := *name
		if label == "" {
			label = filepath.Base(filepath.Clean(*source))
		}
		workloads = []bench.Workload{bench.Workload(label)}
	}
	base := *work
	if base == "" {
		base = os.TempDir()
	}
	runRoot, err := scratchDir(base, "wsvfs-bench-*")
	if err != nil {
		return err
	}
	reportRoot := *out
	if reportRoot == "" {
		reportRoot = filepath.Join(runRoot, "reports")
	}
	fmt.Fprintf(os.Stderr, "bench: scratch %s\nbench: reports %s\n", runRoot, reportRoot)

	for _, workload := range workloads {
		if err := runOneWorkload(ctx, workload, *source, runRoot, reportRoot, traceKinds, variants, *repeats, *scale, *cacheBytes, *memoryBytes, *treePrefetch, *pocCommit, *pocTree, basePolicy, *auto, *bundle); err != nil {
			return fmt.Errorf("%s: %w", workload, err)
		}
	}
	return nil
}

// buildCommit reports the VCS revision the binary was built from, so a report
// names its source instead of trusting whoever ran it. A build from modified
// sources is marked dirty: its numbers are not reproducible from that commit.
func buildCommit() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	revision, dirty := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			dirty = setting.Value == "true"
		}
	}
	if dirty {
		return revision + "-dirty"
	}
	return revision
}

// parseVariants expands the variants flag.
func parseVariants(value string) ([]bench.Variant, error) {
	var out []bench.Variant
	for _, item := range strings.Split(value, ",") {
		switch strings.ToUpper(strings.TrimSpace(item)) {
		case "A":
			out = append(out, bench.VariantFull)
		case "B":
			out = append(out, bench.VariantOnDemand)
		case "C":
			out = append(out, bench.VariantAdaptive)
		case "H":
			out = append(out, bench.VariantColdstart)
		case "W":
			out = append(out, bench.VariantPrewarm)
		case "":
		default:
			return nil, fmt.Errorf("unknown variant %q", item)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--variants selects nothing")
	}
	return out, nil
}

// variantPolicy adapts the base policy to one variant. H is the cold-start
// injection point: the same on-demand path as B, with the heuristic on.
func variantPolicy(base access.Config, variant bench.Variant) access.Config {
	cfg := base
	switch variant {
	case bench.VariantOnDemand, bench.VariantAuto, bench.VariantPrewarm:
		// auto and the prewarm experiment compare against the plain on-demand
		// path. Leaving the adaptive policy on would make them pay a model the
		// other arms do not run.
		cfg.Mode = access.ModeOff
		cfg.Prefetch = access.PrefetchOff
		cfg.Coldstart = access.ColdstartOff
		cfg.Retention = false
	case bench.VariantAdaptive:
		cfg.Mode = access.ModeAuto
		// C measures the learned prefetch, so it turns the strategy on. Without
		// this, C would be B plus retention hints and the gates would never be
		// exercised.
		cfg.Prefetch = access.PrefetchHybrid
	case bench.VariantColdstart:
		cfg.Mode = access.ModeAuto
		cfg.Prefetch = access.PrefetchOff
		cfg.Coldstart = access.ColdstartOn
	}
	return cfg
}

// parseWorkloads expands the workload flag.
func parseWorkloads(value string) ([]bench.Workload, error) {
	switch strings.ToLower(value) {
	case "all":
		return []bench.Workload{bench.WorkloadHarness, bench.WorkloadAsset}, nil
	case "w1":
		return []bench.Workload{bench.WorkloadHarness}, nil
	case "w2":
		return []bench.Workload{bench.WorkloadAsset}, nil
	default:
		return nil, fmt.Errorf("unknown workload %q", value)
	}
}

// parseTraces expands the trace flag.
func parseTraces(value string) ([]bench.TraceKind, error) {
	switch strings.ToUpper(value) {
	case "ALL":
		return []bench.TraceKind{bench.TraceSparse, bench.TraceFullScan, bench.TraceRepeat}, nil
	case "T1":
		return []bench.TraceKind{bench.TraceSparse}, nil
	case "T2":
		return []bench.TraceKind{bench.TraceFullScan}, nil
	case "T3":
		return []bench.TraceKind{bench.TraceRepeat}, nil
	default:
		return nil, fmt.Errorf("unknown trace %q", value)
	}
}

// warmupSessions is how many unmeasured learning sessions C gets on T1 and T2.
const warmupSessions = 2

// runOneWorkload generates or indexes a workload, snapshots it, generates
// traces, runs the variants, and writes one report.
func runOneWorkload(ctx context.Context, workload bench.Workload, sourceRoot, runRoot, reportRoot string, kinds []bench.TraceKind, variants []bench.Variant, repeats int, scale float64, cacheBytes, memoryBytes int64, treePrefetch int, pocCommit, pocTree string, basePolicy access.Config, auto, bundle bool) error {
	workloadDir := filepath.Join(runRoot, strings.ToLower(string(workload)))
	sourceDir := filepath.Join(workloadDir, "src")
	storeDir := filepath.Join(workloadDir, "store")
	traceRoot := filepath.Join(workloadDir, "traces")
	var info bench.WorkloadInfo
	var err error
	if sourceRoot != "" {
		sourceDir = sourceRoot
		fmt.Fprintf(os.Stderr, "bench: indexing %s as %s\n", sourceDir, workload)
		info, err = bench.IndexSource(ctx, sourceDir, string(workload))
	} else {
		fmt.Fprintf(os.Stderr, "bench: generating %s into %s\n", workload, sourceDir)
		info, err = bench.Generate(ctx, bench.SpecFor(workload, scale), sourceDir)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bench: %s has %d files, %d bytes\n", workload, len(info.Files), info.Bytes)

	local, err := store.OpenLocal(storeDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bench: building snapshot\n")
	build, err := vfs.Build(ctx, local, local, sourceDir, vfs.BuildOptions{
		Layout:      format.DefaultLayout(),
		IgnoreMTime: false,
		Source:      sourceDir,
		ToolVersion: version,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bench: snapshot %s (%d new objects, %d new bytes, %s)\n",
		build.ID, build.NewObjects, build.NewBytes, build.Duration.Round(time.Millisecond))

	tracesByKind := make(map[bench.TraceKind][]bench.TraceInfo, len(kinds))
	var allTraces []bench.TraceInfo
	for _, kind := range kinds {
		dir := filepath.Join(traceRoot, string(kind))
		traces, err := bench.GenerateTraces(kind, info, dir, bench.DefaultTraceOptions())
		if err != nil {
			return err
		}
		tracesByKind[kind] = traces
		allTraces = append(allTraces, traces...)
		for _, trace := range traces {
			fmt.Fprintf(os.Stderr, "bench: trace %s session %d: %d ops, %d files\n", trace.Kind, trace.Session, trace.Ops, trace.Files)
		}
	}

	var results []bench.SessionResult
	invalidGroups := make(map[string]bool)
	for rep := 1; rep <= repeats; rep++ {
		order := append([]bench.Variant(nil), variants...)
		if auto && !slices.Contains(order, bench.VariantAuto) {
			order = append(order, bench.VariantAuto)
		}
		if rep%2 == 0 {
			slices.Reverse(order)
		}
		for _, variant := range order {
			// The chooser lives for one repetition: a session may learn from
			// the sessions before it, but never from another measurement.
			var chooser *bench.AutoChooser
			if variant == bench.VariantAuto {
				chooser = bench.NewAutoChooser()
			}
			for _, kind := range kinds {
				traces := tracesByKind[kind]
				groupKey := fmt.Sprintf("%s/%s/rep%d", variant, kind, rep)
				repDir := filepath.Join(workloadDir, "runs", fmt.Sprintf("rep%d", rep), string(variant), string(kind))
				cacheDir := filepath.Join(repDir, "cache")
				stateDir := filepath.Join(repDir, "state")
				if err := os.MkdirAll(repDir, 0o755); err != nil {
					return err
				}
				// T1 and T2 have a single session; C learns in an unmeasured
				// warm-up with its own cache, so the model's effect is not
				// confused with cache reuse.
				if variant == bench.VariantAdaptive && kind != bench.TraceRepeat {
					// The model needs two sessions of evidence before a path
					// reaches the default score threshold.
					for warmup := 1; warmup <= warmupSessions; warmup++ {
						if err := runWarmup(ctx, local, build.ID, traces[0], filepath.Join(repDir, fmt.Sprintf("warmup-cache-%d", warmup)), stateDir, workload, cacheBytes, memoryBytes, treePrefetch, variantPolicy(basePolicy, variant)); err != nil {
							return err
						}
						if err := os.RemoveAll(filepath.Join(repDir, fmt.Sprintf("warmup-cache-%d", warmup))); err != nil {
							return err
						}
					}
				}
				for _, trace := range traces {
					learning := variant == bench.VariantAdaptive && kind == bench.TraceRepeat && trace.Session <= 3
					sessionDir := filepath.Join(repDir, fmt.Sprintf("s%d", trace.Session))
					if err := os.MkdirAll(sessionDir, 0o755); err != nil {
						return err
					}
					result, err := bench.RunSession(ctx, bench.RunOptions{
						Snapshots:    local,
						Source:       local,
						Writes:       local,
						SnapshotID:   build.ID,
						Trace:        trace,
						Variant:      variant,
						Rep:          rep,
						WorkDir:      sessionDir,
						CacheDir:     cacheDir,
						StateDir:     stateDir,
						CacheBytes:   cacheBytes,
						MemoryBytes:  memoryBytes,
						WorkspaceID:  string(workload),
						SessionID:    fmt.Sprintf("%s-%s-r%d-s%d", workload, variant, rep, trace.Session),
						Policy:       variantPolicy(basePolicy, variant),
						TreePrefetch: treePrefetch,
						Auto:         chooser,
						BundleTree:   bundle,
					})
					if err != nil {
						return fmt.Errorf("%s %s rep %d session %d: %w", variant, kind, rep, trace.Session, err)
					}
					if invalidGroups[groupKey] {
						result.Invalid = true
					}
					if !result.IsolationOK {
						// One warm start invalidates the whole arm, not just the
						// session that noticed it.
						invalidGroups[groupKey] = true
						result.Invalid = true
						fmt.Fprintf(os.Stderr, "bench: %s invalidated: %s\n", groupKey, result.IsolationNote)
					}
					result.Workload = string(workload)
					if learning {
						fmt.Fprintf(os.Stderr, "bench: %s %s rep %d s%d learning (not measured), model sessions %d\n",
							variant, kind, rep, trace.Session, result.Metrics.ModelSessions)
						continue
					}
					results = append(results, result)
					if result.Auto != nil {
						fmt.Fprintf(os.Stderr, "bench: auto %s rep %d s%d %s\n", kind, rep, trace.Session, result.Auto.Decision)
					}
					if result.Prewarm != nil {
						fmt.Fprintf(os.Stderr, "bench: prewarm %s rep %d s%d allowed=%t reason=%q\n",
							kind, rep, trace.Session, result.Prewarm.Allowed, result.Prewarm.Reason)
						if result.Prewarm.Warm.Attempted {
							fmt.Fprintf(os.Stderr, "bench: prewarm %s rep %d s%d warm files=%d bytes=%d ms=%d complete=%t budget=%t fallback=%q\n",
								kind, rep, trace.Session, result.Prewarm.Warm.Files, result.Prewarm.Warm.Bytes,
								result.Prewarm.Warm.Ms, result.Prewarm.Warm.Complete, result.Prewarm.Warm.Budget,
								result.Prewarm.Warm.Fallback)
						}
					}
					if result.Bundle.Objects > 0 {
						fmt.Fprintf(os.Stderr, "bench: %s %s rep %d s%d bundle batches=%d objects=%d bytes=%d\n",
							variant, kind, rep, trace.Session, result.Bundle.Batches, result.Bundle.Objects, result.Bundle.Bytes)
					}
					fmt.Fprintf(os.Stderr, "bench: %s %s rep %d s%d first_read=%dµs fetched=%d peak=%d hit=%.2f gate=%s\n",
						variant, kind, rep, trace.Session, result.Metrics.FirstReadUs,
						result.Metrics.BytesFetched, result.DiskPeakBytes, result.Metrics.HitRatio, result.Metrics.GateBlocked)
				}
			}
		}
	}

	meta := bench.Meta{
		StartedAt:  time.Now().UTC(),
		Scale:      scale,
		Repeats:    repeats,
		Workload:   info,
		Build:      build,
		SnapshotID: string(build.ID),
		Traces:     allTraces,
		Environment: map[string]string{
			"goVersion":   runtime.Version(),
			"goos":        runtime.GOOS,
			"goarch":      runtime.GOARCH,
			"cpus":        fmt.Sprintf("%d", runtime.NumCPU()),
			"gomaxprocs":  fmt.Sprintf("%d", runtime.GOMAXPROCS(0)),
			"cacheBytes":  fmt.Sprintf("%d", cacheBytes),
			"memoryBytes": fmt.Sprintf("%d", memoryBytes),
		},
		Commands:  []string{strings.Join(os.Args, " ")},
		L1Bytes:   memoryBytes,
		PocCommit: pocCommit,
		PocTree:   pocTree,
		Notes: []string{
			"A restores the whole snapshot before its first read, so its first-read latency includes the restore.",
			"Disk peak samples the cache and spool every 100 ms; for A it is the size of the restored tree.",
			"T3 sessions 1-3 of C are learning sessions and are excluded from the summary.",
			"C on T1 and T2 starts from one unmeasured warm-up session with a separate cache, so the model effect is not mixed with cache reuse.",
			"Cache quotas and budgets are per variant and repetition; the store and the source tree are shared.",
			"Every arm writes to its own cache and spool directory. The first session of an arm must start with both directories empty and with L1 and L2 hits at zero; otherwise the arm is marked invalid and excluded from the summary.",
			"Later sessions of one arm may reuse its cache, because T3 measures reuse across sessions.",
			"Cold-start warm-ups use their own cache directories and are deleted before the measured session starts.",
		},
	}
	if auto {
		meta.Notes = append(meta.Notes,
			"auto decides from manifest bytes, file count, directory count, and an EWMA of the session read share; it never sees paths, names, or trace contents.",
			"A manifest above 64 MiB, a first session with no history, and a manifest at or below 4 MiB start on demand without loading the model.",
			"An auto A session restores the snapshot; a prewarm is never used as A. The bounded prewarm is the separate W variant.",
			"auto shares the persistent cache between its sessions, so an on-demand session can serve the next one from cache.",
		)
	}
	if bundle {
		meta.Notes = append(meta.Notes,
			"bundle loads directory tree objects at open in batches of at most 512 KiB and 256 objects. It fetches metadata only and does not change what a read returns.",
		)
	}
	rows := bench.Summarize(results)
	if p50, ok := bench.HotSetP50(rows); ok && memoryBytes > 0 && float64(memoryBytes) < p50 {
		fmt.Fprintf(os.Stderr, "bench: L1 quota %d bytes is below the hot-set p50 %.0f bytes; the hot set is served from L2\n", memoryBytes, p50)
	}
	reportDir := filepath.Join(reportRoot, strings.ToLower(string(workload)))
	if err := bench.WriteReport(reportDir, meta, results, rows); err != nil {
		return err
	}
	if err := writeJudgement(reportDir, meta, results); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bench: report written to %s\n", reportDir)
	fmt.Println(bench.RenderMarkdown(meta, rows))
	return nil
}

// writeJudgement pairs every adaptive session with the baseline session of the
// same trace, session number, and repetition, evaluates the six acceptance
// rows, and appends them to the report.
func writeJudgement(reportDir string, meta bench.Meta, results []bench.SessionResult) error {
	type key struct {
		trace   string
		session int
		rep     int
	}
	baseline := make(map[key]bench.SessionResult)
	for _, result := range results {
		if result.Variant == bench.VariantOnDemand {
			baseline[key{result.TraceKind, result.Session, result.Rep}] = result
		}
	}
	var pairs []access.Pair
	for _, result := range results {
		if result.Variant != bench.VariantAdaptive {
			continue
		}
		base, ok := baseline[key{result.TraceKind, result.Session, result.Rep}]
		if !ok {
			continue
		}
		pairs = append(pairs, access.Pair{
			Trace:    result.TraceKind,
			Session:  result.Session,
			Rep:      result.Rep,
			Adaptive: result.Metrics,
			Baseline: base.Metrics,
		})
	}
	rows := access.Judge(pairs)
	data, err := json.MarshalIndent(struct {
		PocCommit string             `json:"pocCommit"`
		PocTree   string             `json:"pocTree"`
		Pairs     []access.Pair      `json:"pairs"`
		Rows      []access.Judgement `json:"rows"`
	}{meta.PocCommit, meta.PocTree, pairs, rows}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(reportDir, "judgement.json"), append(data, '\n'), 0o644); err != nil {
		return err
	}
	var section strings.Builder
	section.WriteString("\n## Acceptance judgement (C against B)\n\n")
	section.WriteString("| row | requirement | adaptive | baseline | change | result | note |\n")
	section.WriteString("| --- | --- | --- | --- | --- | --- | --- |\n")
	for _, row := range rows {
		result := "FAIL"
		if row.Pass {
			result = "PASS"
		}
		fmt.Fprintf(&section, "| %s | %s | %.4g | %.4g | %+.1f%% | %s | %s |\n",
			row.Name, row.Requirement, row.Adaptive, row.Baseline, row.Change*100, result, row.Note)
	}
	section.WriteString("\nA row without measurements fails. The cold-start row needs first sessions that ran without a model.\n")
	path := filepath.Join(reportDir, "report.md")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = file.WriteString(section.String())
	return err
}

// runWarmup executes one learning session whose results are discarded.
func runWarmup(ctx context.Context, local *store.Local, snapshot format.Digest, trace bench.TraceInfo, cacheDir, stateDir string, workload bench.Workload, cacheBytes, memoryBytes int64, treePrefetch int, policy access.Config) error {
	sessionDir, err := scratchDir(filepath.Dir(cacheDir), "warmup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(sessionDir)
	fmt.Fprintf(os.Stderr, "bench: %s %s warm-up session for C\n", workload, trace.Kind)
	_, err = bench.RunSession(ctx, bench.RunOptions{
		Snapshots:    local,
		Source:       local,
		Writes:       local,
		SnapshotID:   snapshot,
		Trace:        trace,
		Variant:      bench.VariantAdaptive,
		Rep:          0,
		WorkDir:      sessionDir,
		CacheDir:     cacheDir,
		StateDir:     stateDir,
		CacheBytes:   cacheBytes,
		MemoryBytes:  memoryBytes,
		WorkspaceID:  string(workload),
		SessionID:    fmt.Sprintf("%s-warmup-%d", workload, time.Now().UnixNano()),
		Policy:       policy,
		TreePrefetch: treePrefetch,
	})
	return err
}
