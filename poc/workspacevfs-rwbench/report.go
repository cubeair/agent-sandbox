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
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// cmdReport aggregates raw.csv into report.md and summary.csv.
func cmdReport(args []string) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	common := addCommon(fs)
	runID := fs.String("run-id", "", "run to report (default: newest in raw.csv)")
	out := fs.String("out", "", "output markdown (default: <results>/report.md)")
	summary := fs.String("summary", "", "output summary CSV (default: <results>/summary.csv)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	rows, err := readRaw(filepath.Join(common.resultsDir, "raw.csv"))
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return fmt.Errorf("raw.csv has no sessions")
	}
	if *runID == "" {
		for _, row := range rows {
			if row.RunID > *runID {
				*runID = row.RunID
			}
		}
	}
	filtered := make([]SessionResult, 0, len(rows))
	for _, row := range rows {
		if row.RunID == *runID {
			filtered = append(filtered, row)
		}
	}
	meta := loadRunMeta(common.resultsDir, *runID)
	report := renderReport(*runID, common.resultsDir, stateValue, filtered, meta)
	if *out == "" {
		*out = filepath.Join(common.resultsDir, "report.md")
	}
	if err := writeText(*out, report); err != nil {
		return err
	}
	if *summary == "" {
		*summary = filepath.Join(common.resultsDir, "summary.csv")
	}
	if err := writeSummaryCSV(*summary, filtered); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "report: wrote %s (%d sessions)\n", *out, len(filtered))
	return nil
}

// loadRunMeta reads the run metadata if it exists.
func loadRunMeta(resultsDir, runID string) map[string]any {
	data, err := os.ReadFile(filepath.Join(resultsDir, "run-meta-"+runID+".json"))
	if err != nil {
		return nil
	}
	value := map[string]any{}
	if err := json.Unmarshal(data, &value); err != nil {
		return nil
	}
	return value
}

// renderReport builds the markdown.
func renderReport(runID, resultsDir string, stateValue state, rows []SessionResult, meta map[string]any) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Workspace VFS real-world benchmark (%s)\n\n", runID)
	fmt.Fprintf(&b, "Generated %s by `%s`.\n\n", time.Now().UTC().Format(time.RFC3339), version)

	b.WriteString("## Environment\n\n")
	if meta != nil {
		fmt.Fprintf(&b, "- Go: %v, CPUs: %v, GOMAXPROCS: %v\n", meta["goVersion"], meta["cpus"], meta["gomaxprocs"])
		fmt.Fprintf(&b, "- Repetitions per group: %v; cache quota: %s; memory cache: %s; prefetch workers: %v\n",
			meta["reps"], formatBytes(toInt64(meta["cacheBytes"])), formatBytes(toInt64(meta["memoryBytes"])), meta["concurrency"])
		fmt.Fprintf(&b, "- Page cache dropped between repetitions: %v\n", meta["dropCaches"])
		fmt.Fprintf(&b, "- Command: `%v`\n", meta["command"])
	}
	b.WriteString("\n")

	b.WriteString("## Repositories\n\n")
	b.WriteString("| Repository | Kind | Commit | Files | Bytes | Snapshot | Snapshot build (ms, median of reps) |\n")
	b.WriteString("| --- | --- | --- | ---: | ---: | --- | ---: |\n")
	for _, ws := range stateValue.Workspaces {
		builds := make([]float64, 0, 3)
		snapshotID := ""
		var objects int64
		for _, snap := range stateValue.Snapshots {
			if snap.Repo != ws.Name {
				continue
			}
			builds = append(builds, float64(snap.BuildMs))
			snapshotID = snap.SnapshotID
			objects = snap.Objects
		}
		fmt.Fprintf(&b, "| %s | %s | `%s` | %d | %s | `%s` (%d objects) | %s |\n",
			ws.Name, ws.Kind, short(ws.Commit), ws.Files, formatBytes(ws.Bytes), short(snapshotID), objects, fmtMs(median(builds)))
	}
	b.WriteString("\n")

	b.WriteString("## Traces\n\n")
	b.WriteString("| Repository | Class | Ops | Files | Read bytes | Writes | Seed | Simulated think time (s) |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, manifest := range stateValue.Traces {
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %s | %d | %d | %.1f |\n",
			manifest.Repo, manifest.Class, manifest.Ops, manifest.Files, formatBytes(manifest.Bytes), manifest.Writes,
			manifest.Seed, float64(manifest.ThinkTotalUs)/1e6)
	}
	b.WriteString("\n")

	b.WriteString("## Method in brief\n\n")
	b.WriteString("- `proc` rows run in the benchmark process: A restores the snapshot to disk, B serves the VFS with the policy off, C serves it with the adaptive policy on.\n")
	b.WriteString("- `mount` rows run in a child process inside `unshare -Urm`, with go-fuse `DirectMount: true`; the trace uses ordinary `open`/`read`/`write` on the mount point.\n")
	b.WriteString("- The FUSE server runs `SingleThreaded: true`. go-fuse retires request readers at its reader cap, and a burst of kernel requests could retire every reader and leave the mount waiting forever; one reader keeps the connection alive at the cost of serialized request handling.\n")
	b.WriteString("- A has no mount form. `A*` in the mount tables is the direct-directory baseline repeated from the in-process table; A and B/C are never timed in the same process.\n")
	b.WriteString("- `cold start -> first read` is session start to the first read that returned at least one byte. For A it includes the whole restore; for mount rows it includes mount setup.\n")
	b.WriteString("- `first-read p50/p90` are computed over the repeated sessions of the group (n = repetitions), not over reads.\n")
	b.WriteString("- `read p50/p90` are the medians of the per-session read-latency percentiles.\n")
	b.WriteString("- `fetched` counts bytes the store served after cache deduplication, including prefetch. A restores the whole snapshot, so its fetched bytes are the snapshot size.\n")
	b.WriteString("- `disk footprint` is the cache L2 peak plus the spool plus this session's access journal. Variant B runs the policy off, and an off policy writes no journal, so B's footprint is cache plus spool. Variant C records a journal and its footprint includes the measured journal size. A has no cache and no journal, so its footprint is the restored tree.\n")
	b.WriteString("- `fold` is the access-session close, which runs after `session` stops. C folds its journal into the access model there.\n")
	b.WriteString("- `plan files` is the number of files the adaptive policy planned for prefetch. B runs the policy off and reports 0.\n")
	b.WriteString("- `dir loads` counts the directory tree objects the volume decoded during the session. The volume decodes a directory when a session first lists it. A restores a directory tree instead, so it has no such counter and reports n/a.\n")
	b.WriteString("- Every measured session starts with an empty L1 and L2 cache. C learns in two unmeasured sessions whose caches are deleted.\n")
	b.WriteString("- Traces are closed-loop: the recorded timestamps are agent think time and are not slept through, so session time measures storage work.\n\n")

	writeModeTable(&b, "In-process sessions (`proc`)", stateValue, rows, "proc")
	writeModeTable(&b, "Mounted sessions (`mount`)", stateValue, rows, "mount")
	appendAuditSection(&b, resultsDir)

	b.WriteString("## Reading the numbers\n\n")
	b.WriteString("- Variant A should be read as the cost of the current full-recovery path: first read waits for the restore, and disk peak equals the workspace size.\n")
	b.WriteString("- Variant B trades restore time for per-file fetch work; its disk peak is the cache, not the workspace.\n")
	b.WriteString("- Variant C differs from B only in prefetch and retention. Compare C with B, never C with A alone.\n")
	b.WriteString("- Task results are `go build`/`go test` outcomes for the fix class. In-process B and C report `not-run-inprocess` because the API has no POSIX view for the Go tool.\n\n")
	b.WriteString("## Not measured here\n\n")
	b.WriteString("- Remote object storage or network CAS: the source is a local object directory, so no network latency is modelled.\n")
	b.WriteString("- Kubernetes, S6 shard loader, controller, and warm pool: not runnable in this environment (no container runtime or cluster).\n")
	b.WriteString("- Kernel-side FUSE statistics (`/sys/fs/fuse`), cgroup CPU throttling, and page-cache hit counters: unavailable inside the user namespace.\n")
	b.WriteString("- mmap and exec of virtual files: the VFS does not support them.\n")
	return b.String()
}

// appendAuditSection renders whatever the audit and verification commands wrote.
func appendAuditSection(b *strings.Builder, resultsDir string) {
	appendCSVTable(b, "## Audit: CPU profile by subsystem",
		filepath.Join(resultsDir, "audit", "cpu-categories.csv"),
		"Flat CPU percentage per subsystem, averaged over the profile repetitions. The mapping is by symbol and the raw `go tool pprof -top` output is saved next to each profile.")
	appendCSVTable(b, "## Audit: prefetch concurrency sweep",
		filepath.Join(resultsDir, "audit", "prefetch-sweep.csv"),
		"Variant C with different prefetch worker counts, against the B baseline, in both ascending (`fwd`) and descending (`rev`) order. Same trace, same cache quota, model learned before each measured session.")
	appendCSVTable(b, "## Audit: L2 checksum cost",
		filepath.Join(resultsDir, "audit", "l2-verify.csv"),
		"One B session with `VerifyDiskRead` on and one with it off. `l2Hits` is the number of reads that paid the checksum.")
	appendCSVTable(b, "## Audit: access-session close",
		filepath.Join(resultsDir, "audit", "fold.csv"),
		"Session time stops before the access session closes. C folds its journal into the model in `Close`, so `foldMs` is work C pays that the session column does not show. `journalBytes` is the journal both B and C write during the session.")
	appendCSVTable(b, "## Audit: scan summary",
		filepath.Join(resultsDir, "audit", "scan-summary.csv"), "")
	appendCSVTable(b, "## Content verification",
		filepath.Join(resultsDir, "verify.csv"),
		"Every variant reads the same sampled files; `mismatches` counts bytes that differ from the source.")
}

// appendCSVTable renders one CSV file as a markdown table.
func appendCSVTable(b *strings.Builder, title, path, note string) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	records, err := csv.NewReader(file).ReadAll()
	if err != nil || len(records) < 2 {
		return
	}
	fmt.Fprintf(b, "%s\n\n", title)
	if note != "" {
		fmt.Fprintf(b, "%s\n\n", note)
	}
	header := records[0]
	b.WriteString("| " + strings.Join(header, " | ") + " |\n")
	b.WriteString("|" + strings.Repeat(" --- |", len(header)) + "\n")
	for _, record := range records[1:] {
		b.WriteString("| " + strings.Join(record, " | ") + " |\n")
	}
	b.WriteString("\n")
}

// writeModeTable renders one mode's per-repo tables.
func writeModeTable(b *strings.Builder, title string, stateValue state, rows []SessionResult, mode string) {
	fmt.Fprintf(b, "## %s\n\n", title)
	for _, ws := range stateValue.Workspaces {
		repoRows := make([]SessionResult, 0, len(rows))
		for _, row := range rows {
			if row.Repo == ws.Name && row.Mode == mode {
				repoRows = append(repoRows, row)
			}
		}
		if len(repoRows) == 0 {
			continue
		}
		fmt.Fprintf(b, "### %s\n\n", ws.Name)
		b.WriteString("| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fold (ms) | Fetched | Disk footprint (cache+spool+journal) | Hit | Read p50 / p90 | Plan files | Dir loads | Task |\n")
		b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
		groups := groupSessions(repoRows)
		keys := sortedGroups(groups)
		if mode == "mount" {
			// A has no mount form. Show its direct-directory row first so each
			// class has the same baseline in the same table, marked with a *.
			procRows := make([]SessionResult, 0, len(rows))
			for _, row := range rows {
				if row.Repo == ws.Name && row.Mode == "proc" && row.Variant == variantFull {
					procRows = append(procRows, row)
				}
			}
			procGroups := groupSessions(procRows)
			for _, key := range sortedGroups(procGroups) {
				writeAggregateRow(b, procGroups[key], "A*")
			}
		}
		for _, key := range keys {
			writeAggregateRow(b, groups[key], "")
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
}

// writeAggregateRow renders one variant/class row of a report table.
func writeAggregateRow(b *strings.Builder, rowsOfGroup []SessionResult, label string) {
	if len(rowsOfGroup) == 0 {
		return
	}
	agg := aggregateGroup(rowsOfGroup)
	first := agg.Stats["firstReadUs"]
	session := agg.Stats["sessionMs"]
	fetched := agg.Stats["bytesFetched"]
	peak := agg.Stats["diskFootprintBytes"]
	readP50 := agg.Stats["readP50Us"]
	readP90 := agg.Stats["readP90Us"]
	variant := rowsOfGroup[0].Variant
	if label != "" {
		variant = label
	}
	// A has no access observer and no tree objects: it restores a directory
	// tree instead of decoding tree objects, so these three cells are n/a.
	foldCell, planCell, dirCell := "n/a", "n/a", "n/a"
	if rowsOfGroup[0].Variant != variantFull {
		foldCell = fmtMs(agg.Stats["foldMs"].Median)
		planCell = fmt.Sprintf("%.0f", agg.Stats["planFiles"].Median)
		dirCell = fmt.Sprintf("%.0f", agg.Stats["dirLoads"].Median)
	}
	fmt.Fprintf(b, "| %s | %s | %d | %s [%s - %s] | %s / %s | %s [range %s] | %s | %s | %s | %s | %s / %s | %s | %s | %s |\n",
		rowsOfGroup[0].Class, variant, agg.N,
		fmtMs(first.Median/1000), fmtMs(first.Min/1000), fmtMs(first.Max/1000),
		fmtMs(first.P50/1000), fmtMs(first.P90/1000),
		fmtMs(session.Median), fmtMs(session.Range),
		foldCell, formatBytes(int64(fetched.Median)), formatBytes(int64(peak.Median)),
		hitCell(rowsOfGroup), fmtMs(readP50.Median/1000), fmtMs(readP90.Median/1000),
		planCell, dirCell, taskCell(rowsOfGroup))
}

// taskCell summarizes task outcomes.
func taskCell(rows []SessionResult) string {
	seen := make([]string, 0, len(rows))
	for _, row := range rows {
		value := row.TaskResult
		if value == "" {
			value = "n/a"
		}
		if !containsString(seen, value) {
			seen = append(seen, value)
		}
	}
	sort.Strings(seen)
	return strings.Join(seen, ",")
}

// hitCell renders the hit ratio, or n/a when the variant has no cache.
func hitCell(rows []SessionResult) string {
	for _, row := range rows {
		if row.Variant == variantFull {
			return "n/a"
		}
	}
	agg := aggregateGroup(rows)
	return fmt.Sprintf("%.0f%%", agg.Stats["hitRatio"].Median*100)
}

// containsString reports membership.
func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// short truncates a hash for a table.
func short(value string) string {
	if len(value) > 12 {
		return value[:12]
	}
	return value
}

// toInt64 converts a JSON number.
func toInt64(value any) int64 {
	switch typed := value.(type) {
	case float64:
		return int64(typed)
	case int64:
		return typed
	default:
		return 0
	}
}

// writeSummaryCSV writes the aggregated table as CSV next to the report.
func writeSummaryCSV(path string, rows []SessionResult) error {
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	defer writer.Flush()
	if err := writer.Write([]string{"repo", "mode", "class", "variant", "n", "firstReadMsMedian", "firstReadMsMin", "firstReadMsMax", "firstReadP50Ms", "firstReadP90Ms", "sessionMsMedian", "sessionMsRange", "foldMsMedian", "bytesFetchedMedian", "cachePeakMedian", "journalMedian", "diskFootprintMedian", "hitRatioMedian", "readP50Ms", "readP90Ms", "planFilesMedian", "dirLoadsMedian", "task"}); err != nil {
		return err
	}
	groups := groupSessions(rows)
	for _, key := range sortedGroups(groups) {
		groupRows := groups[key]
		agg := aggregateGroup(groupRows)
		first := agg.Stats["firstReadUs"]
		session := agg.Stats["sessionMs"]
		row := []string{
			groupRows[0].Repo, groupRows[0].Mode, groupRows[0].Class, groupRows[0].Variant,
			fmt.Sprint(agg.N),
			fmt.Sprintf("%.1f", first.Median/1000), fmt.Sprintf("%.1f", first.Min/1000), fmt.Sprintf("%.1f", first.Max/1000),
			fmt.Sprintf("%.1f", first.P50/1000), fmt.Sprintf("%.1f", first.P90/1000),
			fmt.Sprintf("%.1f", session.Median), fmt.Sprintf("%.1f", session.Range),
			fmt.Sprintf("%.1f", agg.Stats["foldMs"].Median),
			i64(int64(agg.Stats["bytesFetched"].Median)), i64(int64(agg.Stats["diskPeakBytes"].Median)),
			i64(int64(agg.Stats["journalBytes"].Median)), i64(int64(agg.Stats["diskFootprintBytes"].Median)),
			fmt.Sprintf("%.4f", agg.Stats["hitRatio"].Median),
			fmt.Sprintf("%.1f", agg.Stats["readP50Us"].Median/1000), fmt.Sprintf("%.1f", agg.Stats["readP90Us"].Median/1000),
			fmt.Sprintf("%.0f", agg.Stats["planFiles"].Median), fmt.Sprintf("%.0f", agg.Stats["dirLoads"].Median),
			taskCell(groupRows),
		}
		if err := writer.Write(row); err != nil {
			return err
		}
	}
	return writer.Error()
}
