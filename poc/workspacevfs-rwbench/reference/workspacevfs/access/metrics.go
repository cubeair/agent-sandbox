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

package access

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// Metrics is what one session reports.
//
// The definitions are part of the report contract:
//
//   - HitRatio is the share of successful reads that fetched nothing.
//   - BytesFetched counts bytes that came from the store after cache
//     deduplication, including prefetch.
//   - FirstReadUs is session start to the first successful read of at least one
//     byte.
//   - PrefetchWasted counts prefetched bytes of files the session never read.
type Metrics struct {
	SessionID       string  `json:"sessionID"`
	WorkspaceID     string  `json:"workspaceID"`
	SnapshotID      string  `json:"snapshotID"`
	Mode            string  `json:"mode"`
	Ops             int64   `json:"ops"`
	Reads           int64   `json:"reads"`
	Hits            int64   `json:"hits"`
	HitRatio        float64 `json:"hitRatio"`
	BytesRequested  int64   `json:"bytesRequested"`
	BytesFetched    int64   `json:"bytesFetched"`
	FirstReadUs     int64   `json:"firstReadUs"`
	SessionMs       int64   `json:"sessionMs"`
	ActiveMs        int64   `json:"activeMs"`
	RecordsDropped  int64   `json:"recordsDropped"`
	ModelSessions   int     `json:"modelSessions"`
	ModelCorrupt    bool    `json:"modelCorrupt"`
	PlanFiles       int     `json:"planFiles"`
	PlanBytes       int64   `json:"planBytes"`
	PrefetchFiles   int64   `json:"prefetchFiles"`
	PrefetchBytes   int64   `json:"prefetchBytes"`
	PrefetchWasted  int64   `json:"prefetchWasted"`
	PrefetchFailed  int64   `json:"prefetchFailed"`
	PrefetchDropped int64   `json:"prefetchDropped"`
	DiskPeakBytes   int64   `json:"diskPeakBytes"`
	FoldError       string  `json:"foldError,omitempty"`
	MetricsError    string  `json:"metricsError,omitempty"`
}

// String renders the session in the key=value form the sharded loader uses.
func (m Metrics) String() string {
	return fmt.Sprintf("session=%s mode=%s snapshot=%s ops=%d reads=%d hits=%d hit_ratio=%.3f\n"+
		"bytes_requested=%d bytes_fetched=%d first_read_us=%d session_ms=%d active_ms=%d disk_peak=%d\n"+
		"prefetch_files=%d prefetch_bytes=%d prefetch_wasted=%d prefetch_failed=%d prefetch_dropped=%d model_sessions=%d",
		m.SessionID, m.Mode, m.SnapshotID, m.Ops, m.Reads, m.Hits, m.HitRatio,
		m.BytesRequested, m.BytesFetched, m.FirstReadUs, m.SessionMs, m.ActiveMs, m.DiskPeakBytes,
		m.PrefetchFiles, m.PrefetchBytes, m.PrefetchWasted, m.PrefetchFailed, m.PrefetchDropped, m.ModelSessions)
}

// writeMetrics stores the session report next to its journal.
func writeMetrics(layout stateLayout, metrics Metrics) error {
	if err := os.MkdirAll(layout.metricsDir(), 0o755); err != nil {
		return fmt.Errorf("create metrics directory: %w", err)
	}
	data, err := json.MarshalIndent(metrics, "", "  ")
	if err != nil {
		return fmt.Errorf("encode metrics: %w", err)
	}
	return store.WriteAtomic(layout.metricsPath(metrics.SessionID), append(data, '\n'), 0o644)
}

// AppendCSV adds one metrics row to a CSV file, writing the header when the
// file is new. Benchmarks aggregate these rows.
func AppendCSV(path string, metrics Metrics) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, _ := os.ReadFile(path)
	newFile := len(data) == 0
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	if newFile {
		if _, err := fmt.Fprintln(file, "sessionID,mode,snapshotID,ops,reads,hits,hitRatio,bytesRequested,bytesFetched,firstReadUs,sessionMs,activeMs,diskPeakBytes,prefetchFiles,prefetchBytes,prefetchWasted,prefetchFailed,modelSessions"); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(file, "%s,%s,%s,%d,%d,%d,%.4f,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d\n",
		metrics.SessionID, metrics.Mode, metrics.SnapshotID, metrics.Ops, metrics.Reads, metrics.Hits,
		metrics.HitRatio, metrics.BytesRequested, metrics.BytesFetched, metrics.FirstReadUs, metrics.SessionMs,
		metrics.ActiveMs, metrics.DiskPeakBytes, metrics.PrefetchFiles, metrics.PrefetchBytes,
		metrics.PrefetchWasted, metrics.PrefetchFailed, metrics.ModelSessions)
	return err
}
