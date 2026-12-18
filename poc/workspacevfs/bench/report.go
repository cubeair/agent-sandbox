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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Stat summarizes one metric across repetitions.
type Stat struct {
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	N      int     `json:"n"`
}

// Row is one variant, trace, and session across repetitions.
type Row struct {
	Variant        string  `json:"variant"`
	Trace          string  `json:"trace"`
	Session        int     `json:"session"`
	Reps           int     `json:"reps"`
	FirstReadUs    Stat    `json:"firstReadUs"`
	SessionMs      Stat    `json:"sessionMs"`
	StartMs        Stat    `json:"startMs"`
	HotBytes       Stat    `json:"hotBytes"`
	DirLoads       Stat    `json:"dirLoads"`
	BytesFetched   Stat    `json:"bytesFetched"`
	DiskPeakBytes  Stat    `json:"diskPeakBytes"`
	HitRatio       Stat    `json:"hitRatio"`
	PrefetchBytes  Stat    `json:"prefetchBytes"`
	PrefetchWasted Stat    `json:"prefetchWasted"`
	ReadErrors     float64 `json:"readErrors"`

	// AutoModes lists the paths the auto variant picked across repetitions.
	AutoModes     string `json:"autoModes,omitempty"`
	AutoFallbacks int    `json:"autoFallbacks,omitempty"`

	// Bundle counts what the metadata loader requested when it was enabled.
	BundleBatches Stat `json:"bundleBatches"`
	BundleObjects Stat `json:"bundleObjects"`
	BundleBytes   Stat `json:"bundleBytes"`
}

// Meta records how a run was produced. It is written next to the numbers so a
// reader can tell what machine and what command they came from.
type Meta struct {
	StartedAt   time.Time         `json:"startedAt"`
	Scale       float64           `json:"scale"`
	Repeats     int               `json:"repeats"`
	Workload    WorkloadInfo      `json:"workload"`
	Build       vfs.BuildResult   `json:"build"`
	SnapshotID  string            `json:"snapshotID"`
	Traces      []TraceInfo       `json:"traces"`
	Environment map[string]string `json:"environment"`
	Commands    []string          `json:"commands"`
	Notes       []string          `json:"notes"`

	// PocCommit and PocTree identify the source revision the numbers came from.
	// A report that cannot be traced to a tree is not evidence.
	PocCommit string `json:"pocCommit"`
	PocTree   string `json:"pocTree"`

	// L1Bytes is the in-process cache quota the run was given. It is here so the
	// report can check the sizing rule L1 ≥ hot-set p50.
	L1Bytes int64 `json:"l1Bytes"`
}

// Report is the machine readable result file.
type Report struct {
	Meta     Meta            `json:"meta"`
	Rows     []Row           `json:"rows"`
	Sessions []SessionResult `json:"sessions"`
}

// Summarize groups sessions by variant, trace, and session number and computes
// the median and range of each metric.
func Summarize(results []SessionResult) []Row {
	type key struct {
		variant string
		trace   string
		session int
	}
	groups := make(map[key][]SessionResult)
	var order []key
	for _, result := range results {
		if result.Invalid {
			// A group whose first session started with a warm cache or spool is
			// reported as invalid instead of being summarized.
			continue
		}
		k := key{string(result.Variant), result.TraceKind, result.Session}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], result)
	}
	slices.SortFunc(order, func(a, b key) int {
		if order := strings.Compare(a.variant, b.variant); order != 0 {
			return order
		}
		if order := strings.Compare(a.trace, b.trace); order != 0 {
			return order
		}
		return a.session - b.session
	})
	rows := make([]Row, 0, len(order))
	for _, k := range order {
		sessions := groups[k]
		row := Row{Variant: k.variant, Trace: k.trace, Session: k.session, Reps: len(sessions)}
		firstRead := make([]float64, 0, len(sessions))
		sessionMs := make([]float64, 0, len(sessions))
		startMs := make([]float64, 0, len(sessions))
		hotBytes := make([]float64, 0, len(sessions))
		dirLoads := make([]float64, 0, len(sessions))
		fetched := make([]float64, 0, len(sessions))
		disk := make([]float64, 0, len(sessions))
		hits := make([]float64, 0, len(sessions))
		prefetch := make([]float64, 0, len(sessions))
		wasted := make([]float64, 0, len(sessions))
		autoModes := make(map[string]struct{})
		autoFallbacks := 0
		bundleBatches := make([]float64, 0, len(sessions))
		bundleObjects := make([]float64, 0, len(sessions))
		bundleBytes := make([]float64, 0, len(sessions))
		for _, session := range sessions {
			firstRead = append(firstRead, float64(session.Metrics.FirstReadUs))
			sessionMs = append(sessionMs, float64(session.Metrics.SessionMs))
			startMs = append(startMs, float64(session.StartMs))
			hotBytes = append(hotBytes, float64(session.Metrics.HotBytes))
			dirLoads = append(dirLoads, float64(session.DirLoads))
			fetched = append(fetched, float64(session.Metrics.BytesFetched))
			disk = append(disk, float64(session.DiskPeakBytes))
			hits = append(hits, session.Metrics.HitRatio)
			prefetch = append(prefetch, float64(session.Metrics.PrefetchBytes))
			wasted = append(wasted, float64(session.Metrics.PrefetchWasted))
			row.ReadErrors += float64(session.ReadErrors)
			bundleBatches = append(bundleBatches, float64(session.Bundle.Batches))
			bundleObjects = append(bundleObjects, float64(session.Bundle.Objects))
			bundleBytes = append(bundleBytes, float64(session.Bundle.Bytes))
			if session.Auto != nil {
				decision := session.Auto.Decision
				mode := string(decision.Mode)
				if decision.Target != decision.Mode {
					mode += "->" + string(decision.Target)
				}
				autoModes[mode] = struct{}{}
			}
			if session.Prewarm != nil {
				mode := "W"
				if !session.Prewarm.Allowed {
					mode = "W->B"
				}
				autoModes[mode] = struct{}{}
				if session.Prewarm.Warm.Fallback != "" {
					autoFallbacks++
				}
			}
		}
		if len(autoModes) > 0 {
			modes := make([]string, 0, len(autoModes))
			for mode := range autoModes {
				modes = append(modes, mode)
			}
			slices.Sort(modes)
			row.AutoModes = strings.Join(modes, ",")
			row.AutoFallbacks = autoFallbacks
		}
		row.FirstReadUs = statOf(firstRead)
		row.SessionMs = statOf(sessionMs)
		row.StartMs = statOf(startMs)
		row.HotBytes = statOf(hotBytes)
		row.DirLoads = statOf(dirLoads)
		row.BytesFetched = statOf(fetched)
		row.DiskPeakBytes = statOf(disk)
		row.HitRatio = statOf(hits)
		row.PrefetchBytes = statOf(prefetch)
		row.PrefetchWasted = statOf(wasted)
		row.BundleBatches = statOf(bundleBatches)
		row.BundleObjects = statOf(bundleObjects)
		row.BundleBytes = statOf(bundleBytes)
		rows = append(rows, row)
	}
	return rows
}

// statOf returns the median, minimum, and maximum. The median of an even count
// is the lower middle value, so every reported number is a measured one.
func statOf(values []float64) Stat {
	if len(values) == 0 {
		return Stat{}
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	slices.Sort(sorted)
	return Stat{
		Median: sorted[len(sorted)/2],
		Min:    sorted[0],
		Max:    sorted[len(sorted)-1],
		N:      len(sorted),
	}
}

// WriteReport writes results.json, sessions.csv, and report.md below dir.
func WriteReport(dir string, meta Meta, results []SessionResult, rows []Row) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	report := Report{Meta: meta, Rows: rows, Sessions: results}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "results.json"), append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := writeSessionsCSV(filepath.Join(dir, "sessions.csv"), meta, results); err != nil {
		return err
	}
	markdown := RenderMarkdown(meta, rows) + renderIsolation(results)
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(markdown), 0o644)
}

// renderIsolation prints where every session read and wrote, and the size of
// those directories before the session started. A non-zero size on the first
// session of an arm invalidates the arm: it means a previous run or a warm-up
// left state behind, and the measurement is not cold.
func renderIsolation(results []SessionResult) string {
	var builder strings.Builder
	builder.WriteString("\n## Isolation\n\n")
	builder.WriteString("Each arm writes to its own cache and spool directory. The first session of\n")
	builder.WriteString("an arm must see both directories empty and zero L1/L2 hits; otherwise the\n")
	builder.WriteString("whole arm is marked invalid and left out of the summary. Later sessions of\n")
	builder.WriteString("the same arm may reuse the cache, because T3 measures reuse on purpose.\n\n")
	builder.WriteString("| variant | trace | rep | session | cache dir | spool dir | cache bytes at start | spool bytes at start | status |\n")
	builder.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, result := range results {
		status := "valid"
		if result.Invalid {
			status = "INVALID: " + result.IsolationNote
		}
		fmt.Fprintf(&builder, "| %s | %s | %d | %d | %s | %s | %d | %d | %s |\n",
			result.Variant, result.TraceKind, result.Rep, result.Session,
			result.CacheDir, result.SpoolDir, result.CacheStartBytes, result.SpoolStartBytes, status)
	}
	return builder.String()
}

// writeSessionsCSV writes the raw per-session numbers. Every row repeats the
// commit and tree it was measured on, so a file copied out of its directory
// still says which code produced it.
func writeSessionsCSV(path string, meta Meta, results []SessionResult) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := fmt.Fprintln(file, "pocCommit,pocTree,variant,workload,trace,session,rep,firstReadUs,startMs,sessionMs,hotBytes,dirLoads,bytesRequested,bytesFetched,diskPeakBytes,hitRatio,prefetchBytes,prefetchWasted,prefetchFailed,modelSessions,restoreMs,readErrors,autoMode,autoReason,autoTarget,autoRatio,autoKnown,warmAttempted,warmFiles,warmBytes,warmMs,warmComplete,warmFallback,bundleBatches,bundleObjects,bundleBytes"); err != nil {
		return err
	}
	for _, result := range results {
		var mode, reason, target, fallback string
		var ratio float64
		var known bool
		var warm WarmResult
		if result.Auto != nil {
			mode = string(result.Auto.Decision.Mode)
			reason = result.Auto.Decision.Reason
			target = string(result.Auto.Decision.Target)
			ratio = result.Auto.Decision.Ratio
			known = result.Auto.Decision.RatioKnown
		}
		if result.Prewarm != nil {
			warm = result.Prewarm.Warm
			fallback = warm.Fallback
		}
		if _, err := fmt.Fprintf(file, "%s,%s,%s,%s,%s,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%.4f,%d,%d,%d,%d,%d,%d,%s,%s,%s,%.4f,%t,%t,%d,%d,%d,%t,%s,%d,%d,%d\n",
			meta.PocCommit, meta.PocTree,
			result.Variant, result.Workload, result.TraceKind, result.Session, result.Rep,
			result.Metrics.FirstReadUs, result.StartMs, result.Metrics.SessionMs, result.Metrics.HotBytes,
			result.DirLoads, result.Metrics.BytesRequested,
			result.Metrics.BytesFetched, result.DiskPeakBytes, result.Metrics.HitRatio,
			result.Metrics.PrefetchBytes, result.Metrics.PrefetchWasted, result.Metrics.PrefetchFailed,
			result.Metrics.ModelSessions, result.RestoreMs, result.ReadErrors,
			mode, csvText(reason), target, ratio, known,
			warm.Attempted, warm.Files, warm.Bytes, warm.Ms, warm.Complete, csvText(fallback),
			result.Bundle.Batches, result.Bundle.Objects, result.Bundle.Bytes); err != nil {
			return err
		}
	}
	return nil
}

// csvText keeps a free-form field on one CSV cell without pulling in a writer
// that would quote every other column differently.
func csvText(value string) string {
	value = strings.ReplaceAll(value, ",", ";")
	value = strings.ReplaceAll(value, "\n", " ")
	return strings.ReplaceAll(value, "\r", " ")
}

// RenderMarkdown renders the summary tables.
func RenderMarkdown(meta Meta, rows []Row) string {
	var builder strings.Builder
	builder.WriteString("# Workspace VFS benchmark\n\n")
	fmt.Fprintf(&builder, "Started: %s\n\n", meta.StartedAt.Format(time.RFC3339))
	if meta.PocCommit != "" || meta.PocTree != "" {
		fmt.Fprintf(&builder, "Source: commit `%s`, tree `%s`.\n\n", meta.PocCommit, meta.PocTree)
	}
	fmt.Fprintf(&builder, "Workload %s: %d files, %d directories, %d bytes (scale %.2f, %d repetitions)\n\n",
		meta.Workload.Spec.Name, len(meta.Workload.Files), meta.Workload.Dirs, meta.Workload.Bytes, meta.Scale, meta.Repeats)
	fmt.Fprintf(&builder, "Snapshot `%s`: built in %d ms, %d new objects, %d new bytes, %d reused objects, %d metadata bytes.\n\n",
		meta.SnapshotID, meta.Build.Duration.Milliseconds(), meta.Build.NewObjects, meta.Build.NewBytes, meta.Build.ReusedObjects, meta.Build.MetaBytes)
	if len(meta.Traces) > 0 {
		builder.WriteString("| trace | session | ops | files | bytes | overlap with previous |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, trace := range meta.Traces {
			fmt.Fprintf(&builder, "| %s | %d | %d | %d | %d | %.2f |\n", trace.Kind, trace.Session, trace.Ops, trace.Files, trace.Bytes, trace.Overlap)
		}
		builder.WriteString("\n")
	}
	builder.WriteString("| variant | trace | session | reps | first read µs (median [min, max]) | start ms | session ms | hot bytes | dir loads | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted | auto | bundle objects |\n")
	builder.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, row := range rows {
		auto := "-"
		if row.AutoModes != "" {
			auto = row.AutoModes
			if row.AutoFallbacks > 0 {
				auto = fmt.Sprintf("%s (%d fallback)", auto, row.AutoFallbacks)
			}
		}
		bundle := "-"
		if row.BundleObjects.Median > 0 {
			bundle = formatStat(row.BundleObjects)
		}
		fmt.Fprintf(&builder, "| %s | %s | %d | %d | %s | %s | %s | %s | %s | %s | %s | %.3f | %s | %s | %s | %s |\n",
			row.Variant, row.Trace, row.Session, row.Reps,
			formatStat(row.FirstReadUs), formatStat(row.StartMs), formatStat(row.SessionMs), formatStat(row.HotBytes),
			formatStat(row.DirLoads), formatStat(row.BytesFetched),
			formatStat(row.DiskPeakBytes), row.HitRatio.Median, formatStat(row.PrefetchBytes), formatStat(row.PrefetchWasted), auto, bundle)
	}
	builder.WriteString("\n")
	builder.WriteString("Medians are over the repetitions; the bracket holds [min, max]. ")
	builder.WriteString("Bytes fetched counts bytes that came from the snapshot store after cache deduplication; ")
	builder.WriteString("a full restore fetches the whole snapshot once. Start ms is the policy start-up ")
	builder.WriteString("(candidate lookups, plan, retention), not the whole session.\n\n")
	builder.WriteString(renderCacheSizing(meta, rows))
	if len(meta.Environment) > 0 {
		builder.WriteString("## Environment\n\n")
		keys := make([]string, 0, len(meta.Environment))
		for key := range meta.Environment {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			fmt.Fprintf(&builder, "- %s: %s\n", key, meta.Environment[key])
		}
		builder.WriteString("\n")
	}
	if len(meta.Commands) > 0 {
		builder.WriteString("## Commands\n\n```text\n")
		for _, command := range meta.Commands {
			builder.WriteString(command)
			builder.WriteString("\n")
		}
		builder.WriteString("```\n\n")
	}
	if len(meta.Notes) > 0 {
		builder.WriteString("## Notes\n\n")
		for _, note := range meta.Notes {
			fmt.Fprintf(&builder, "- %s\n", note)
		}
	}
	return builder.String()
}

// formatStat renders one statistic as "median [min, max]".
func formatStat(stat Stat) string {
	if stat.N == 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f [%.0f, %.0f]", stat.Median, stat.Min, stat.Max)
}

// HotSetP50 is the median hot-set size over the rows whose variant runs the
// policy, C and H. A and B never load a model, so their zero would drag the
// median down and hide a hot set that does not fit L1.
func HotSetP50(rows []Row) (float64, bool) {
	hot := make([]float64, 0, len(rows))
	for _, row := range rows {
		if row.Variant != string(VariantAdaptive) && row.Variant != string(VariantColdstart) {
			continue
		}
		if row.HotBytes.N > 0 {
			hot = append(hot, row.HotBytes.Median)
		}
	}
	if len(hot) == 0 {
		return 0, false
	}
	return statOf(hot).Median, true
}

// renderCacheSizing reports the run against the cache sizing rule: the
// in-process cache has to hold the median hot set. A hot set that does not fit
// L1 is served from L2 on every session, so retention and prefetch numbers from
// such a run describe a cache the hot set overflows.
func renderCacheSizing(meta Meta, rows []Row) string {
	p50, ok := HotSetP50(rows)
	if !ok {
		return ""
	}
	var builder strings.Builder
	builder.WriteString("## Cache sizing\n\n")
	fmt.Fprintf(&builder, "L1 (in-process) = %d bytes; hot-set p50 = %.0f bytes.\n\n", meta.L1Bytes, p50)
	switch {
	case meta.L1Bytes <= 0:
		builder.WriteString("The rule L1 ≥ hot-set p50 could not be checked: the run did not record its L1 quota.\n\n")
	case float64(meta.L1Bytes) >= p50:
		builder.WriteString("The rule L1 ≥ hot-set p50 holds.\n\n")
	default:
		fmt.Fprintf(&builder, "The rule L1 ≥ hot-set p50 FAILS: L1 is %d bytes short, so the hot set is served from L2.\n\n",
			int64(p50)-meta.L1Bytes)
	}
	return builder.String()
}
