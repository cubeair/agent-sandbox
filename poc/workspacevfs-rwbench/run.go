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
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
)

// runFlags are the matrix controls.
type runFlags struct {
	repos       []string
	classes     []string
	variants    []string
	modes       []string
	reps        int
	cacheBytes  int64
	memoryBytes int64
	concurrency int
	runID       string
}

// cmdRun executes the variant matrix.
func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	common := addCommon(fs)
	reposFlag := fs.String("repos", "agent-sandbox,cilium", "comma separated repository names")
	classesFlag := fs.String("classes", "locate,fix,bulk", "comma separated trace classes")
	variantsFlag := fs.String("variants", "A,B,C", "comma separated variants; C is optional")
	modesFlag := fs.String("modes", "proc,mount", "comma separated measurement modes: proc, mount")
	reps := fs.Int("reps", 3, "repetitions per variant")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "persistent cache quota")
	memoryBytes := fs.Int64("memory-bytes", 256<<20, "in-process cache size")
	concurrency := fs.Int("concurrency", 2, "prefetch workers for variant C")
	runID := fs.String("run-id", "", "run identifier (default: current time)")
	dropCaches := fs.Bool("drop-caches", false, "drop the OS page cache before each repetition (needs passwordless sudo)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	specByName := make(map[string]RepoSpec)
	if _, specs, err := common.resolve(); err != nil {
		return err
	} else {
		for _, spec := range specs {
			specByName[spec.Name] = spec
		}
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	flags := runFlags{
		repos: parseList(*reposFlag), classes: parseList(*classesFlag), variants: parseList(*variantsFlag),
		modes: parseList(*modesFlag), reps: *reps, cacheBytes: *cacheBytes, memoryBytes: *memoryBytes,
		concurrency: *concurrency,
	}
	flags.runID = *runID
	if flags.runID == "" {
		flags.runID = time.Now().UTC().Format("20060102T150405Z")
	}
	ctx := context.Background()
	rawPath := filepath.Join(common.resultsDir, "raw.csv")
	fmt.Fprintf(os.Stderr, "run: id=%s raw=%s\n", flags.runID, rawPath)
	for _, repo := range flags.repos {
		ws, snap, err := lookupRepo(stateValue, repo)
		if err != nil {
			return err
		}
		prepared := preparedRepo{Spec: specByName[repo], WS: ws, Snap: snap}
		for _, class := range flags.classes {
			manifest, err := lookupTrace(stateValue, repo, class)
			if err != nil {
				return err
			}
			trace := TraceFile{Manifest: manifest}
			trace.Ops, err = readTrace(manifest.Path)
			if err != nil {
				return err
			}
			for rep := 1; rep <= flags.reps; rep++ {
				if *dropCaches {
					dropPageCache()
				}
				order := flags.variants
				if rep%2 == 0 {
					order = reversed(flags.variants)
				}
				for _, mode := range flags.modes {
					for _, variant := range order {
						if mode == "mount" && variant == variantFull {
							continue
						}
						dirs, err := prepareRunDirs(common, flags.runID, repo, class, rep, mode, variant)
						if err != nil {
							return err
						}
						if variant == variantAdaptive {
							if err := ensureLearned(ctx, common, dirs, trace, prepared, flags); err != nil {
								return err
							}
						}
						result, err := execute(ctx, dirs, trace, prepared, flags)
						if err != nil {
							return fmt.Errorf("%s %s %s rep %d %s: %w", repo, class, variant, rep, mode, err)
						}
						if err := appendRaw(rawPath, result); err != nil {
							return err
						}
						cleanupSession(dirs)
						fmt.Fprintf(os.Stderr, "run: %-13s %-6s %-2s %-5s rep %d first=%7dµs session=%7dms fetched=%9d peak=%9d hit=%.2f task=%s\n",
							repo, class, variant, mode, rep, result.FirstReadUs, result.SessionMs,
							result.BytesFetched, result.DiskPeakBytes, result.HitRatio, result.TaskResult)
					}
				}
			}
		}
	}
	if err := writeJSON(filepath.Join(common.resultsDir, "run-meta-"+flags.runID+".json"), map[string]any{
		"runID":       flags.runID,
		"startedAt":   time.Now().UTC(),
		"version":     version,
		"seed":        common.seed,
		"reps":        flags.reps,
		"cacheBytes":  flags.cacheBytes,
		"memoryBytes": flags.memoryBytes,
		"concurrency": flags.concurrency,
		"dropCaches":  *dropCaches,
		"goVersion":   runtime.Version(),
		"cpus":        runtime.NumCPU(),
		"gomaxprocs":  runtime.GOMAXPROCS(0),
		"command":     joinArgs(os.Args),
		"notes": []string{
			"proc sessions run in this process; mount sessions run in a child inside unshare -Urm with a DirectMount FUSE mount",
			"every measured session starts with an empty L1 and L2 cache",
			"variant C learns in two unmeasured sessions with throwaway caches",
			"A's firstReadUs includes the whole restore; mount firstReadUs includes mount setup",
		},
	}); err != nil {
		return err
	}
	return nil
}

// preparedRepo is a repository with its workspace and snapshot resolved.
type preparedRepo struct {
	Spec RepoSpec
	WS   WorkspaceInfo
	Snap SnapshotInfo
}

// runDirs is where one session writes.
type runDirs struct {
	base      string
	work      string
	cacheDir  string
	stateDir  string
	spoolDir  string
	mountPoint string
	resultPath string
	repo      string
	class     string
	mode      string
	variant   string
	rep       int
}

// prepareRunDirs creates a clean session directory.
func prepareRunDirs(common *commonFlags, runID, repo, class string, rep int, mode, variant string) (runDirs, error) {
	base := filepath.Join(common.dataDir, "runs", runID, repo, class, fmt.Sprintf("rep%d", rep), mode+"-"+variant)
	dirs := runDirs{
		base: base, work: base, cacheDir: filepath.Join(base, "cache"), stateDir: filepath.Join(base, "state"),
		spoolDir: filepath.Join(base, "spool"), mountPoint: filepath.Join(base, "mnt"),
		resultPath: filepath.Join(base, "result.json"), repo: repo, class: class, mode: mode, variant: variant, rep: rep,
	}
	for _, dir := range []string{dirs.cacheDir, dirs.stateDir, dirs.spoolDir} {
		if err := os.RemoveAll(dir); err != nil {
			return dirs, err
		}
	}
	return dirs, mkdirAll(base)
}

// execute runs one session in the requested mode.
func execute(ctx context.Context, dirs runDirs, trace TraceFile, prepared preparedRepo, flags runFlags) (SessionResult, error) {
	if dirs.mode == "mount" {
		return runFuseSession(ctx, fuseConfig{
			RunID: flags.runID, Repo: dirs.repo, Commit: prepared.WS.Commit, SnapshotID: prepared.Snap.SnapshotID,
			StoreDir: prepared.Snap.StoreDir, SourceDir: prepared.WS.Dir, Variant: dirs.variant, Class: dirs.class,
			Rep: dirs.rep, Session: 1, TracePath: trace.Manifest.Path, WorkDir: dirs.work,
			CacheDir: dirs.cacheDir, StateDir: dirs.stateDir, SpoolDir: dirs.spoolDir,
			MountPoint: dirs.mountPoint, ResultPath: dirs.resultPath,
			CacheBytes: flags.cacheBytes, MemoryBytes: flags.memoryBytes, Concurrency: flags.concurrency,
			PolicyMode: string(policyFor(dirs.variant)), RunTask: dirs.class == classFix, Spec: prepared.Spec,
			TimeoutSec: 900,
		})
	}
	return runProcSession(ctx, procOptions{
		RunID: flags.runID, Repo: dirs.repo, Commit: prepared.WS.Commit, SnapshotID: prepared.Snap.SnapshotID,
		StoreDir: prepared.Snap.StoreDir, SourceDir: prepared.WS.Dir, Variant: dirs.variant, Class: dirs.class,
		Rep: dirs.rep, Session: 1, Trace: trace, WorkDir: dirs.work, CacheDir: dirs.cacheDir,
		StateDir: dirs.stateDir, SpoolDir: dirs.spoolDir, CacheBytes: flags.cacheBytes,
		MemoryBytes: flags.memoryBytes, Concurrency: flags.concurrency, PolicyMode: policyFor(dirs.variant),
		RunTask: dirs.class == classFix, Spec: prepared.Spec,
	})
}

// policyFor maps a variant to the policy mode.
func policyFor(variant string) access.Mode {
	if variant == variantAdaptive {
		return access.ModeAuto
	}
	return access.ModeOff
}

// ensureLearned gives variant C a model learned from two unmeasured sessions.
// The learning sessions are shared by the proc and mount rows of the same
// repetition: the model is keyed by snapshot, not by measurement mode, so
// teaching it twice would only add noise. Each measured session gets its own
// copy of the state directory, so no session observes another's reads.
func ensureLearned(ctx context.Context, common *commonFlags, dirs runDirs, trace TraceFile, prepared preparedRepo, flags runFlags) error {
	learnRoot := filepath.Join(common.dataDir, "runs", flags.runID, dirs.repo, dirs.class, fmt.Sprintf("rep%d", dirs.rep), "learn")
	stateDir := filepath.Join(learnRoot, "state")
	marker := filepath.Join(stateDir, ".done")
	if _, err := os.Stat(marker); err != nil {
		if err := os.RemoveAll(learnRoot); err != nil {
			return err
		}
		for i := 1; i <= 2; i++ {
			cache := filepath.Join(learnRoot, fmt.Sprintf("warmup-cache-%d", i))
			work := filepath.Join(learnRoot, fmt.Sprintf("warmup-%d", i))
			if err := mkdirAll(work); err != nil {
				return err
			}
			_, err := runProcSession(ctx, procOptions{
				RunID: flags.runID, Repo: dirs.repo, Commit: prepared.WS.Commit, SnapshotID: prepared.Snap.SnapshotID,
				StoreDir: prepared.Snap.StoreDir, SourceDir: prepared.WS.Dir, Variant: variantAdaptive, Class: dirs.class,
				Rep: 0, Session: i, Trace: trace, WorkDir: work, CacheDir: cache, StateDir: stateDir,
				SpoolDir: filepath.Join(work, "spool"), CacheBytes: flags.cacheBytes, MemoryBytes: flags.memoryBytes,
				Concurrency: flags.concurrency, PolicyMode: access.ModeAuto, Spec: prepared.Spec,
			})
			if err != nil {
				return err
			}
			if err := os.RemoveAll(cache); err != nil {
				return err
			}
		}
		if err := writeText(marker, "learned\n"); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(dirs.stateDir); err != nil {
		return err
	}
	if err := os.CopyFS(dirs.stateDir, os.DirFS(stateDir)); err != nil {
		return fmt.Errorf("copy learned state: %w", err)
	}
	_ = os.Remove(filepath.Join(dirs.stateDir, ".done"))
	return nil
}

// cleanupSession removes the bulky session output but keeps result.json and the
// raw CSV row.
func cleanupSession(dirs runDirs) {
	_ = os.RemoveAll(dirs.cacheDir)
	_ = os.RemoveAll(dirs.spoolDir)
	_ = os.RemoveAll(filepath.Join(dirs.work, "restore"))
	_ = os.RemoveAll(filepath.Join(dirs.work, "mnt"))
}

// lookupRepo finds the prepared workspace and first snapshot of a repository.
func lookupRepo(value state, repo string) (WorkspaceInfo, SnapshotInfo, error) {
	var ws WorkspaceInfo
	var snap SnapshotInfo
	found := false
	for _, candidate := range value.Workspaces {
		if candidate.Name == repo {
			ws = candidate
			found = true
		}
	}
	if !found {
		return ws, snap, fmt.Errorf("repository %s is not prepared", repo)
	}
	for _, candidate := range value.Snapshots {
		if candidate.Repo == repo && candidate.Rep == 1 {
			snap = candidate
		}
	}
	if snap.SnapshotID == "" {
		return ws, snap, fmt.Errorf("repository %s has no snapshot", repo)
	}
	// The snapshot record does not carry the source directory; the workspace
	// manifest does.
	return ws, snap, nil
}

// lookupTrace finds one generated trace.
func lookupTrace(value state, repo, class string) (TraceManifest, error) {
	for _, candidate := range value.Traces {
		if candidate.Repo == repo && candidate.Class == class {
			return candidate, nil
		}
	}
	return TraceManifest{}, fmt.Errorf("trace %s/%s is not prepared", repo, class)
}

// reversed returns a copy in reverse order.
func reversed(values []string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[len(values)-1-i] = value
	}
	return out
}

// joinArgs renders the command line for the report.
func joinArgs(args []string) string {
	out := ""
	for i, arg := range args {
		if i > 0 {
			out += " "
		}
		out += arg
	}
	return out
}

// dropPageCache clears the OS page cache when passwordless sudo is available.
// Failure is reported but does not stop the run: the report records whether the
// cache was actually dropped.
func dropPageCache() {
	out, code, _, err := runCommand("", time.Minute, nil, "sudo", "-n", "sh", "-c", "sync; echo 3 > /proc/sys/vm/drop_caches")
	if err != nil || code != 0 {
		fmt.Fprintf(os.Stderr, "run: page cache not dropped: %v %s\n", err, tail(out, 200))
		return
	}
	fmt.Fprintf(os.Stderr, "run: page cache dropped\n")
}
