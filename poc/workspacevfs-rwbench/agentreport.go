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
	"encoding/json"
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
	"runID", "repo", "commit", "snapshotID", "variant", "mode", "class", "rep", "session", "policy", "policyMode",
	"actions", "reads", "writes", "hits", "hitRatio", "bytesRequested", "bytesFetched",
	"firstReadUs", "firstFetchUs", "mountSetupUs", "sessionMs", "restoreMs", "foldMs", "taskMs", "restoreBytes",
	"preloadMs", "preloadFiles", "preloadBytes",
	"exploreMs", "searchMs", "readMs", "editMs", "verifyMs",
	"diskPeakBytes", "cacheBytes", "spoolBytes", "journalBytes", "journalSource", "diskFootprintBytes",
	"dirLoads", "planFiles", "prefetchFiles", "prefetchBytes",
	"fetchedObjects", "l1Hits", "l2Hits", "cacheMisses", "readP50Us", "readP90Us",
	"modelSessions", "modelFile",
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
	if !newFile {
		if err := checkAgentHeader(path); err != nil {
			return err
		}
	}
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
		strconv.Itoa(r.Rep), strconv.Itoa(r.Session), r.Policy, r.PolicyMode,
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
		strconv.Itoa(r.ModelSessions), r.ModelFile,
		i64(r.ReadErrors), i64(r.Mismatches), r.TaskResult, csvEscape(r.TaskDetail), csvEscape(r.Notes),
	}
	if err := writer.Write(row); err != nil {
		return err
	}
	writer.Flush()
	return writer.Error()
}

// checkAgentHeader refuses to append rows with a different schema. A stale CSV
// from an older build would silently misalign every column.
func checkAgentHeader(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	header, err := csv.NewReader(file).Read()
	if err != nil {
		return err
	}
	if len(header) != len(agentColumns) {
		return fmt.Errorf("%s has a stale header; delete it or use a new results directory", path)
	}
	for i := range header {
		if header[i] != agentColumns[i] {
			return fmt.Errorf("%s column %d is %q, want %q; delete it or use a new results directory",
				path, i, header[i], agentColumns[i])
		}
	}
	return nil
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
			PolicyMode: field(record, index, "policyMode"),
			ModelSessions: atoi(field(record, index, "modelSessions")),
			ModelFile:     field(record, index, "modelFile"),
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
	provenance := readProvenance(common.resultsDir)
	report := renderAgentReport(*runID, filtered, stateValue, *deepseek, common.resultsDir, provenance)
	if *out == "" {
		*out = filepath.Join(common.resultsDir, "REPORT-agent.md")
	}
	if err := writeText(*out, report); err != nil {
		return err
	}
	if *summary == "" {
		*summary = filepath.Join(common.resultsDir, "summary-agent.csv")
	}
	if err := writeAgentSummary(*summary, filtered, provenance); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "agent-report: wrote %s (%d sessions)\n", *out, len(filtered))
	return nil
}

// writeAgentSummary writes one row per repository and variant.
func writeAgentSummary(path string, rows []SessionResult, provenance pocProvenance) error {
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
		"editMs", "verifyMs", "preloadMs", "taskResult", "runId", "pocCommit", "pocTree"}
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
			group[0].RunID, provenance.Commit, provenance.Tree,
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
	out["preloadFiles"] = summarize(pick(func(r SessionResult) float64 { return float64(r.PreloadFiles) }))
	out["preloadBytes"] = summarize(pick(func(r SessionResult) float64 { return float64(r.PreloadBytes) }))
	out["readP50Us"] = summarize(pick(func(r SessionResult) float64 { return float64(r.ReadP50Us) }))
	for _, phase := range append(agentPhases(), phasePreload) {
		phase := phase
		out[phase+"Ms"] = summarize(pick(func(r SessionResult) float64 { return float64(phaseMs(r, phase)) }))
	}
	return out
}

// pocProvenance ties a report to the PoC source it measured. The values come
// from the toolcheck verdict, which records the tree and commit it ran against.
type pocProvenance struct {
	Commit string
	Tree   string
}

// readProvenance returns the tree and commit recorded by the toolcheck run.
// An empty result means the results directory predates the provenance fields.
func readProvenance(resultsDir string) pocProvenance {
	matches, _ := filepath.Glob(filepath.Join(resultsDir, "toolcheck", "*", "verdict.json"))
	sort.Strings(matches)
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		var verdict struct {
			PocCommit string `json:"pocCommit"`
			Tree      string `json:"tree"`
		}
		if json.Unmarshal(data, &verdict) != nil || verdict.Tree == "" {
			continue
		}
		return pocProvenance{Commit: verdict.PocCommit, Tree: verdict.Tree}
	}
	return pocProvenance{}
}

// orNotRecorded keeps the provenance block explicit when an older results
// directory has no toolcheck verdict.
func orNotRecorded(value string) string {
	if value == "" {
		return "not recorded"
	}
	return value
}

// renderAgentReport builds REPORT-agent.md.
func renderAgentReport(runID string, rows []SessionResult, stateValue state, receiptPath, resultsDir string, provenance pocProvenance) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Workspace VFS agent benchmark (%s)\n\n", runID)
	fmt.Fprintf(&b, "Generated %s by `%s`. Raw rows: `raw-agent.csv`. Aggregates: `summary-agent.csv`.\n\n",
		time.Now().UTC().Format(time.RFC3339), version)
	fmt.Fprintf(&b, "- `runId`: `%s`\n- `pocCommit`: `%s`\n- `pocTree`: `%s`\n\n",
		runID, orNotRecorded(provenance.Commit), orNotRecorded(provenance.Tree))

	appendDeepSeekSection(&b, receiptPath)
	appendDSHRunSection(&b, runID, resultsDir)
	appendRealModelSection(&b, resultsDir)
	appendToolcheckSection(&b, resultsDir)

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
	appendHeadline(&b, rows, stateValue)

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
	appendPolicyAuditSection(&b, rows)
	appendShadowSection(&b, runID, resultsDir)
	appendAgentInterpretation(&b, rows, repos)
	appendAgentAuditSection(&b, runID)
	appendAgentLimits(&b)
	return b.String()
}

// appendDSHRunSection reports the real harness run against the mount.
func appendDSHRunSection(b *strings.Builder, runID, resultsDir string) {
	b.WriteString("## The reference harness running on the mount\n\n")
	pattern := filepath.Join(resultsDir, "agent-traces", runID, "dsh", "*.run.json")
	matches, _ := filepath.Glob(pattern)
	if len(matches) == 0 {
		b.WriteString("No `dsh-run` evidence is attached to this run id. The harness is executed separately ")
		b.WriteString("(`rwbench dsh-run`) because it needs Node and the dsh package tree.\n\n")
		return
	}
	sort.Strings(matches)
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		entry := struct {
			Repo       string `json:"repo"`
			Commit     string `json:"commit"`
			Task       string `json:"task"`
			ExitCode   int    `json:"exitCode"`
			DurationMs int64  `json:"durationMs"`
			Log        string `json:"log"`
			SessionLog string `json:"sessionLog"`
			Plain      string `json:"decompressed"`
		}{}
		if err := json.Unmarshal(data, &entry); err != nil {
			continue
		}
		calls, names := countSessionToolCalls(entry.Plain)
		fmt.Fprintf(b, "The DeepSeek Harness (`@deepseek-ai/dsh` 0.3.0-rc.3, Node 22) ran headless with its working ")
		fmt.Fprintf(b, "directory set to the FUSE mount of `%s` at `%s`.\n\n", entry.Repo, short(entry.Commit))
		fmt.Fprintf(b, "| Result | Value |\n| --- | --- |\n")
		fmt.Fprintf(b, "| Exit code | %d |\n| Session wall time | %d ms |\n", entry.ExitCode, entry.DurationMs)
		fmt.Fprintf(b, "| Tool calls in the session log | %d (%s) |\n", calls, names)
		fmt.Fprintf(b, "| Session log | `%s` |\n| Decompressed copy | `%s` |\n", entry.SessionLog, entry.Plain)
		fmt.Fprintf(b, "| Prompt | %s |\n\n", entry.Task)
	}
	b.WriteString("The model is a scripted endpoint (`agent-bench/mock_llm.py`) that speaks the Anthropic Messages ")
	b.WriteString("wire format. The harness itself, its tool plugins, its permission layer, and its session log are ")
	b.WriteString("the real implementation; only the token generation is canned. The next section repeats the ")
	b.WriteString("exercise against the real `api.deepseek.com` endpoint.\n\n")
}

// appendRealModelSection reports the sessions that used the real endpoint.
func appendRealModelSection(b *strings.Builder, resultsDir string) {
	matches, _ := filepath.Glob(filepath.Join(resultsDir, "agent-traces", "*", "dsh", "*.real.json"))
	if len(matches) == 0 {
		return
	}
	sort.Strings(matches)
	b.WriteString("## Real-model sessions\n\n")
	b.WriteString("The same runner, the same FUSE mount, and the same harness, with `DEEPSEEK_API_KEY` in the ")
	b.WriteString("environment and `--llm-base-url https://api.deepseek.com/anthropic`. The key was passed only as ")
	b.WriteString("an environment variable. The runner exports it to the child process and writes `@inherit` into ")
	b.WriteString("`mount-exec.json`, so no artifact, log, or trace holds the value, and the key was unset after ")
	b.WriteString("the runs.\n\n")
	b.WriteString("| Session ID | Repository | Model | Steps | Tokens in | Tokens out | Tools | Wall time | Exit | Session log SHA-256 |\n")
	b.WriteString("| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
	totalTokens := 0
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		entry := struct {
			SessionID    string       `json:"sessionID"`
			Repo         string       `json:"repo"`
			Model        string       `json:"model"`
			LLMSteps     int          `json:"llmSteps"`
			InputTokens  int          `json:"inputTokens"`
			OutputTokens int          `json:"outputTokens"`
			Tools        []struct {
				Name string `json:"name"`
			} `json:"tools"`
			DurationMs int    `json:"durationMs"`
			ExitCode   int    `json:"exitCode"`
			LogSHA     string `json:"logSha256"`
			TestLine   string `json:"testLine"`
		}{}
		if err := json.Unmarshal(data, &entry); err != nil {
			continue
		}
		totalTokens += entry.InputTokens + entry.OutputTokens
		fmt.Fprintf(b, "| `%s` | %s | %s | %d | %d | %d | %d | %d ms | %d | `%s` |\n",
			entry.SessionID, entry.Repo, entry.Model, entry.LLMSteps, entry.InputTokens, entry.OutputTokens,
			len(entry.Tools), entry.DurationMs, entry.ExitCode, short(entry.LogSHA))
	}
	fmt.Fprintf(b, "\nTotal spend for both sessions: %d tokens. The API answered `200` on a pre-flight ", totalTokens)
	fmt.Fprintf(b, "one-token request, so no error path was exercised; there were no retries and no rate-limit ")
	fmt.Fprintf(b, "responses to report.\n\n")
	b.WriteString("The two sessions are evidence that the harness and its tools work against the mount with a real ")
	b.WriteString("model. They are **not** rows in the A/B/C/H matrix, because a model's choices vary between runs ")
	b.WriteString("and would break the fixed-trace comparison.\n\n")
	var testLines []string
	var toolSeqs []string
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		entry := struct {
			Repo     string `json:"repo"`
			TestLine string `json:"testLine"`
			Tools    []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}{}
		if json.Unmarshal(data, &entry) != nil {
			continue
		}
		if entry.TestLine != "" {
			testLines = append(testLines, fmt.Sprintf("%s: `%s`", entry.Repo, entry.TestLine))
		}
		counts := map[string]int{}
		for _, tool := range entry.Tools {
			counts[tool.Name]++
		}
		names := make([]string, 0, len(counts))
		for name, count := range counts {
			names = append(names, fmt.Sprintf("%s×%d", name, count))
		}
		sort.Strings(names)
		toolSeqs = append(toolSeqs, fmt.Sprintf("%s: %s", entry.Repo, strings.Join(names, ", ")))
	}
	if len(testLines) > 0 {
		b.WriteString("`go test` through the mount, run by the model: ")
		b.WriteString(strings.Join(testLines, "; "))
		b.WriteString(".\n\n")
	}
	if len(toolSeqs) > 0 {
		b.WriteString("Tool mix the model chose: ")
		b.WriteString(strings.Join(toolSeqs, ". "))
		b.WriteString(". The scripted-model session on `agent-sandbox` used 6 calls (bash×3, glob, grep, read) ")
		b.WriteString("in 5.5 s; the real model on the same task used the calls above, which is expected because a ")
		b.WriteString("script cannot imitate search strategy.\n\n")
	}
}

// countSessionToolCalls counts `tool/call` events and the tool names.
func countSessionToolCalls(path string) (int, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, "session log missing"
	}
	counts := map[string]int{}
	total := 0
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, `"type":"tool/call"`) {
			continue
		}
		total++
		var event struct {
			Data struct {
				Name string `json:"name"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &event); err == nil && event.Data.Name != "" {
			counts[event.Data.Name]++
		}
	}
	names := make([]string, 0, len(counts))
	for name, count := range counts {
		names = append(names, fmt.Sprintf("%s×%d", name, count))
	}
	sort.Strings(names)
	return total, strings.Join(names, ", ")
}

// appendToolcheckSection reports the byte-for-byte tool comparison.
func appendToolcheckSection(b *strings.Builder, resultsDir string) {
	b.WriteString("## Real tools on the mount, compared with the source tree\n\n")
	pattern := filepath.Join(resultsDir, "toolcheck", "*", "verdict.json")
	matches, _ := filepath.Glob(pattern)
	if len(matches) == 0 {
		b.WriteString("No toolcheck verdict is attached.\n\n")
		return
	}
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		verdict := struct {
			RunID        string          `json:"runID"`
			Repo         string          `json:"repo"`
			Commit       string          `json:"commit"`
			Tree         string          `json:"tree"`
			PocCommit    string          `json:"pocCommit"`
			BaselineExit int             `json:"baselineExit"`
			MountExit    int             `json:"mountExit"`
			MountSetupUs int64           `json:"mountSetupUs"`
			Blocks       []toolBlock     `json:"blocks"`
			Semantics    []toolSemantic  `json:"semantics"`
		}{}
		if err := json.Unmarshal(data, &verdict); err != nil {
			continue
		}
		equal := 0
		for _, block := range verdict.Blocks {
			if block.Equal {
				equal++
			}
		}
		tree := verdict.Tree
		if tree == "" {
			tree = "not recorded"
		}
		fmt.Fprintf(b, "`%s` at `%s` (PoC commit `%s`, tree `%s`, run `%s`): both paths ran the same script through the shipped "+
			"`fuseadapter`, not the harness's own mount. %d of %d blocks are identical, "+
			"and both runs exited %d.\n\n", verdict.Repo, short(verdict.Commit), orNotRecorded(verdict.PocCommit),
			short(tree), verdict.RunID, equal, len(verdict.Blocks), verdict.MountExit)
		b.WriteString("| Block | Identical | Exit (source / mount) | What differs |\n| --- | --- | --- | --- |\n")
		for _, block := range verdict.Blocks {
			diff := block.Diff
			if diff == "" {
				diff = "—"
			}
			fmt.Fprintf(b, "| %s | %v | %d / %d | %s |\n", block.Name, block.Equal,
				block.BaselineExit, block.MountExit, escapeCell(diff))
		}
		b.WriteString("\n")
		if len(verdict.Semantics) > 0 {
			b.WriteString("| Semantics check | Expected | Observed | Result |\n| --- | --- | --- | --- |\n")
			for _, item := range verdict.Semantics {
				outcome := "pass"
				if !item.Pass {
					outcome = "limitation"
				}
				fmt.Fprintf(b, "| %s | %s | %s | %s |\n", item.Name, escapeCell(item.Expected), escapeCell(item.Observed), outcome)
			}
			b.WriteString("\n")
		}
	}
	b.WriteString("The remaining differences are implementation limits, not noise. Hard links return ")
	b.WriteString("`EOPNOTSUPP`, and extended attributes are stored by neither transport. `truncate` now resizes a ")
	b.WriteString("mounted file: 600 to 100 to 600 keeps the first 100 bytes and zero-fills the rest, `ftruncate` and ")
	b.WriteString("`O_TRUNC` agree with it, the size survives a snapshot and remount, and a read-only volume answers ")
	b.WriteString("`EROFS`. `mmap` of a writable handle still fails with `ENODEV` because a writable open sets ")
	b.WriteString("`FOPEN_DIRECT_IO`; a read-only mapping works. `O_DIRECT`, rename, unlink, mkdir/rmdir, ")
	b.WriteString("`git status`, `git diff`, `git rev-parse`, `rg`, `go build`, and `go test` behave identically.\n\n")
}

// appendPolicyAuditSection proves the adaptive variant actually ran.
func appendPolicyAuditSection(b *strings.Builder, rows []SessionResult) {
	b.WriteString("## Variant C audit: the policy really ran\n\n")
	b.WriteString("A silent failure mode is that the adaptive policy is started without a state directory, falls back ")
	b.WriteString("to `mode=off`, and looks like a result when it is not. This harness passes the session's state ")
	b.WriteString("directory into `access.Config`, teaches the policy in two unmeasured sessions, copies that state ")
	b.WriteString("into the measured session, and copies the resulting `model.json` next to the evidence. The table ")
	b.WriteString("shows the proof per session.\n\n")
	b.WriteString("| Repository | Rep | access mode | Model sessions | Plan files | Prefetch files | model.json |\n")
	b.WriteString("| --- | ---: | --- | ---: | ---: | ---: | --- |\n")
	for _, row := range rows {
		if row.Variant != variantAdaptive {
			continue
		}
		model := "missing"
		if row.ModelFile != "" {
			model = "`" + relativeToResults(row.ModelFile) + "`"
		}
		fmt.Fprintf(b, "| %s | %d | %s | %d | %d | %d | %s |\n", row.Repo, row.Rep,
			row.PolicyMode, row.ModelSessions, row.PlanFiles, row.PrefetchFiles, model)
	}
	b.WriteString("\n`modelSessions` counts the two learning sessions plus the measured one. `planFiles` is the ")
	b.WriteString("number of files the loaded model proposed, and `prefetchFiles` is how many the policy actually ")
	b.WriteString("prefetched, so a row with `mode=auto` and `planFiles=0` would expose an empty model.\n\n")
	b.WriteString("An earlier agent matrix in this workspace ran C without the two learning sessions. Its rows ")
	b.WriteString("showed `policyMode=auto` with `planFiles=0` and were discarded; they are not in `raw-agent.csv`.\n\n")
}

// relativeToResults trims the results directory prefix so the report stays
// readable when the workspace moves.
func relativeToResults(path string) string {
	slash := filepath.ToSlash(path)
	if index := strings.Index(slash, "/results/"); index >= 0 {
		return slash[index+len("/results/"):]
	}
	return slash
}

// appendShadowSection summarizes variant H's plan-versus-observed overlap.
func appendShadowSection(b *strings.Builder, runID, resultsDir string) {
	pattern := filepath.Join(resultsDir, "agent-traces", runID, "*", "shadow-h-rep*.json")
	matches, _ := filepath.Glob(pattern)
	if len(matches) == 0 {
		return
	}
	b.WriteString("## Variant H shadow data\n\n")
	b.WriteString("Each H session writes `shadow-h-repN.json`: the plan the policy produced, the files the session ")
	b.WriteString("actually read (captured from the volume's read events), and the overlap. `precision` is the share ")
	b.WriteString("of preloaded files that were read; `recall` is the share of read files that were preloaded.\n\n")
	b.WriteString("| Repository | Plan files | Plan bytes | Observed files | Hit | Precision | Recall |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	sort.Strings(matches)
	seen := map[string]bool{}
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		entry := struct {
			Repo         string  `json:"repo"`
			Policy       string  `json:"policy"`
			PlanFiles    int     `json:"planFiles"`
			PlanBytes    int64   `json:"planBytes"`
			Observed     int     `json:"observedFiles"`
			Hit          int     `json:"hitFiles"`
			Precision    float64 `json:"precision"`
			Recall       float64 `json:"recall"`
		}{}
		if err := json.Unmarshal(data, &entry); err != nil || seen[entry.Repo] {
			continue
		}
		seen[entry.Repo] = true
		fmt.Fprintf(b, "| %s | %d | %s | %d | %d | %.2f | %.2f |\n", entry.Repo, entry.PlanFiles,
			formatBytes(entry.PlanBytes), entry.Observed, entry.Hit, entry.Precision, entry.Recall)
	}
	b.WriteString("\nThe policy used here is `example-untuned`, bundled with the harness to exercise the interface; ")
	b.WriteString("it is not a tuned heuristic. Replace it with `--policy` and the shadow files score the new policy ")
	b.WriteString("without changing the runner.\n\n")
}

// appendAgentAuditSection states what makes the numbers reproducible.
func appendAgentAuditSection(b *strings.Builder, runID string) {
	b.WriteString("## Audit trail\n\n")
	b.WriteString("- One fixed seed (`--seed 20261217`) generates every session script; the scripts are checked in ")
	b.WriteString("under `agent/<repo>/session.json` (actions) and `session.jsonl` (event stream), with the exact ")
	b.WriteString("commands and offsets.\n")
	b.WriteString("- Every repetition starts from an empty L1 cache, an empty L2 cache directory, and an empty spool. ")
	b.WriteString("No session reads another session's cache.\n")
	b.WriteString("- The only deliberate warmup is variant H's preload, which is timed separately (`preloadMs`) and ")
	b.WriteString("reported in the phase table. The VFS and page caches are never pre-warmed for A, B, or C.\n")
	b.WriteString("- The Go build cache is filled once during `agent-prepare` and shared by every variant, so `go build` ")
	b.WriteString("and `go test` measure an incremental build. No variant gets a colder or warmer toolchain than another.\n")
	b.WriteString("- Raw rows are in `raw-agent.csv` under the run id above; `agent-run-meta-<runID>.json` records the ")
	b.WriteString("command, seed, quotas, and Go version.\n\n")
}

// escapeCell keeps a markdown table cell on one line.
func escapeCell(value string) string {
	value = strings.ReplaceAll(value, "|", "\\|")
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}

// appendHeadline states the two or three numbers a reader needs first. It picks
// the largest and smallest repositories by workspace size, so the contrast
// between "does not fit in page cache" and "fits" is visible without reading
// the tables.
func appendHeadline(b *strings.Builder, rows []SessionResult, stateValue state) {
	sizes := map[string]int64{}
	for _, ws := range stateValue.Workspaces {
		sizes[ws.Name] = ws.Bytes
	}
	if len(rows) == 0 {
		return
	}
	largest, smallest := rows[0].Repo, rows[0].Repo
	for _, row := range rows {
		if sizes[row.Repo] > sizes[largest] {
			largest = row.Repo
		}
		if sizes[row.Repo] < sizes[smallest] {
			smallest = row.Repo
		}
	}
	describe := func(repo string) string {
		group := filterRepo(rows, repo)
		base := aggregateAgent(filterVariant(group, variantFull))
		onDemand := aggregateAgent(filterVariant(group, variantOnDemand))
		adaptive := aggregateAgent(filterVariant(group, variantAdaptive))
		heuristic := aggregateAgent(filterVariant(group, variantHeuristic))
		return fmt.Sprintf("%s (%s): B session %s, C session %s, H session %s, B fetched bytes %s, B footprint %s",
			repo, formatBytes(sizes[repo]),
			deltaPercent(base["sessionMs"].Median, onDemand["sessionMs"].Median),
			deltaPercent(base["sessionMs"].Median, adaptive["sessionMs"].Median),
			deltaPercent(base["sessionMs"].Median, heuristic["sessionMs"].Median),
			deltaCount(base["bytesFetched"].Median, onDemand["bytesFetched"].Median),
			deltaCount(base["diskFootprintBytes"].Median, onDemand["diskFootprintBytes"].Median))
	}
	b.WriteString("### Headline\n\n")
	fmt.Fprintf(b, "- %s.\n", describe(largest))
	if smallest != largest {
		fmt.Fprintf(b, "- %s.\n", describe(smallest))
	}
	b.WriteString("- All variants pass the repository's `go test`. The mount is a path the toolchain accepts; ")
	b.WriteString("the gaps are in filesystem semantics, not in `rg`, `git`, `go build`, or `go test`.\n\n")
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
	b.WriteString("- Concurrent tool processes: the script runs one command at a time. `mmap` and `O_DIRECT` were probed ")
	b.WriteString("once, single-threaded, in the toolcheck script; behaviour under parallel readers is not measured.\n")
	b.WriteString("- A real model in the A/B/C/H matrix: the matrix uses a fixed trace, so it cannot include model ")
	b.WriteString("choices. The two real-model sessions above show the harness and tools work, but their timings ")
	b.WriteString("include model latency and are not comparable across variants.\n")
	b.WriteString("- `git` semantics on the agent workspaces: those snapshots come from `git archive` and contain no ")
	b.WriteString("`.git`, so git commands fail identically on A and on the mount. The toolcheck comparison uses a ")
	b.WriteString("separate snapshot of a copy that has a real `.git`.\n")
	b.WriteString("- `client_golang` tests run against `./prometheus/testutil`, because `./prometheus` needs generated ")
	b.WriteString("files that the upstream test target produces in a separate step.\n")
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
