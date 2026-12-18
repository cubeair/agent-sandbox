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
	"encoding/json"
	"time"
)

// RepoSpec pins one real repository and the parts of it the traces touch.
type RepoSpec struct {
	// Name is the short name used in paths and reports.
	Name string
	// Kind is "medium" or "large"; it only drives reporting.
	Kind string
	// URL is the clone source for remote repositories.
	URL string
	// Ref is the tag or branch to resolve once. The resolved commit is
	// recorded in the workspace manifest and reused on later runs.
	Ref string
	// LocalGit, when set, extracts the commit from a local repository instead
	// of cloning. The harness uses it for agent-sandbox itself.
	LocalGit string
	// Commit is the expected commit. Empty means "resolve Ref and record it".
	Commit string
	// Symbol is the identifier the locate trace searches for.
	Symbol string
	// LocateRoot bounds the grep phase. Empty means the whole tree.
	LocateRoot string
	// FixDir holds the files the fix trace edits.
	FixDir string
	// BulkRoot is the subtree the bulk trace scans. Empty means the whole tree.
	BulkRoot string
	// BuildPkgs and TestPkgs are the task commands run after a fix trace.
	BuildPkgs []string
	TestPkgs  []string
	// Vendor tells the task runner to force -mod=vendor.
	Vendor bool
}

// WorkspaceInfo describes a prepared working tree.
type WorkspaceInfo struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	URL     string `json:"url,omitempty"`
	Ref     string `json:"ref,omitempty"`
	Commit  string `json:"commit"`
	Dir     string `json:"dir"`
	Files   int64  `json:"files"`
	Dirs    int64  `json:"dirs"`
	Symlinks int64 `json:"symlinks"`
	Bytes   int64  `json:"bytes"`
	UnchangedFiles int64 `json:"unchangedFiles"`
}

// SnapshotInfo records one snapshot build.
type SnapshotInfo struct {
	Repo       string `json:"repo"`
	Commit     string `json:"commit"`
	SnapshotID string `json:"snapshotID"`
	StoreDir   string `json:"storeDir"`
	Objects    int64  `json:"objects"`
	NewBytes   int64  `json:"newBytes"`
	BuildMs    int64  `json:"buildMs"`
	Files      int64  `json:"files"`
	Bytes      int64  `json:"bytes"`
	Rep        int    `json:"rep"`
}

// SessionResult is one measured session. One row of raw.csv.
type SessionResult struct {
	RunID      string `json:"runID"`
	Repo       string `json:"repo"`
	Commit     string `json:"commit"`
	SnapshotID string `json:"snapshotID"`
	Variant    string `json:"variant"`
	Mode       string `json:"mode"`
	Class      string `json:"class"`
	Rep        int    `json:"rep"`
	Session    int    `json:"session"`

	Ops    int64 `json:"ops"`
	Reads  int64 `json:"reads"`
	Hits   int64 `json:"hits"`
	Writes int64 `json:"writes"`

	HitRatio       float64 `json:"hitRatio"`
	BytesRequested int64   `json:"bytesRequested"`
	BytesFetched   int64   `json:"bytesFetched"`

	// FirstReadUs is session start to the first read that returned at least
	// one byte. For A it includes the whole restore.
	FirstReadUs int64 `json:"firstReadUs"`
	// MountSetupUs is parent-session start to the FUSE mount being usable. It
	// is zero for in-process sessions.
	MountSetupUs int64 `json:"mountSetupUs"`
	// FirstReadAfterMountUs is mount ready to the first effective read.
	FirstReadAfterMountUs int64 `json:"firstReadAfterMountUs"`

	SessionMs  int64 `json:"sessionMs"`
	RestoreMs  int64 `json:"restoreMs"`
	TaskMs     int64 `json:"taskMs"`
	RestoreBytes int64 `json:"restoreBytes"`
	// FoldMs is the time spent closing the access session. C folds its journal
	// into the model there, and that work happens after SessionMs is taken.
	FoldMs int64 `json:"foldMs"`
	// JournalBytes is the size of this session's access journal. B and C write
	// one; A has no observer. JournalSource says whether the number was measured
	// from the journal file or estimated from the trace.
	JournalBytes  int64  `json:"journalBytes"`
	JournalSource string `json:"journalSource"`
	// DiskFootprintBytes is what the session left on disk: the cache peak plus
	// the spool plus the journal. DiskPeakBytes alone omits the journal.
	DiskFootprintBytes int64 `json:"diskFootprintBytes"`

	DiskPeakBytes int64 `json:"diskPeakBytes"`
	CacheBytes    int64 `json:"cacheBytes"`
	SpoolBytes    int64 `json:"spoolBytes"`

	PrefetchFiles   int64 `json:"prefetchFiles"`
	PrefetchBytes   int64 `json:"prefetchBytes"`
	PrefetchWasted  int64 `json:"prefetchWasted"`
	PrefetchDropped int64 `json:"prefetchDropped"`
	PlanFiles       int   `json:"planFiles"`
	ModelSessions   int   `json:"modelSessions"`
	// DirLoads counts the tree objects the volume decoded during this session.
	// It shows how much of the directory tree an on-demand session actually
	// needed: a sparse trace touches far fewer directories than a full scan.
	DirLoads int64 `json:"dirLoads"`

	FetchedObjects int64 `json:"fetchedObjects"`
	L1Hits         int64 `json:"l1Hits"`
	L2Hits         int64 `json:"l2Hits"`
	CacheMisses    int64 `json:"cacheMisses"`

	ReadP50Us int64 `json:"readP50Us"`
	ReadP90Us int64 `json:"readP90Us"`
	ReadP99Us int64 `json:"readP99Us"`
	ReadMaxUs int64 `json:"readMaxUs"`

	ReadErrors  int64 `json:"readErrors"`
	Mismatches  int64 `json:"mismatches"`
	TaskResult  string `json:"taskResult"`
	TaskDetail  string `json:"taskDetail"`
	Notes       string `json:"notes,omitempty"`

	// Agent-session fields. They stay zero for the trace matrix, which has no
	// phases, no planner, and no scripted actions.
	Policy string `json:"policy,omitempty"`
	// PolicyMode is the access layer's mode for this session (off, auto). It
	// proves whether the adaptive policy ran or was silently bypassed.
	PolicyMode string `json:"policyMode,omitempty"`
	// ModelFile is the copied policy model for this session, when one existed.
	ModelFile string `json:"modelFile,omitempty"`
	// Actions is the number of scripted tool calls that ran.
	Actions int64 `json:"actions,omitempty"`
	// FirstFetchUs is session start to the first byte the cache fetched from
	// the snapshot store. For A it is the restore, which fetches everything.
	FirstFetchUs int64 `json:"firstFetchUs,omitempty"`
	// PreloadMs, PreloadFiles, and PreloadBytes describe variant H's cold-start
	// warmup. They are zero when no planner preloaded anything.
	PreloadMs    int64 `json:"preloadMs,omitempty"`
	PreloadFiles int64 `json:"preloadFiles,omitempty"`
	PreloadBytes int64 `json:"preloadBytes,omitempty"`
	// Phases holds one entry per scripted phase plus preload when a planner ran.
	Phases map[string]PhaseStat `json:"phases,omitempty"`
}

// PhaseStat is the cost of one phase of an agent session.
type PhaseStat struct {
	Ms             int64 `json:"ms"`
	Actions        int64 `json:"actions"`
	Reads          int64 `json:"reads"`
	BytesRequested int64 `json:"bytesRequested"`
	Failed         int64 `json:"failed"`
}

// AgentAction is one scripted tool call in an agent session. The generator
// derives the sequence once from the pinned commit, so every variant and every
// repetition runs the same actions in the same order.
type AgentAction struct {
	Seq   int    `json:"seq"`
	Phase string `json:"phase"`
	// Tool is the harness tool name: bash, grep, read, or edit.
	Tool string `json:"tool"`
	// Command is the shell command for bash and grep actions.
	Command string `json:"command,omitempty"`
	Path    string `json:"path,omitempty"`
	Offset  int64  `json:"offset,omitempty"`
	Length  int64  `json:"length,omitempty"`
	Data    string `json:"data,omitempty"`
	// Expect is a substring the action's result must contain. An empty value
	// only requires a successful exit.
	Expect     string `json:"expect,omitempty"`
	Note       string `json:"note,omitempty"`
	TimeoutSec int    `json:"timeoutSec,omitempty"`
}

// AgentScript is a generated session: the manifest plus its actions.
type AgentScript struct {
	Repo    string        `json:"repo"`
	Commit  string        `json:"commit"`
	Seed    int64         `json:"seed"`
	Symbol  string        `json:"symbol"`
	Path    string        `json:"path"`
	Rules   []string      `json:"rules"`
	Actions []AgentAction `json:"actions"`
	Phases  []string      `json:"phases"`
	// FilesPath lists every file in the workspace with its size. A planner
	// reads it to choose what to preload without walking the snapshot.
	FilesPath string `json:"filesPath"`
}

// AgentEvent is one row of the session log. The event vocabulary mirrors the
// DeepSeek Harness session log: a session opens turns, each turn issues tool
// calls, and each call settles with a result.
type AgentEvent struct {
	Seq        int             `json:"seq"`
	Event      string          `json:"event"`
	Turn       int             `json:"turn,omitempty"`
	Phase      string          `json:"phase,omitempty"`
	CallID     string          `json:"callId,omitempty"`
	Name       string          `json:"name,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	DurationUs int64           `json:"durationUs,omitempty"`
	OK         *bool           `json:"ok,omitempty"`
	Detail     string          `json:"detail,omitempty"`
}

// TraceManifest describes one generated trace file.
type TraceManifest struct {
	Repo    string   `json:"repo"`
	Commit  string   `json:"commit"`
	Class   string   `json:"class"`
	Seed    int64    `json:"seed"`
	Path    string   `json:"path"`
	Ops     int      `json:"ops"`
	Files   int      `json:"files"`
	Bytes   int64    `json:"bytes"`
	Writes  int      `json:"writes"`
	Rules   []string `json:"rules"`
	Symbol  string   `json:"symbol,omitempty"`
	Root    string   `json:"root,omitempty"`
	Matches int      `json:"matches,omitempty"`
	// Timestamps are simulated think times in microseconds. They are recorded
	// in the trace and only honoured when replay paces itself.
	ThinkTotalUs int64 `json:"thinkTotalUs"`
}

// Op is one traced operation.
type Op struct {
	Seq    int    `json:"seq"`
	TsUs   int64  `json:"tsUs"`
	Op     string `json:"op"`
	Path   string `json:"path,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Length int64  `json:"length,omitempty"`
	Data   string `json:"data,omitempty"`
	Note   string `json:"note,omitempty"`
}

// TraceFile bundles the manifest with the parsed operations.
type TraceFile struct {
	Manifest TraceManifest
	Ops      []Op
}

// aggregate is one group of repeated sessions.
type aggregate struct {
	Group string
	N     int
	Stats map[string]stat
}

// stat is a median with its dispersion.
type stat struct {
	Median float64
	Min    float64
	Max    float64
	P50    float64
	P90    float64
	// Range is max minus min. With three samples the nearest-rank quartiles
	// collapse to the extremes, so calling this an IQR would overstate it.
	Range float64
}

// runContext carries the paths one run writes to.
type runContext struct {
	RunID      string
	StartedAt  time.Time
	DataDir    string
	ResultsDir string
	Repos      []RepoSpec
}
