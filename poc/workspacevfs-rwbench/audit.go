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
	"encoding/csv"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
)

// cmdAudit profiles the scan path and measures whether prefetch steals
// foreground capacity.
func cmdAudit(args []string) error {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	common := addCommon(fs)
	repo := fs.String("repo", "agent-sandbox", "repository to profile")
	class := fs.String("class", classBulk, "trace class to profile")
	concurrency := fs.String("concurrency", "1,2,4", "prefetch worker counts to compare")
	reps := fs.Int("reps", 2, "profile repetitions")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "cache quota")
	memoryBytes := fs.Int64("memory-bytes", 256<<20, "memory cache size")
	if err := fs.Parse(args); err != nil {
		return err
	}
	specs := map[string]RepoSpec{}
	if _, list, err := common.resolve(); err != nil {
		return err
	} else {
		for _, item := range list {
			specs[item.Name] = item
		}
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	ws, snap, err := lookupRepo(stateValue, *repo)
	if err != nil {
		return err
	}
	manifest, err := lookupTrace(stateValue, *repo, *class)
	if err != nil {
		return err
	}
	ops, err := readTrace(manifest.Path)
	if err != nil {
		return err
	}
	trace := TraceFile{Manifest: manifest, Ops: ops}
	prepared := preparedRepo{Spec: specs[*repo], WS: ws, Snap: snap}
	auditDir := filepath.Join(common.resultsDir, "audit")
	if err := mkdirAll(auditDir); err != nil {
		return err
	}
	ctx := context.Background()
	runID := "audit-" + time.Now().UTC().Format("20060102T150405")

	// Profiles for the full-restore baseline and the on-demand scan.
	scanned := map[string][]SessionResult{}
	scannedIO := map[string][]procIO{}
	for _, variant := range []string{variantFull, variantOnDemand} {
		for rep := 1; rep <= *reps; rep++ {
			base := filepath.Join(common.dataDir, "audit", runID, variant, fmt.Sprintf("rep%d", rep))
			profile := filepath.Join(auditDir, fmt.Sprintf("cpu-%s-r%d.pprof", variant, rep))
			heap := filepath.Join(auditDir, fmt.Sprintf("mem-%s-r%d.pprof", variant, rep))
			ioBefore := readProcIO()
			result, err := runProcSession(ctx, procOptions{
				RunID: runID, Repo: *repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID,
				StoreDir: snap.StoreDir, SourceDir: ws.Dir, Variant: variant, Class: *class,
				Rep: rep, Session: 1, Trace: trace, WorkDir: base,
				CacheDir: filepath.Join(base, "cache"), StateDir: filepath.Join(base, "state"),
				SpoolDir: filepath.Join(base, "spool"), CacheBytes: *cacheBytes, MemoryBytes: *memoryBytes,
				PolicyMode: access.ModeOff, Spec: specs[*repo],
				CPUProfilePath: profile,
				MemProfilePath: heap,
			})
			measured := readProcIO().sub(ioBefore)
			if err != nil {
				return fmt.Errorf("profile %s rep %d: %w", variant, rep, err)
			}
			fmt.Fprintf(os.Stderr, "audit: %s rep %d session=%dms reads=%d fetched=%d wchar=%d syscr=%d\n",
				variant, rep, result.SessionMs, result.Reads, result.BytesFetched, measured.wchar, measured.syscr)
			scanned[variant] = append(scanned[variant], result)
			scannedIO[variant] = append(scannedIO[variant], measured)
			// Drop the cache before the next profile: 45k rewritten objects from
			// the previous session would otherwise still be flushing to disk.
			cleanupSession(runDirs{work: base, cacheDir: filepath.Join(base, "cache"), spoolDir: filepath.Join(base, "spool")})
		}
	}

	// Prefetch concurrency sweep for C against the B baseline.
	baselineDir := filepath.Join(common.dataDir, "audit", runID, "baseline")
	if err := mkdirAll(baselineDir); err != nil {
		return err
	}
	sweepPath := filepath.Join(auditDir, "prefetch-sweep.csv")
	ioBefore := readProcIO()
	baseline, err := runProcSession(ctx, procOptions{
		RunID: runID, Repo: *repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID,
		StoreDir: snap.StoreDir, SourceDir: ws.Dir, Variant: variantOnDemand, Class: *class,
		Rep: 99, Session: 1, Trace: trace, WorkDir: filepath.Join(common.dataDir, "audit", runID, "baseline"),
		CacheDir: filepath.Join(common.dataDir, "audit", runID, "baseline", "cache"),
		StateDir: filepath.Join(common.dataDir, "audit", runID, "baseline", "state"),
		SpoolDir: filepath.Join(common.dataDir, "audit", runID, "baseline", "spool"),
		CacheBytes: *cacheBytes, MemoryBytes: *memoryBytes, PolicyMode: access.ModeOff, Spec: specs[*repo],
	})
	baselineIO := readProcIO().sub(ioBefore)
	if err != nil {
		return err
	}
	if err := writeSweepHeader(sweepPath); err != nil {
		return err
	}
	if err := appendSweep(sweepPath, "base", "B", 0, baseline, baselineIO); err != nil {
		return err
	}
	cleanupSession(runDirs{work: baselineDir, cacheDir: filepath.Join(baselineDir, "cache"), spoolDir: filepath.Join(baselineDir, "spool")})
	// Sweep the worker counts in both orders. A single ascending pass cannot
	// separate a real concurrency effect from a warm-up or writeback effect that
	// carries over from the previous session.
	workers, err := parseWorkers(*concurrency)
	if err != nil {
		return err
	}
	passes := []struct {
		name  string
		order []int
	}{{"fwd", workers}, {"rev", reversedInts(workers)}}
	for _, pass := range passes {
		for _, count := range pass.order {
			dirs, err := prepareRunDirs(common, runID+"-c"+strconv.Itoa(count), *repo, *class, 1, "proc", variantAdaptive)
			if err != nil {
				return err
			}
			if err := ensureLearned(ctx, common, dirs, trace, prepared, runFlags{
				runID: runID, cacheBytes: *cacheBytes, memoryBytes: *memoryBytes, concurrency: count,
			}); err != nil {
				return err
			}
			ioBefore := readProcIO()
			result, err := runProcSession(ctx, procOptions{
				RunID: runID, Repo: *repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID,
				StoreDir: snap.StoreDir, SourceDir: ws.Dir, Variant: variantAdaptive, Class: *class,
				Rep: 1, Session: 1, Trace: trace, WorkDir: dirs.work, CacheDir: dirs.cacheDir,
				StateDir: dirs.stateDir, SpoolDir: dirs.spoolDir, CacheBytes: *cacheBytes,
				MemoryBytes: *memoryBytes, Concurrency: count, PolicyMode: access.ModeAuto, Spec: specs[*repo],
			})
			measured := readProcIO().sub(ioBefore)
			if err != nil {
				return err
			}
			if err := appendSweep(sweepPath, pass.name, "C", count, result, measured); err != nil {
				return err
			}
			cleanupSession(dirs)
			fmt.Fprintf(os.Stderr, "audit: C pass=%s workers=%d session=%dms readP50=%dµs prefetch=%d plan=%d\n",
				pass.name, count, result.SessionMs, result.ReadP50Us, result.PrefetchBytes, result.PlanFiles)
		}
	}

	// Price the L2 checksum on the same trace. Every L2 hit re-hashes the object
	// when VerifyDiskRead is on; one session with it off shows what that costs.
	l2Path := filepath.Join(auditDir, "l2-verify.csv")
	if err := writeText(l2Path, "variant,l2Hits,sessionMs,readP50Us,hitRatio\n"); err != nil {
		return err
	}
	if err := appendL2(l2Path, "verify-on", baseline); err != nil {
		return err
	}
	noVerify, err := prepareRunDirs(common, runID+"-noverify", *repo, *class, 1, "proc", variantOnDemand)
	if err != nil {
		return err
	}
	noVerifyResult, err := runProcSession(ctx, procOptions{
		RunID: runID, Repo: *repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID,
		StoreDir: snap.StoreDir, SourceDir: ws.Dir, Variant: variantOnDemand, Class: *class,
		Rep: 98, Session: 1, Trace: trace, WorkDir: noVerify.work, CacheDir: noVerify.cacheDir,
		StateDir: noVerify.stateDir, SpoolDir: noVerify.spoolDir, CacheBytes: *cacheBytes,
		MemoryBytes: *memoryBytes, PolicyMode: access.ModeOff, Spec: specs[*repo],
		SkipVerifyDiskRead: true,
	})
	if err != nil {
		return err
	}
	if err := appendL2(l2Path, "verify-off", noVerifyResult); err != nil {
		return err
	}
	cleanupSession(noVerify)
	fmt.Fprintf(os.Stderr, "audit: L2 verify on=%dms off=%dms l2hits=%d\n",
		baseline.SessionMs, noVerifyResult.SessionMs, noVerifyResult.L2Hits)

	// Summarize the profiles into categories.
	categoriesPath := filepath.Join(auditDir, "cpu-categories.csv")
	file, err := os.Create(categoriesPath)
	if err != nil {
		return err
	}
	writer := csv.NewWriter(file)
	if err := writer.Write([]string{"variant", "category", "flatPercent"}); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for _, variant := range []string{variantFull, variantOnDemand} {
		merged := map[string]float64{}
		profiles, err := filepath.Glob(filepath.Join(auditDir, fmt.Sprintf("cpu-%s-r*.pprof", variant)))
		if err != nil {
			return err
		}
		if len(profiles) == 0 {
			continue
		}
		for _, profile := range profiles {
			top, err := profileTop(exe, profile, false)
			if err != nil {
				fmt.Fprintf(os.Stderr, "audit: pprof %s: %v\n", profile, err)
				continue
			}
			for category, percent := range categorize(top) {
				merged[category] += percent / float64(len(profiles))
			}
			base := strings.TrimSuffix(profile, ".pprof")
			_ = writeText(base+".top.txt", top)
			if cum, err := profileTop(exe, profile, true); err == nil {
				_ = writeText(base+".cum.txt", cum)
			}
		}
		for category, percent := range merged {
			if err := writer.Write([]string{variant, category, fmt.Sprintf("%.2f", percent)}); err != nil {
				return err
			}
		}
	}
	writer.Flush()
	file.Close()
	if err := writeScanSummary(auditDir, *repo, scanned, scannedIO); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "audit: wrote %s\n", auditDir)
	return nil
}

// cmdFold prices the work the access session does in Close. Session time stops
// before Close, so this is the cost C pays for folding its journal into the
// model and that neither B nor C's session numbers include.
func cmdFold(args []string) error {
	fs := flag.NewFlagSet("fold", flag.ContinueOnError)
	common := addCommon(fs)
	repo := fs.String("repo", "cilium", "repository to measure")
	class := fs.String("class", classBulk, "trace class to measure")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "cache quota")
	memoryBytes := fs.Int64("memory-bytes", 256<<20, "memory cache size")
	if err := fs.Parse(args); err != nil {
		return err
	}
	specs := map[string]RepoSpec{}
	if _, list, err := common.resolve(); err != nil {
		return err
	} else {
		for _, item := range list {
			specs[item.Name] = item
		}
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	ws, snap, err := lookupRepo(stateValue, *repo)
	if err != nil {
		return err
	}
	manifest, err := lookupTrace(stateValue, *repo, *class)
	if err != nil {
		return err
	}
	ops, err := readTrace(manifest.Path)
	if err != nil {
		return err
	}
	trace := TraceFile{Manifest: manifest, Ops: ops}
	prepared := preparedRepo{Spec: specs[*repo], WS: ws, Snap: snap}
	auditDir := filepath.Join(common.resultsDir, "audit")
	if err := mkdirAll(auditDir); err != nil {
		return err
	}
	ctx := context.Background()
	runID := "fold-" + time.Now().UTC().Format("20060102T150405")
	path := filepath.Join(auditDir, "fold.csv")
	if err := writeText(path, "variant,sessionMs,foldMs,journalBytes,hitRatio,planFiles,fetchedObjects\n"); err != nil {
		return err
	}
	for _, variant := range []string{variantOnDemand, variantAdaptive} {
		dirs, err := prepareRunDirs(common, runID+"-"+variant, *repo, *class, 1, "proc", variant)
		if err != nil {
			return err
		}
		if variant == variantAdaptive {
			if err := ensureLearned(ctx, common, dirs, trace, prepared, runFlags{
				runID: runID, cacheBytes: *cacheBytes, memoryBytes: *memoryBytes, concurrency: 2,
			}); err != nil {
				return err
			}
		}
		result, err := runProcSession(ctx, procOptions{
			RunID: runID, Repo: *repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID,
			StoreDir: snap.StoreDir, SourceDir: ws.Dir, Variant: variant, Class: *class,
			Rep: 1, Session: 1, Trace: trace, WorkDir: dirs.work, CacheDir: dirs.cacheDir,
			StateDir: dirs.stateDir, SpoolDir: dirs.spoolDir, CacheBytes: *cacheBytes,
			MemoryBytes: *memoryBytes, Concurrency: 2, PolicyMode: policyFor(variant), Spec: specs[*repo],
		})
		if err != nil {
			return err
		}
		// Measure only this session's journal. C's state directory also holds the
		// learned model copied in before the session, so its total size is not the
		// journal.
		sessionID := fmt.Sprintf("%s-%s-%s-r%d-s%d", runID, variant, *class, 1, 1)
		journalBytes := int64(0)
		if matches, err := filepath.Glob(filepath.Join(dirs.stateDir, "ws-*", "journals", "journal-"+sessionID+"*.jsonl")); err == nil {
			for _, match := range matches {
				journalBytes += dirSize(match)
			}
		}
		cleanupSession(dirs)
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		writer := csv.NewWriter(file)
		if err := writer.Write([]string{variant, i64(result.SessionMs), i64(result.FoldMs), i64(journalBytes),
			f64(result.HitRatio), strconv.Itoa(result.PlanFiles), i64(result.FetchedObjects)}); err != nil {
			file.Close()
			return err
		}
		writer.Flush()
		file.Close()
		fmt.Fprintf(os.Stderr, "fold: %s session=%dms fold=%dms journal=%dB\n", variant, result.SessionMs, result.FoldMs, journalBytes)
	}
	return nil
}

// writeSweepHeader starts the prefetch sweep CSV.
func writeSweepHeader(path string) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	defer writer.Flush()
	return writer.Write([]string{"variant", "pass", "workers", "sessionMs", "firstReadUs", "readP50Us", "readP90Us", "hitRatio", "prefetchBytes", "prefetchFiles", "prefetchDropped",
		"planFiles", "fetchedObjects", "rchar", "wchar", "readBytes", "writeBytes", "syscr", "syscw"})
}

// appendSweep adds one row.
func appendSweep(path, pass, variant string, workers int, result SessionResult, io procIO) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	defer writer.Flush()
	return writer.Write([]string{variant, pass, strconv.Itoa(workers), i64(result.SessionMs), i64(result.FirstReadUs),
		i64(result.ReadP50Us), i64(result.ReadP90Us), f64(result.HitRatio), i64(result.PrefetchBytes),
		i64(result.PrefetchFiles), i64(result.PrefetchDropped),
		strconv.Itoa(result.PlanFiles), i64(result.FetchedObjects),
		i64(io.rchar), i64(io.wchar), i64(io.readBytes), i64(io.writeBytes), i64(io.syscr), i64(io.syscw)})
}

// appendL2 adds one row to the L2 checksum comparison.
func appendL2(path, variant string, result SessionResult) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	defer writer.Flush()
	return writer.Write([]string{variant, i64(result.L2Hits), i64(result.SessionMs), i64(result.ReadP50Us), f64(result.HitRatio)})
}

// parseWorkers turns the concurrency flag into worker counts.
func parseWorkers(value string) ([]int, error) {
	var counts []int
	for _, item := range parseList(value) {
		count, err := strconv.Atoi(item)
		if err != nil || count < 1 {
			return nil, fmt.Errorf("bad concurrency %q", item)
		}
		counts = append(counts, count)
	}
	if len(counts) == 0 {
		return nil, fmt.Errorf("concurrency list is empty")
	}
	return counts, nil
}

// reversedInts returns the counts in reverse order for the second sweep pass.
func reversedInts(values []int) []int {
	out := make([]int, len(values))
	for i, value := range values {
		out[len(values)-1-i] = value
	}
	return out
}

// writeScanSummary records the numbers the scan explanation rests on. One row
// per profiled session, so the reader can see the spread between repetitions.
func writeScanSummary(dir, repo string, results map[string][]SessionResult, ios map[string][]procIO) error {
	var b strings.Builder
	b.WriteString("repo,variant,rep,sessionMs,firstReadUs,restoreMs,reads,ops,bytesFetched,bytesRequested,fetchedObjects,readP50Us,readP90Us,hitRatio,diskPeakBytes,rchar,wchar,readBytes,writeBytes,syscr,syscw\n")
	for _, variant := range []string{variantFull, variantOnDemand, variantAdaptive} {
		for index, result := range results[variant] {
			io := procIO{}
			if index < len(ios[variant]) {
				io = ios[variant][index]
			}
			fmt.Fprintf(&b, "%s,%s,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%.4f,%d,%d,%d,%d,%d,%d,%d\n", repo, variant, index+1,
				result.SessionMs, result.FirstReadUs, result.RestoreMs, result.Reads, result.Ops, result.BytesFetched,
				result.BytesRequested, result.FetchedObjects, result.ReadP50Us, result.ReadP90Us, result.HitRatio,
				result.DiskPeakBytes, io.rchar, io.wchar, io.readBytes, io.writeBytes, io.syscr, io.syscw)
		}
	}
	return writeText(filepath.Join(dir, "scan-summary.csv"), b.String())
}

// profileTop runs go tool pprof over one profile. cum selects the cumulative
// view, which shows which top-level operation owns a subtree of samples.
func profileTop(exe, profile string, cum bool) (string, error) {
	args := []string{"tool", "pprof", "-top", "-nodecount=80"}
	if cum {
		args = append(args, "-cum")
	}
	args = append(args, exe, profile)
	out, code, _, err := runCommand("", 3*time.Minute, nil, "go", args...)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("pprof exited %d: %s", code, tail(out, 400))
	}
	return out, nil
}

// categorize sums the flat CPU percentage per subsystem. The mapping is by
// symbol, so a reader can check it against the saved pprof top output.
func categorize(top string) map[string]float64 {
	categories := map[string]float64{}
	for _, line := range strings.Split(top, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		percent := 0.0
		for _, field := range fields[1:3] {
			if strings.HasSuffix(field, "%") {
				value, err := strconv.ParseFloat(strings.TrimSuffix(field, "%"), 64)
				if err == nil {
					percent = value
					break
				}
			}
		}
		if percent == 0 {
			continue
		}
		name := strings.Join(fields[5:], " ")
		categories[categoryOf(name)] += percent
	}
	return categories
}

// categoryOf maps one symbol to a subsystem. The names come from the saved
// `go tool pprof -top` output, so adjust this map if the profile shows a new
// hot symbol instead of letting it fall into "other".
func categoryOf(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "sha256"):
		return "sha256"
	case strings.Contains(lower, "syscall") || strings.Contains(lower, "internal/poll") ||
		strings.Contains(lower, "os.(*file)") || strings.Contains(lower, "store.(*local)") ||
		strings.Contains(lower, "readsource") || strings.Contains(lower, "unix."):
		return "syscall-io"
	case strings.Contains(lower, "filepath") || strings.Contains(lower, "readdir"):
		return "dir-walk"
	case strings.Contains(lower, "store.(*cache)") || strings.Contains(lower, "store.(*l1)") ||
		strings.Contains(lower, "store.(*l2)") || strings.Contains(lower, "lru"):
		return "cache"
	case strings.Contains(lower, "vfs."):
		return "vfs"
	case strings.Contains(lower, "access."):
		return "policy"
	case strings.Contains(lower, "format."):
		return "format-decode"
	case strings.Contains(lower, "encoding/json"):
		return "json"
	case strings.Contains(lower, "memmove") || strings.Contains(lower, "memclr") || strings.Contains(lower, "copy("):
		return "copy"
	case strings.Contains(lower, "runtime.gc") || strings.Contains(lower, "mallocgc") ||
		strings.Contains(lower, "scanobject") || strings.Contains(lower, "growslice") ||
		strings.Contains(lower, "span"):
		return "gc"
	case strings.Contains(lower, "gofuse") || strings.Contains(lower, "/fuse"):
		return "fuse"
	default:
		return "other"
	}
}

// sortCategories is used when rendering the audit table.
func sortCategories(values map[string]float64) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
