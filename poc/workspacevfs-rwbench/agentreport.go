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
	_ "embed"
	"encoding/csv"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// deepseekReceipt records what was and was not verified about the reference
// harness. The prepare step writes it next to the results so the report and the
// reader see the same text.
//
//go:embed agent-bench/deepseek-harness.md
var deepseekReceipt string

// agentColumns is the raw CSV schema for agent sessions. It is separate from
// rawColumns so the trace matrix and the agent matrix never share a header.
var agentColumns = []string{
	"runID", "repo", "commit", "snapshotID", "variant", "mode", "class", "rep", "session", "policy",
	"actions", "reads", "writes", "hits", "hitRatio", "bytesRequested", "bytesFetched",
	"firstReadUs", "firstFetchUs", "mountSetupUs", "sessionMs", "restoreMs", "foldMs", "taskMs", "restoreBytes",
	"preloadMs", "preloadFiles", "preloadBytes",
	"exploreMs", "searchMs", "readMs", "editMs", "verifyMs",
	"diskPeakBytes", "cacheBytes", "spoolBytes", "journalBytes", "journalSource", "diskFootprintBytes",
	"dirLoads", "planFiles", "prefetchFiles", "prefetchBytes",
	"fetchedObjects", "l1Hits", "l2Hits", "cacheMisses", "readP50Us", "readP90Us",
	"readErrors", "mismatches", "taskResult", "taskDetail", "notes",
}

// phaseMs returns one phase's duration.
func phaseMs(r SessionResult, phase string) int64 {
	if stat, ok := r.Phases[phase]; ok {
		return stat.Ms
	}
	return 0
}

// appendAgentRaw appends one agent session to raw-agent.csv.
func appendAgentRaw(path string, r SessionResult) error {
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	_, statErr := os.Stat(path)
	newFile := os.IsNotExist(statErr)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	if newFile {
		if err := writer.Write(agentColumns); err != nil {
			return err
		}
	}
	row := []string{
		r.RunID, r.Repo, r.Commit, r.SnapshotID, r.Variant, r.Mode, r.Class,
		strconv.Itoa(r.Rep), strconv.Itoa(r.Session), r.Policy,
		i64(r.Actions), i64(r.Reads), i64(r.Writes), i64(r.Hits), f64(r.HitRatio),
		i64(r.BytesRequested), i64(r.BytesFetched),
		i64(r.FirstReadUs), i64(r.FirstFetchUs), i64(r.MountSetupUs), i64(r.SessionMs),
		i64(r.RestoreMs), i64(r.FoldMs), i64(r.TaskMs), i64(r.RestoreBytes),
		i64(r.PreloadMs), i64(r.PreloadFiles), i64(r.PreloadBytes),
		i64(phaseMs(r, phaseExplore)), i64(phaseMs(r, phaseSearch)), i64(phaseMs(r, phaseRead)),
		i64(phaseMs(r, phaseEdit)), i64(phaseMs(r, phaseVerify)),
		i64(r.DiskPeakBytes), i64(r.CacheBytes), i64(r.SpoolBytes), i64(r.JournalBytes), r.JournalSource,
		i64(r.DiskFootprintBytes), i64(r.DirLoads), strconv.Itoa(r.PlanFiles),
		i64(r.PrefetchFiles), i64(r.PrefetchBytes),
		i64(r.FetchedObjects), i64(r.L1Hits), i64(r.L2Hits), i64(r.CacheMisses),
		i64(r.ReadP50Us), i64(r.ReadP90Us),
		i64(r.ReadErrors), i64(r.Mismatches), r.TaskResult, csvEscape(r.TaskDetail), csvEscape(r.Notes),
	}
	if err := writer.Write(row); err != nil {
		return err
	}
	writer.Flush()
	return writer.Error()
}

// readAgentRaw loads agent sessions from raw-agent.csv.
func readAgentRaw(path string) ([]SessionResult, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	records, err := csv.NewReader(file).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(records) < 2 {
		return nil, nil
	}
	index := make(map[string]int, len(records[0]))
	for i, name := range records[0] {
		index[name] = i
	}
	out := make([]SessionResult, 0, len(records)-1)
	for _, record := range records[1:] {
		row := SessionResult{
			RunID: field(record, index, "runID"), Repo: field(record, index, "repo"),
			Commit: field(record, index, "commit"), SnapshotID: field(record, index, "snapshotID"),
			Variant: field(record, index, "variant"), Mode: field(record, index, "mode"),
			Class: field(record, index, "class"), Policy: field(record, index, "policy"),
			Rep: atoi(field(record, index, "rep")), Session: atoi(field(record, index, "session")),
			Actions: i64v(field(record, index, "actions")), Reads: i64v(field(record, index, "reads")),
			Writes: i64v(field(record, index, "writes")), Hits: i64v(field(record, index, "hits")),
			HitRatio: f64v(field(record, index, "hitRatio")),
			BytesRequested: i64v(field(record, index, "bytesRequested")),
			BytesFetched:   i64v(field(record, index, "bytesFetched")),
			FirstReadUs:    i64v(field(record, index, "firstReadUs")),
			FirstFetchUs:   i64v(field(record, index, "firstFetchUs")),
			MountSetupUs:   i64v(field(record, index, "mountSetupUs")),
			SessionMs:      i64v(field(record, index, "sessionMs")),
			RestoreMs:      i64v(field(record, index, "restoreMs")),
			FoldMs:         i64v(field(record, index, "foldMs")),
			TaskMs:         i64v(field(record, index, "taskMs")),
			RestoreBytes:   i64v(field(record, index, "restoreBytes")),
			PreloadMs:      i64v(field(record, index, "preloadMs")),
			PreloadFiles:   i64v(field(record, index, "preloadFiles")),
			PreloadBytes:   i64v(field(record, index, "preloadBytes")),
			DiskPeakBytes:  i64v(field(record, index, "diskPeakBytes")),
			CacheBytes:     i64v(field(record, index, "cacheBytes")),
			SpoolBytes:     i64v(field(record, index, "spoolBytes")),
			JournalBytes:   i64v(field(record, index, "journalBytes")),
			JournalSource:  field(record, index, "journalSource"),
			DiskFootprintBytes: i64v(field(record, index, "diskFootprintBytes")),
			DirLoads:       i64v(field(record, index, "dirLoads")),
			PlanFiles:      atoi(field(record, index, "planFiles")),
			PrefetchFiles:  i64v(field(record, index, "prefetchFiles")),
			PrefetchBytes:  i64v(field(record, index, "prefetchBytes")),
			FetchedObjects: i64v(field(record, index, "fetchedObjects")),
			L1Hits:         i64v(field(record, index, "l1Hits")),
			L2Hits:         i64v(field(record, index, "l2Hits")),
			CacheMisses:    i64v(field(record, index, "cacheMisses")),
			ReadP50Us:      i64v(field(record, index, "readP50Us")),
			ReadP90Us:      i64v(field(record, index, "readP90Us")),
			ReadErrors:     i64v(field(record, index, "readErrors")),
			Mismatches:     i64v(field(record, index, "mismatches")),
			TaskResult:     field(record, index, "taskResult"),
			TaskDetail:     field(record, index, "taskDetail"),
			Notes:          field(record, index, "notes"),
			Phases:         make(map[string]PhaseStat),
		}
		for _, phase := range agentPhases() {
			row.Phases[phase] = PhaseStat{Ms: i64v(field(record, index, phase+"Ms"))}
		}
		row.Phases[phasePreload] = PhaseStat{Ms: row.PreloadMs}
		out = append(out, row)
	}
	return out, nil
}

// cmdAgentReport aggregates raw-agent.csv into REPORT-agent.md.
func cmdAgentReport(args []string) error {
	fs := flag.NewFlagSet("agent-report", flag.ContinueOnError)
	common := addCommon(fs)
	runID := fs.String("run-id", "", "run to report (default: newest in raw-agent.csv)")
	out := fs.String("out", "", "output markdown (default: <results>/REPORT-agent.md)")
	summary := fs.String("summary", "", "output summary CSV (default: <results>/summary-agent.csv)")
	deepseek := fs.String("deepseek-receipt", "", "path to the verified DeepSeek Harness facts (default: <results>/deepseek-harness.md)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rows, err := readAgentRaw(filepath.Join(common.resultsDir, "raw-agent.csv"))
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return fmt.Errorf("raw-agent.csv has no sessions; run agent-run first")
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
	if *deepseek == "" {
		*deepseek = filepath.Join(common.resultsDir, "deepseek-harness.md")
	}
	stateValue, _ := loadStateIfPresent(common.resultsDir)
	report := renderAgentReport(*runID, filtered, stateValue, *deepseek)
	if *out == "" {
		*out = filepath.Join(common.resultsDir, "REPORT-agent.md")
	}
	if err := writeText(*out, report); err != nil {
		return err
	}
	if *summary == "" {
		*summary = filepath.Join(common.resultsDir, "summary-agent.csv")
	}
	if err := writeAgentSummary(*summary, filtered); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "agent-report: wrote %s (%d sessions)\n", *out, len(filtered))
	return nil
}

// writeAgentSummary writes one row per repository and variant.
func writeAgentSummary(path string, rows []SessionResult) error {
	groups := make(map[string][]SessionResult)
	for _, row := range rows {
		groups[row.Repo+"|"+row.Variant] = append(groups[row.Repo+"|"+row.Variant], row)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	defer writer.Flush()
	header := []string{"repo", "variant", "policy", "n", "sessionMs", "firstReadUs", "firstFetchUs",
		"bytesFetched", "hitRatio", "diskFootprintBytes", "dirLoads", "exploreMs", "searchMs", "readMs",
		"editMs", "verifyMs", "preloadMs", "taskResult"}
	if err := writer.Write(header); err != nil {
		return err
	}
	for _, key := range keys {
		group := groups[key]
		agg := aggregateAgent(group)
		task := taskCell(group)
		row := []string{group[0].Repo, group[0].Variant, group[0].Policy, strconv.Itoa(len(group)),
			fmt.Sprintf("%.0f", agg["sessionMs"].Median), fmt.Sprintf("%.0f", agg["firstReadUs"].Median),
			fmt.Sprintf("%.0f", agg["firstFetchUs"].Median), fmt.Sprintf("%.0f", agg["bytesFetched"].Median),
			fmt.Sprintf("%.4f", agg["hitRatio"].Median), fmt.Sprintf("%.0f", agg["diskFootprintBytes"].Median),
			fmt.Sprintf("%.0f", agg["dirLoads"].Median), fmt.Sprintf("%.0f", agg["exploreMs"].Median),
			fmt.Sprintf("%.0f", agg["searchMs"].Median), fmt.Sprintf("%.0f", agg["readMs"].Median),
			fmt.Sprintf("%.0f", agg["editMs"].Median), fmt.Sprintf("%.0f", agg["verifyMs"].Median),
			fmt.Sprintf("%.0f", agg["preloadMs"].Median), task,
		}
		if err := writer.Write(row); err != nil {
			return err
		}
	}
	return writer.Error()
}

// aggregateAgent summarizes one repository and variant.
func aggregateAgent(rows []SessionResult) map[string]stat {
	out := make(map[string]stat)
	pick := func(f func(SessionResult) float64) []float64 {
		values := make([]float64, 0, len(rows))
		for _, row := range rows {
			values = append(values, f(row))
		}
		return values
	}
	out["sessionMs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.SessionMs) }))
	out["firstReadUs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.FirstReadUs) }))
	out["firstFetchUs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.FirstFetchUs) }))
	out["bytesFetched"] = summarize(pick(func(r SessionResult) float64 { return float64(r.BytesFetched) }))
	out["hitRatio"] = summarize(pick(func(r SessionResult) float64 { return r.HitRatio }))
	out["diskFootprintBytes"] = summarize(pick(func(r SessionResult) float64 { return float64(r.DiskFootprintBytes) }))
	out["dirLoads"] = summarize(pick(func(r SessionResult) float64 { return float64(r.DirLoads) }))
	out["preloadMs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.PreloadMs) }))
	out["preloadBytes"] = summarize(pick(func(r SessionResult) float64 { return float64(r.PreloadBytes) }))
	out["readP50Us"] = summarize(pick(func(r SessionResult) float64 { return float64(r.ReadP50Us) }))
	for _, phase := range append(agentPhases(), phasePreload) {
		phase := phase
		out[phase+"Ms"] = summarize(pick(func(r SessionResult) float64 { return float64(phaseMs(r, phase)) }))
	}
	return out
}

// renderAgentReport builds REPORT-agent.md.
func renderAgentReport(runID string, rows []SessionResult, stateValue state, receiptPath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Workspace VFS agent benchmark (%s)\n\n", runID)
	fmt.Fprintf(&b, "Generated %s by `%s`. Raw rows: `raw-agent.csv`. Aggregates: `summary-agent.csv`.\n\n",
		time.Now().UTC().Format(time.RFC3339), version)

	appendDeepSeekSection(&b, receiptPath)

	b.WriteString("## What this benchmark measures\n\n")
	b.WriteString("Each session is a scripted coding-agent episode against a real repository: explore the tree, ")
	b.WriteString("search for a symbol with ripgrep, read the matching files, append a comment to two files, ")
	b.WriteString("then prove the edit is visible to ripgrep and run the repository's own `go build` and `go test`.\n\n")
	b.WriteString("| Variant | Workspace | Data path |\n| --- | --- | --- |\n")
	b.WriteString("| A | full restore into a directory | plain files on the data disk |\n")
	b.WriteString("| B | on-demand VFS (adaptive policy off) | kernel FUSE mount |\n")
	b.WriteString("| C | on-demand VFS with the current adaptive policy | kernel FUSE mount |\n")
	b.WriteString("| H | cold-start heuristic through the `Planner` interface | kernel FUSE mount, preload before mount |\n\n")
	b.WriteString("A, B, C, and H all run the tools on a POSIX path, so the comparison is path-for-path. ")
	b.WriteString("A runs in the harness process after a restore; B, C, and H run in a child process inside ")
	b.WriteString("`unshare -Urm` with a direct FUSE mount. Session time for B/C/H therefore includes mount setup, ")
	b.WriteString("and `mountSetupUs` reports that part separately.\n\n")

	b.WriteString("### Repositories\n\n")
	b.WriteString("| Repository | Kind | Commit | Files | Bytes | Snapshot build ms |\n| --- | --- | --- | ---: | ---: | ---: |\n")
	for _, ws := range stateValue.Workspaces {
		builds := make([]float64, 0, 3)
		for _, snap := range stateValue.Snapshots {
			if snap.Repo == ws.Name {
				builds = append(builds, float64(snap.BuildMs))
			}
		}
		fmt.Fprintf(&b, "| %s | %s | `%s` | %d | %s | %s |\n", ws.Name, ws.Kind, short(ws.Commit),
			ws.Files, formatBytes(ws.Bytes), fmtMs(median(builds)))
	}
	b.WriteString("\n")

	repos := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, row := range rows {
		if !seen[row.Repo] {
			seen[row.Repo] = true
			repos = append(repos, row.Repo)
		}
	}
	sort.Strings(repos)
	for _, repo := range repos {
		writeAgentRepoSection(&b, repo, filterRepo(rows, repo))
	}

	appendPolicySection(&b, rows)
	appendAgentInterpretation(&b, rows, repos)
	appendAgentLimits(&b)
	return b.String()
}

// filterRepo returns the rows of one repository.
func filterRepo(rows []SessionResult, repo string) []SessionResult {
	out := make([]SessionResult, 0, len(rows))
	for _, row := range rows {
		if row.Repo == repo {
			out = append(out, row)
		}
	}
	return out
}

// writeAgentRepoSection writes one repository's tables.
func writeAgentRepoSection(b *strings.Builder, repo string, rows []SessionResult) {
	fmt.Fprintf(b, "## %s\n\n", repo)
	fmt.Fprintf(b, "Script: `agent/%s/session.json` (calls) and `agent/%s/session.jsonl` (event stream). ", repo, repo)
	fmt.Fprintf(b, "%d actions, identical for every variant and repetition.\n\n", rows[0].Actions)

	b.WriteString("| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |\n")
	b.WriteString("| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
	for _, variant := range []string{variantFull, variantOnDemand, variantAdaptive, variantHeuristic} {
		group := filterVariant(rows, variant)
		if len(group) == 0 {
			continue
		}
		agg := aggregateAgent(group)
		fmt.Fprintf(b, "| %s | %d | %s [%s, %s] | %s | %s | %s | %s | %s | %s | %s |\n",
			variant, len(group),
			fmtMs(agg["sessionMs"].Median), fmtMs(agg["sessionMs"].Min), fmtMs(agg["sessionMs"].Max),
			fmtUs(agg["firstReadUs"].Median), fmtUs(agg["firstFetchUs"].Median),
			formatBytes(int64(agg["bytesFetched"].Median)),
			fmt.Sprintf("%.2f", agg["hitRatio"].Median),
			formatBytes(int64(agg["diskFootprintBytes"].Median)),
			fmtMs(agg["dirLoads"].Median), taskCell(group))
	}
	b.WriteString("\n")

	b.WriteString("Per-phase median milliseconds:\n\n")
	b.WriteString("| Variant | preload | explore | search | read | edit | verify |\n| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, variant := range []string{variantFull, variantOnDemand, variantAdaptive, variantHeuristic} {
		group := filterVariant(rows, variant)
		if len(group) == 0 {
			continue
		}
		agg := aggregateAgent(group)
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s |\n", variant,
			fmtMs(agg[phasePreload+"Ms"].Median), fmtMs(agg[phaseExplore+"Ms"].Median),
			fmtMs(agg[phaseSearch+"Ms"].Median), fmtMs(agg[phaseRead+"Ms"].Median),
			fmtMs(agg[phaseEdit+"Ms"].Median), fmtMs(agg[phaseVerify+"Ms"].Median))
	}
	b.WriteString("\n")
}

// filterVariant returns the rows of one variant.
func filterVariant(rows []SessionResult, variant string) []SessionResult {
	out := make([]SessionResult, 0, len(rows))
	for _, row := range rows {
		if row.Variant == variant {
			out = append(out, row)
		}
	}
	return out
}

// appendDeepSeekSection quotes the verified harness facts.
func appendDeepSeekSection(b *strings.Builder, receiptPath string) {
	b.WriteString("## Reference harness: DeepSeek Harness\n\n")
	data, err := os.ReadFile(receiptPath)
	if err == nil {
		b.Write(data)
		if !strings.HasSuffix(string(data), "\n") {
			b.WriteString("\n")
		}
		b.WriteString("\n")
		return
	}
	b.WriteString(deepseekReceipt)
	b.WriteString("\n")
}

// appendPolicySection describes variant H's injection point.
func appendPolicySection(b *strings.Builder, rows []SessionResult) {
	b.WriteString("## Variant H and the policy interface\n\n")
	b.WriteString("The algorithm side injects a policy through `--policy <file.json>`. The file is an ordered list of ")
	b.WriteString("selection rules; each rule matches on path prefix, path suffix, or a `path.Match` glob, and may cap ")
	b.WriteString("files and bytes. The planner sees only stable metadata (`repo`, `commit`, `snapshotID`, session id, and ")
	b.WriteString("the path/size list), so the same policy produces the same plan on every run.\n\n")
	b.WriteString("```go\n")
	b.WriteString("type Planner interface {\n\tName() string\n\tPlan(ctx context.Context, in PlanInput) (Plan, error)\n}\n")
	b.WriteString("```\n\n")
	b.WriteString("A policy that preloads the README and the first 200 Go files:\n\n")
	b.WriteString("```json\n{\n  \"name\": \"readme-and-go\",\n  \"maxBytes\": 33554432,\n  \"rules\": [\n")
	b.WriteString("    {\"name\": \"readme\", \"glob\": \"README.md\", \"whole\": true},\n")
	b.WriteString("    {\"name\": \"go\", \"suffix\": \".go\", \"maxFiles\": 200}\n  ]\n}\n```\n\n")
	b.WriteString("Without `--policy`, H runs `stub-none` and preloads nothing: the interface is exercised, but no ")
	b.WriteString("heuristic is claimed. The current state of each H row:\n\n")
	b.WriteString("| Repository | Policy | Preload files | Preload bytes | Preload ms |\n| --- | --- | ---: | ---: | ---: |\n")
	repos := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Variant == variantHeuristic && !seen[row.Repo] {
			seen[row.Repo] = true
			repos = append(repos, row.Repo)
		}
	}
	sort.Strings(repos)
	for _, repo := range repos {
		group := filterVariant(filterRepo(rows, repo), variantHeuristic)
		agg := aggregateAgent(group)
		policy := group[0].Policy
		if policy == "" {
			policy = "none"
		}
		fmt.Fprintf(b, "| %s | %s | %.0f | %s | %s |\n", repo, policy,
			agg["preloadFiles"].Median, formatBytes(int64(agg["preloadBytes"].Median)), fmtMs(agg["preloadMs"].Median))
	}
	b.WriteString("\n")
}

// appendAgentInterpretation states what the numbers support.
func appendAgentInterpretation(b *strings.Builder, rows []SessionResult, repos []string) {
	b.WriteString("## What the measurements support\n\n")
	b.WriteString("**Measured.** The deltas below are computed from the medians in this run, per repository.\n\n")
	b.WriteString("| Repository | B vs A session | C vs A session | H vs A session | B bytes fetched | B footprint |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, repo := range repos {
		group := filterRepo(rows, repo)
		base := aggregateAgent(filterVariant(group, variantFull))
		onDemand := aggregateAgent(filterVariant(group, variantOnDemand))
		adaptive := aggregateAgent(filterVariant(group, variantAdaptive))
		heuristic := aggregateAgent(filterVariant(group, variantHeuristic))
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s |\n", repo,
			deltaPercent(base["sessionMs"].Median, onDemand["sessionMs"].Median),
			deltaPercent(base["sessionMs"].Median, adaptive["sessionMs"].Median),
			deltaPercent(base["sessionMs"].Median, heuristic["sessionMs"].Median),
			deltaCount(base["bytesFetched"].Median, onDemand["bytesFetched"].Median),
			deltaCount(base["diskFootprintBytes"].Median, onDemand["diskFootprintBytes"].Median))
	}
	b.WriteString("\n")
	b.WriteString("**Inferred, not measured.** Local CPU time and page cache state on the host change absolute ")
	b.WriteString("numbers; only ratios within one run are comparable. The `go build` and `go test` phases run against ")
	b.WriteString("a warm Go build cache filled during `agent-prepare`, so their times reflect an incremental build, ")
	b.WriteString("not a cold toolchain. A restore writes the whole tree to the data disk before the first tool runs; ")
	b.WriteString("B, C, and H never materialize the untouched files, which is why their footprint differs.\n\n")
}

// appendAgentLimits lists what this environment cannot measure.
func appendAgentLimits(b *strings.Builder) {
	b.WriteString("## Not measured here\n\n")
	b.WriteString("- Kubernetes cluster behaviour: no container runtime and no KVM in this environment, so `kind`, the ")
	b.WriteString("controller, and the S6 snapshot path are untested. Variant A restores through the PoC's own restore ")
	b.WriteString("code, not through S6.\n")
	b.WriteString("- Remote CAS and object-store latency: the store is local.\n")
	b.WriteString("- cgroup-level isolation and memory pressure: the session runs under the harness cgroup only, and ")
	b.WriteString("memory use is not capped per session.\n")
	b.WriteString("- Multi-threaded FUSE: the mount runs `SingleThreaded`, so the server serializes requests. A production ")
	b.WriteString("mount with several readers would show different search and build times.\n")
	b.WriteString("- `mmap` and direct I/O paths: tools here use ordinary read/write syscalls through the mount.\n")
	b.WriteString("- A real model in the loop: the script is fixed, so token usage, retries, and model-driven command ")
	b.WriteString("variation are out of scope.\n")
	b.WriteString("- The DeepSeek Harness itself was not executed (no model credentials); only its repository, event ")
	b.WriteString("schema, and session-log format were read and mirrored.\n")
}

// deltaPercent renders the change from base to value as a signed percentage.
func deltaPercent(base, value float64) string {
	if base == 0 {
		return "n/a"
	}
	change := (value - base) / base * 100
	return fmt.Sprintf("%+.1f%%", change)
}

// deltaCount renders the change from base to value as a signed count.
func deltaCount(base, value float64) string {
	if base == 0 {
		return "n/a"
	}
	change := (value - base) / base * 100
	return fmt.Sprintf("%+.1f%%", change)
}
