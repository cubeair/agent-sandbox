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
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/bench"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// runBench generates workloads and traces, runs the three variants, and writes
// a report with the raw sessions next to the summary.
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
		if err := runOneWorkload(ctx, workload, *source, runRoot, reportRoot, traceKinds, *repeats, *scale, *cacheBytes, *memoryBytes, *auto, *bundle); err != nil {
			return fmt.Errorf("%s: %w", workload, err)
		}
	}
	return nil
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
func runOneWorkload(ctx context.Context, workload bench.Workload, sourceRoot, runRoot, reportRoot string, kinds []bench.TraceKind, repeats int, scale float64, cacheBytes, memoryBytes int64, auto, bundle bool) error {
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
	for rep := 1; rep <= repeats; rep++ {
		order := []bench.Variant{bench.VariantFull, bench.VariantOnDemand, bench.VariantAdaptive}
		if auto {
			order = append(order, bench.VariantAuto)
		}
		if rep%2 == 0 {
			for left, right := 0, len(order)-1; left < right; left, right = left+1, right-1 {
				order[left], order[right] = order[right], order[left]
			}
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
						if err := runWarmup(ctx, local, build.ID, traces[0], filepath.Join(repDir, fmt.Sprintf("warmup-cache-%d", warmup)), stateDir, workload, cacheBytes, memoryBytes); err != nil {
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
					mode := access.ModeOff
					if variant == bench.VariantAdaptive {
						mode = access.ModeAuto
					}
					result, err := bench.RunSession(ctx, bench.RunOptions{
						Snapshots:   local,
						Source:      local,
						Writes:      local,
						SnapshotID:  build.ID,
						Trace:       trace,
						Variant:     variant,
						Rep:         rep,
						WorkDir:     sessionDir,
						CacheDir:    cacheDir,
						StateDir:    stateDir,
						CacheBytes:  cacheBytes,
						MemoryBytes: memoryBytes,
						SessionID:   fmt.Sprintf("%s-%s-r%d-s%d", workload, variant, rep, trace.Session),
						Auto:        chooser,
						BundleTree:  bundle,
						Policy: access.Config{
							Mode:                 mode,
							StateDir:             stateDir,
							WorkspaceID:          string(build.ID),
							BudgetBytes:          cacheBytes / 4,
							RetentionCapBytes:    cacheBytes / 4,
							MaxPrefetchFileBytes: 1 << 20,
						},
					})
					if err != nil {
						return fmt.Errorf("%s %s rep %d session %d: %w", variant, kind, rep, trace.Session, err)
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
						if result.Auto.Warm.Attempted {
							fmt.Fprintf(os.Stderr, "bench: auto %s rep %d s%d warm files=%d bytes=%d ms=%d complete=%t budget=%t fallback=%q\n",
								kind, rep, trace.Session, result.Auto.Warm.Files, result.Auto.Warm.Bytes,
								result.Auto.Warm.Ms, result.Auto.Warm.Complete, result.Auto.Warm.Budget,
								result.Auto.Warm.Fallback)
						}
					}
					if result.Bundle.Objects > 0 {
						fmt.Fprintf(os.Stderr, "bench: %s %s rep %d s%d bundle batches=%d objects=%d bytes=%d\n",
							variant, kind, rep, trace.Session, result.Bundle.Batches, result.Bundle.Objects, result.Bundle.Bytes)
					}
					fmt.Fprintf(os.Stderr, "bench: %s %s rep %d s%d first_read=%dµs fetched=%d peak=%d hit=%.2f\n",
						variant, kind, rep, trace.Session, result.Metrics.FirstReadUs,
						result.Metrics.BytesFetched, result.DiskPeakBytes, result.Metrics.HitRatio)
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
		Commands: []string{strings.Join(os.Args, " ")},
		Notes: []string{
			"A restores the whole snapshot before its first read, so its first-read latency includes the restore.",
			"Disk peak samples the cache and spool every 100 ms; for A it is the size of the restored tree.",
			"T3 sessions 1-3 of C are learning sessions and are excluded from the summary.",
			"C on T1 and T2 starts from one unmeasured warm-up session with a separate cache, so the model effect is not mixed with cache reuse.",
			"Cache quotas and budgets are per variant and repetition; the store and the source tree are shared.",
		},
	}
	if auto {
		meta.Notes = append(meta.Notes,
			"auto decides from manifest bytes, file count, directory count, and an EWMA of the session read share; it never sees paths, names, or trace contents.",
			"An auto A session prefetches under the cache quota with an 8 s deadline. A timeout or failure falls back to on-demand reads and is reported, not retried.",
			"auto shares the persistent cache between its sessions, so a warm in one session can serve the next one.",
		)
	}
	if bundle {
		meta.Notes = append(meta.Notes,
			"bundle loads directory tree objects at open in batches of at most 512 KiB and 256 objects. It fetches metadata only and does not change what a read returns.",
		)
	}
	rows := bench.Summarize(results)
	reportDir := filepath.Join(reportRoot, strings.ToLower(string(workload)))
	if err := bench.WriteReport(reportDir, meta, results, rows); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bench: report written to %s\n", reportDir)
	fmt.Println(bench.RenderMarkdown(meta, rows))
	return nil
}

// runWarmup executes one learning session whose results are discarded.
func runWarmup(ctx context.Context, local *store.Local, snapshot format.Digest, trace bench.TraceInfo, cacheDir, stateDir string, workload bench.Workload, cacheBytes, memoryBytes int64) error {
	sessionDir, err := scratchDir(filepath.Dir(cacheDir), "warmup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(sessionDir)
	fmt.Fprintf(os.Stderr, "bench: %s %s warm-up session for C\n", workload, trace.Kind)
	_, err = bench.RunSession(ctx, bench.RunOptions{
		Snapshots:   local,
		Source:      local,
		Writes:      local,
		SnapshotID:  snapshot,
		Trace:       trace,
		Variant:     bench.VariantAdaptive,
		Rep:         0,
		WorkDir:     sessionDir,
		CacheDir:    cacheDir,
		StateDir:    stateDir,
		CacheBytes:  cacheBytes,
		MemoryBytes: memoryBytes,
		SessionID:   fmt.Sprintf("%s-warmup-%d", workload, time.Now().UnixNano()),
		Policy: access.Config{
			Mode:                 access.ModeAuto,
			StateDir:             stateDir,
			WorkspaceID:          string(snapshot),
			BudgetBytes:          cacheBytes / 4,
			RetentionCapBytes:    cacheBytes / 4,
			MaxPrefetchFileBytes: 1 << 20,
		},
	})
	return err
}
