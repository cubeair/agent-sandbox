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
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// TraceKind names the three access shapes.
type TraceKind string

// Access traces. T1 is sparse, T2 is a full scan, T3 repeats across sessions.
const (
	TraceSparse   TraceKind = "T1"
	TraceFullScan TraceKind = "T2"
	TraceRepeat   TraceKind = "T3"
	TraceNone     TraceKind = "none"
)

// Op is one traced operation. Traces are data: the runner reads them and the
// policy never sees them.
type Op struct {
	Op     string `json:"op"`
	Path   string `json:"path,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Length int64  `json:"length,omitempty"`
}

// TraceInfo describes one generated trace file.
type TraceInfo struct {
	Kind    TraceKind `json:"kind"`
	Session int       `json:"session"`
	Path    string    `json:"path"`
	Ops     int       `json:"ops"`
	Files   int       `json:"files"`
	Bytes   int64     `json:"bytes"`
	Overlap float64   `json:"overlap,omitempty"`
}

// TraceOptions tunes trace generation. The defaults match the design; tests
// shrink them.
type TraceOptions struct {
	// StartupFiles is how many files the sparse trace reads before its task
	// phase. They are ordinary paths chosen by sort order, not names.
	StartupFiles int

	// SparsePercent is the share of the workspace the task phase touches.
	SparsePercent float64

	// ReadChunk is the largest read a sparse trace issues.
	ReadChunk int64

	// RepeatPool and RepeatPerSession shape T3.
	RepeatPool       int
	RepeatPerSession int

	// RepeatSessions is how many sessions T3 has.
	RepeatSessions int

	// Overlap is the share of a session's files inherited from the previous
	// one.
	Overlap float64

	// Seed makes generation reproducible.
	Seed int64
}

// DefaultTraceOptions returns the documented trace shapes.
func DefaultTraceOptions() TraceOptions {
	return TraceOptions{
		StartupFiles:     5,
		SparsePercent:    0.02,
		ReadChunk:        4096,
		RepeatPool:       400,
		RepeatPerSession: 200,
		RepeatSessions:   5,
		Overlap:          0.5,
		Seed:             20261217,
	}
}

// GenerateTraces writes the trace files of one kind below dir and returns what
// it wrote. A trace is generated before a run and only read afterwards, so a
// policy cannot be influenced by data it should not have.
func GenerateTraces(kind TraceKind, info WorkloadInfo, dir string, opts TraceOptions) ([]TraceInfo, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create trace directory: %w", err)
	}
	switch kind {
	case TraceSparse:
		return generateSparse(info, dir, opts)
	case TraceFullScan:
		return generateFullScan(info, dir, opts)
	case TraceRepeat:
		return generateRepeat(info, dir, opts)
	default:
		return nil, fmt.Errorf("unknown trace kind %q", kind)
	}
}

// traceWriter writes JSONL operations and counts what it wrote.
type traceWriter struct {
	file   *os.File
	writer *bufio.Writer
	ops    int
	files  map[string]struct{}
	bytes  int64
}

func newTraceWriter(path string) (*traceWriter, error) {
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &traceWriter{file: file, writer: bufio.NewWriterSize(file, 32<<10), files: make(map[string]struct{})}, nil
}

func (w *traceWriter) write(op Op) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	if _, err := w.writer.Write(append(data, '\n')); err != nil {
		return err
	}
	w.ops++
	if op.Path != "" {
		w.files[op.Path] = struct{}{}
	}
	if op.Op == "read" || op.Op == "readat" {
		w.bytes += op.Length
	}
	return nil
}

func (w *traceWriter) close() error {
	if err := w.writer.Flush(); err != nil {
		w.file.Close()
		return err
	}
	return w.file.Close()
}

// generateSparse writes one session: a few startup reads, then a small share of
// the workspace.
func generateSparse(info WorkloadInfo, dir string, opts TraceOptions) ([]TraceInfo, error) {
	random := rand.New(rand.NewSource(opts.Seed))
	startup, rest := splitStartup(info.Files, opts.StartupFiles)
	tracePath := filepath.Join(dir, "t1-s1.jsonl")
	writer, err := newTraceWriter(tracePath)
	if err != nil {
		return nil, err
	}
	_ = writer.write(Op{Op: "list", Path: ""})
	for _, file := range startup {
		_ = writer.write(Op{Op: "stat", Path: file.Path})
		_ = writer.write(Op{Op: "readat", Path: file.Path, Offset: 0, Length: minInt64(file.Size, opts.ReadChunk)})
	}
	touch := max(int(float64(len(rest))*opts.SparsePercent), 1)
	for range touch {
		file := rest[random.Intn(len(rest))]
		offset := int64(0)
		if file.Size > opts.ReadChunk {
			offset = random.Int63n(file.Size - opts.ReadChunk)
		}
		length := minInt64(file.Size-offset, opts.ReadChunk)
		_ = writer.write(Op{Op: "readat", Path: file.Path, Offset: offset, Length: length})
	}
	if err := writer.close(); err != nil {
		return nil, err
	}
	return []TraceInfo{{Kind: TraceSparse, Session: 1, Path: tracePath, Ops: writer.ops, Files: len(writer.files), Bytes: writer.bytes}}, nil
}

// generateFullScan lists every directory and reads every file.
func generateFullScan(info WorkloadInfo, dir string, _ TraceOptions) ([]TraceInfo, error) {
	tracePath := filepath.Join(dir, "t2-s1.jsonl")
	writer, err := newTraceWriter(tracePath)
	if err != nil {
		return nil, err
	}
	dirs := make(map[string]struct{})
	for _, file := range info.Files {
		dirs[path.Dir(file.Path)] = struct{}{}
	}
	ordered := make([]string, 0, len(dirs))
	for name := range dirs {
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	for _, name := range ordered {
		_ = writer.write(Op{Op: "list", Path: name})
	}
	chunk := int64(64 << 10)
	for _, file := range info.Files {
		for offset := int64(0); offset < file.Size; offset += chunk {
			_ = writer.write(Op{Op: "readat", Path: file.Path, Offset: offset, Length: minInt64(file.Size-offset, chunk)})
		}
	}
	if err := writer.close(); err != nil {
		return nil, err
	}
	return []TraceInfo{{Kind: TraceFullScan, Session: 1, Path: tracePath, Ops: writer.ops, Files: len(writer.files), Bytes: writer.bytes}}, nil
}

// generateRepeat writes several sessions over a shared pool with partial
// overlap, which is what the adaptive policy is supposed to exploit.
func generateRepeat(info WorkloadInfo, dir string, opts TraceOptions) ([]TraceInfo, error) {
	random := rand.New(rand.NewSource(opts.Seed))
	if opts.RepeatSessions <= 0 || opts.RepeatPerSession <= 0 || opts.RepeatPool <= 0 {
		return nil, fmt.Errorf("T3 needs a positive session count, session size, and pool size")
	}
	poolSize := min(opts.RepeatPool, len(info.Files))
	pool := make([]FileInfo, 0, poolSize)
	// A deterministic sample of the workspace: sort, then take every n-th file.
	step := max(1, len(info.Files)/poolSize)
	for i := 0; i < len(info.Files) && len(pool) < poolSize; i += step {
		pool = append(pool, info.Files[i])
	}
	slices.SortFunc(pool, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	startup, _ := splitStartup(info.Files, 3)

	var (
		infos    []TraceInfo
		previous []string
	)
	seenPrevious := make(map[string]struct{})
	for session := 1; session <= opts.RepeatSessions; session++ {
		wanted := min(opts.RepeatPerSession, len(pool))
		carried := int(float64(wanted) * opts.Overlap)
		var selected []FileInfo
		if session == 1 {
			perm := random.Perm(len(pool))
			for _, index := range perm[:wanted] {
				selected = append(selected, pool[index])
			}
		} else {
			// Keep the inherited share, then draw the rest from the pool.
			perm := random.Perm(len(previous))
			for i := 0; i < carried && i < len(perm); i++ {
				selected = append(selected, lookupFile(info.Files, previous[perm[i]]))
			}
			chosen := make(map[string]struct{}, len(selected))
			for _, file := range selected {
				chosen[file.Path] = struct{}{}
			}
			permPool := random.Perm(len(pool))
			for _, index := range permPool {
				if len(selected) >= wanted {
					break
				}
				if _, ok := chosen[pool[index].Path]; ok {
					continue
				}
				selected = append(selected, pool[index])
			}
		}
		tracePath := filepath.Join(dir, fmt.Sprintf("t3-s%d.jsonl", session))
		writer, err := newTraceWriter(tracePath)
		if err != nil {
			return nil, err
		}
		for _, file := range startup {
			_ = writer.write(Op{Op: "readat", Path: file.Path, Offset: 0, Length: minInt64(file.Size, 4096)})
		}
		for _, file := range selected {
			offset := int64(0)
			if file.Size > 8192 {
				offset = random.Int63n(file.Size - 8192)
			}
			_ = writer.write(Op{Op: "readat", Path: file.Path, Offset: offset, Length: minInt64(file.Size-offset, 8192)})
		}
		if err := writer.close(); err != nil {
			return nil, err
		}
		current := make([]string, 0, len(selected))
		for _, file := range selected {
			current = append(current, file.Path)
		}
		overlap := 0.0
		if len(previous) > 0 {
			hits := 0
			for _, name := range current {
				if _, ok := seenPrevious[name]; ok {
					hits++
				}
			}
			overlap = float64(hits) / float64(len(current))
		}
		infos = append(infos, TraceInfo{
			Kind:    TraceRepeat,
			Session: session,
			Path:    tracePath,
			Ops:     writer.ops,
			Files:   len(writer.files),
			Bytes:   writer.bytes,
			Overlap: overlap,
		})
		previous = current
		seenPrevious = make(map[string]struct{}, len(current))
		for _, name := range current {
			seenPrevious[name] = struct{}{}
		}
	}
	return infos, nil
}

// splitStartup returns the first n files by path order and the rest.
func splitStartup(files []FileInfo, n int) ([]FileInfo, []FileInfo) {
	if n > len(files) {
		n = len(files)
	}
	sorted := make([]FileInfo, len(files))
	copy(sorted, files)
	slices.SortFunc(sorted, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return sorted[:n], sorted[n:]
}

// lookupFile finds a file by path. The paths come from the same workload, so a
// miss is a programming error rather than a condition to handle.
func lookupFile(files []FileInfo, name string) FileInfo {
	if index, found := slices.BinarySearchFunc(files, name, func(file FileInfo, target string) int {
		return strings.Compare(file.Path, target)
	}); found {
		return files[index]
	}
	for _, file := range files {
		if file.Path == name {
			return file
		}
	}
	return FileInfo{Path: name}
}

// ReadTrace loads a trace file. The runner only reads traces; nothing in the
// policy package can see them.
func ReadTrace(path string) ([]Op, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var ops []Op
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		op := Op{}
		if err := json.Unmarshal([]byte(line), &op); err != nil {
			return nil, fmt.Errorf("parse trace %s: %w", path, err)
		}
		ops = append(ops, op)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return ops, nil
}

// minInt64 returns the smaller of two values.
func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
