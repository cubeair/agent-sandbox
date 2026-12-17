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
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// rawColumns is the raw CSV schema. Every measured session is one row, so a
// reader can recompute every statistic in the report.
var rawColumns = []string{
	"runID", "repo", "commit", "snapshotID", "variant", "mode", "class", "rep", "session",
	"ops", "reads", "writes", "hits", "hitRatio", "bytesRequested", "bytesFetched",
	"firstReadUs", "mountSetupUs", "firstReadAfterMountUs", "sessionMs", "foldMs", "restoreMs", "taskMs", "restoreBytes",
	"diskPeakBytes", "cacheBytes", "spoolBytes", "journalBytes", "journalSource", "diskFootprintBytes",
	"prefetchFiles", "prefetchBytes", "prefetchWasted", "prefetchDropped", "planFiles", "modelSessions", "dirLoads",
	"fetchedObjects", "l1Hits", "l2Hits", "cacheMisses",
	"readP50Us", "readP90Us", "readP99Us", "readMaxUs",
	"readErrors", "mismatches", "taskResult", "taskDetail", "notes",
}

// appendRaw appends one session to the raw CSV, writing the header when the
// file is new.
func appendRaw(path string, r SessionResult) error {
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
		if err := writer.Write(rawColumns); err != nil {
			return err
		}
	}
	row := []string{
		r.RunID, r.Repo, r.Commit, r.SnapshotID, r.Variant, r.Mode, r.Class,
		strconv.Itoa(r.Rep), strconv.Itoa(r.Session),
		i64(r.Ops), i64(r.Reads), i64(r.Writes), i64(r.Hits), f64(r.HitRatio), i64(r.BytesRequested), i64(r.BytesFetched),
		i64(r.FirstReadUs), i64(r.MountSetupUs), i64(r.FirstReadAfterMountUs), i64(r.SessionMs), i64(r.FoldMs), i64(r.RestoreMs), i64(r.TaskMs), i64(r.RestoreBytes),
		i64(r.DiskPeakBytes), i64(r.CacheBytes), i64(r.SpoolBytes),
		i64(r.JournalBytes), r.JournalSource, i64(r.DiskFootprintBytes),
		i64(r.PrefetchFiles), i64(r.PrefetchBytes), i64(r.PrefetchWasted), i64(r.PrefetchDropped), strconv.Itoa(r.PlanFiles), strconv.Itoa(r.ModelSessions), i64(r.DirLoads),
		i64(r.FetchedObjects), i64(r.L1Hits), i64(r.L2Hits), i64(r.CacheMisses),
		i64(r.ReadP50Us), i64(r.ReadP90Us), i64(r.ReadP99Us), i64(r.ReadMaxUs),
		i64(r.ReadErrors), i64(r.Mismatches), r.TaskResult, csvEscape(r.TaskDetail), csvEscape(r.Notes),
	}
	if err := writer.Write(row); err != nil {
		return err
	}
	writer.Flush()
	return writer.Error()
}

// readRaw loads the sessions of one run.
func readRaw(path string) ([]SessionResult, error) {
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
			RunID: field(record, index, "runID"), Repo: field(record, index, "repo"), Commit: field(record, index, "commit"),
			SnapshotID: field(record, index, "snapshotID"), Variant: field(record, index, "variant"), Mode: field(record, index, "mode"),
			Class: field(record, index, "class"), Rep: atoi(field(record, index, "rep")), Session: atoi(field(record, index, "session")),
			Ops: i64v(field(record, index, "ops")), Reads: i64v(field(record, index, "reads")), Writes: i64v(field(record, index, "writes")),
			Hits: i64v(field(record, index, "hits")), HitRatio: f64v(field(record, index, "hitRatio")),
			BytesRequested: i64v(field(record, index, "bytesRequested")), BytesFetched: i64v(field(record, index, "bytesFetched")),
			FirstReadUs: i64v(field(record, index, "firstReadUs")), MountSetupUs: i64v(field(record, index, "mountSetupUs")),
			FirstReadAfterMountUs: i64v(field(record, index, "firstReadAfterMountUs")),
			SessionMs:             i64v(field(record, index, "sessionMs")), FoldMs: i64v(field(record, index, "foldMs")),
			RestoreMs: i64v(field(record, index, "restoreMs")),
			TaskMs:        i64v(field(record, index, "taskMs")),
			RestoreBytes:  i64v(field(record, index, "restoreBytes")),
			DiskPeakBytes: i64v(field(record, index, "diskPeakBytes")), CacheBytes: i64v(field(record, index, "cacheBytes")),
			SpoolBytes: i64v(field(record, index, "spoolBytes")),
			JournalBytes: i64v(field(record, index, "journalBytes")), JournalSource: field(record, index, "journalSource"),
			DiskFootprintBytes: i64v(field(record, index, "diskFootprintBytes")),
			PrefetchFiles: i64v(field(record, index, "prefetchFiles")), PrefetchBytes: i64v(field(record, index, "prefetchBytes")),
			PrefetchWasted: i64v(field(record, index, "prefetchWasted")), PrefetchDropped: i64v(field(record, index, "prefetchDropped")),
			PlanFiles: atoi(field(record, index, "planFiles")), ModelSessions: atoi(field(record, index, "modelSessions")),
			DirLoads: i64v(field(record, index, "dirLoads")),
			FetchedObjects: i64v(field(record, index, "fetchedObjects")), L1Hits: i64v(field(record, index, "l1Hits")),
			L2Hits: i64v(field(record, index, "l2Hits")), CacheMisses: i64v(field(record, index, "cacheMisses")),
			ReadP50Us: i64v(field(record, index, "readP50Us")), ReadP90Us: i64v(field(record, index, "readP90Us")),
			ReadP99Us: i64v(field(record, index, "readP99Us")), ReadMaxUs: i64v(field(record, index, "readMaxUs")),
			ReadErrors: i64v(field(record, index, "readErrors")), Mismatches: i64v(field(record, index, "mismatches")),
			TaskResult: field(record, index, "taskResult"), TaskDetail: field(record, index, "taskDetail"), Notes: field(record, index, "notes"),
		}
		out = append(out, row)
	}
	return out, nil
}

// groupSessions buckets sessions by repo, mode, variant, and class.
func groupSessions(rows []SessionResult) map[string][]SessionResult {
	groups := make(map[string][]SessionResult)
	for _, row := range rows {
		key := strings.Join([]string{row.Repo, row.Mode, row.Variant, row.Class}, "|")
		groups[key] = append(groups[key], row)
	}
	return groups
}

// aggregateGroup summarizes the repeated sessions of one group.
func aggregateGroup(rows []SessionResult) aggregate {
	agg := aggregate{N: len(rows), Stats: make(map[string]stat)}
	if len(rows) == 0 {
		return agg
	}
	pick := func(f func(SessionResult) float64) []float64 {
		values := make([]float64, 0, len(rows))
		for _, row := range rows {
			values = append(values, f(row))
		}
		return values
	}
	agg.Stats["firstReadUs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.FirstReadUs) }))
	agg.Stats["mountSetupUs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.MountSetupUs) }))
	agg.Stats["sessionMs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.SessionMs) }))
	agg.Stats["bytesFetched"] = summarize(pick(func(r SessionResult) float64 { return float64(r.BytesFetched) }))
	agg.Stats["diskPeakBytes"] = summarize(pick(func(r SessionResult) float64 { return float64(r.DiskPeakBytes) }))
	agg.Stats["journalBytes"] = summarize(pick(func(r SessionResult) float64 { return float64(r.JournalBytes) }))
	agg.Stats["diskFootprintBytes"] = summarize(pick(func(r SessionResult) float64 { return float64(r.DiskFootprintBytes) }))
	agg.Stats["hitRatio"] = summarize(pick(func(r SessionResult) float64 { return r.HitRatio }))
	agg.Stats["readP50Us"] = summarize(pick(func(r SessionResult) float64 { return float64(r.ReadP50Us) }))
	agg.Stats["readP90Us"] = summarize(pick(func(r SessionResult) float64 { return float64(r.ReadP90Us) }))
	agg.Stats["taskMs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.TaskMs) }))
	agg.Stats["foldMs"] = summarize(pick(func(r SessionResult) float64 { return float64(r.FoldMs) }))
	agg.Stats["planFiles"] = summarize(pick(func(r SessionResult) float64 { return float64(r.PlanFiles) }))
	agg.Stats["dirLoads"] = summarize(pick(func(r SessionResult) float64 { return float64(r.DirLoads) }))
	agg.Stats["readErrors"] = summarize(pick(func(r SessionResult) float64 { return float64(r.ReadErrors) }))
	agg.Stats["mismatches"] = summarize(pick(func(r SessionResult) float64 { return float64(r.Mismatches) }))
	return agg
}

// sortedGroups returns group keys in a stable order.
func sortedGroups(groups map[string][]SessionResult) []string {
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// field returns a CSV field or an empty string.
func field(record []string, index map[string]int, name string) string {
	at, ok := index[name]
	if !ok || at >= len(record) {
		return ""
	}
	return record[at]
}

// i64 renders an int64.
func i64(v int64) string { return strconv.FormatInt(v, 10) }

// f64 renders a float with four decimals.
func f64(v float64) string { return strconv.FormatFloat(v, 'f', 4, 64) }

// i64v parses an int64 field.
func i64v(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

// f64v parses a float field.
func f64v(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// atoi parses an int field.
func atoi(s string) int {
	v, _ := strconv.Atoi(s)
	return v
}

// writeText writes a text deliverable.
func writeText(path, content string) error {
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// fmtMs renders milliseconds for the report.
func fmtMs(v float64) string {
	if v == 0 {
		return "0"
	}
	if v < 10 {
		return fmt.Sprintf("%.1f", v)
	}
	return fmt.Sprintf("%.0f", v)
}

// fmtUs renders microseconds for the report.
func fmtUs(v float64) string {
	if v < 1000 {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.0f", v)
}
