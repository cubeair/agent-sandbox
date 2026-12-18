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
//     It is only reported when the prefetch strategy is on: cold-start traffic
//     has its own Cold* fields.
//   - GateBlocked names the prefetch gates that stopped the plan; GateNotes
//     names the gates that passed only because their evidence does not exist
//     yet.
//   - The Cold* fields are the cold-start heuristic's plan and its settlement.
//     In shadow mode nothing is fetched, so they measure the decision, not the
//     traffic.
type Metrics struct {
	SessionID       string  `json:"sessionID"`
	WorkspaceID     string  `json:"workspaceID"`
	SnapshotID      string  `json:"snapshotID"`
	Mode            string  `json:"mode"`
	Policy          string  `json:"policy"`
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
	ModelStatDrop   bool    `json:"modelStatDropped"`
	ModelFeatReset  bool    `json:"modelFeatureReset"`
	HotBytes        int64   `json:"hotBytes"`
	PlanFiles       int     `json:"planFiles"`
	PlanBytes       int64   `json:"planBytes"`
	GateBlocked     string  `json:"gateBlocked,omitempty"`
	GateNotes       string  `json:"gateNotes,omitempty"`
	RetentionFiles  int     `json:"retentionFiles"`
	RetentionBytes  int64   `json:"retentionBytes"`
	PrefetchFiles   int64   `json:"prefetchFiles"`
	PrefetchBytes   int64   `json:"prefetchBytes"`
	PrefetchWasted  int64   `json:"prefetchWasted"`
	PrefetchFailed  int64   `json:"prefetchFailed"`
	PrefetchDropped int64   `json:"prefetchDropped"`
	Coldstart       string  `json:"coldstart"`
	ColdFiles       int     `json:"coldFiles"`
	ColdBytes       int64   `json:"coldBytes"`
	ColdHitFiles    int     `json:"coldHitFiles"`
	ColdHitBytes    int64   `json:"coldHitBytes"`
	ColdWastedBytes int64   `json:"coldWastedBytes"`
	ColdTruncated   bool    `json:"coldTruncated"`
	ColdDropped     int     `json:"coldDropped"`
	ColdGate        string  `json:"coldGate,omitempty"`
	DiskPeakBytes   int64   `json:"diskPeakBytes"`
	FoldError       string  `json:"foldError,omitempty"`
	MetricsError    string  `json:"metricsError,omitempty"`
}

// String renders the session in the key=value form the sharded loader uses.
func (m Metrics) String() string {
	return fmt.Sprintf("session=%s mode=%s policy=%s snapshot=%s ops=%d reads=%d hits=%d hit_ratio=%.3f\n"+
		"bytes_requested=%d bytes_fetched=%d first_read_us=%d session_ms=%d active_ms=%d disk_peak=%d\n"+
		"prefetch_files=%d prefetch_bytes=%d prefetch_wasted=%d prefetch_failed=%d prefetch_dropped=%d model_sessions=%d\n"+
		"hot_bytes=%d plan_files=%d plan_bytes=%d gate_blocked=%q gate_notes=%q retention_files=%d retention_bytes=%d\n"+
		"coldstart=%s cold_files=%d cold_bytes=%d cold_hit_files=%d cold_hit_bytes=%d cold_wasted_bytes=%d cold_truncated=%t cold_dropped=%d cold_gate=%q\n"+
		"model_stat_dropped=%t model_feature_reset=%t",
		m.SessionID, m.Mode, m.Policy, m.SnapshotID, m.Ops, m.Reads, m.Hits, m.HitRatio,
		m.BytesRequested, m.BytesFetched, m.FirstReadUs, m.SessionMs, m.ActiveMs, m.DiskPeakBytes,
		m.PrefetchFiles, m.PrefetchBytes, m.PrefetchWasted, m.PrefetchFailed, m.PrefetchDropped, m.ModelSessions,
		m.HotBytes, m.PlanFiles, m.PlanBytes, m.GateBlocked, m.GateNotes, m.RetentionFiles, m.RetentionBytes,
		m.Coldstart, m.ColdFiles, m.ColdBytes, m.ColdHitFiles, m.ColdHitBytes, m.ColdWastedBytes, m.ColdTruncated, m.ColdDropped, m.ColdGate,
		m.ModelStatDrop, m.ModelFeatReset)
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
