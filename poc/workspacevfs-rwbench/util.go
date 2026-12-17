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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// dirSize sums the sizes of the regular files below dir. A missing directory
// is zero, which is what an unused cache level means.
func dirSize(dir string) int64 {	if dir == "" {
		return 0
	}
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		return nil
	})
	return total
}

// percentile returns the nearest-rank percentile of an unsorted copy of
// values. It returns zero for an empty sample.
func percentile(values []int64, p float64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := make([]int64, len(values))
	copy(sorted, values)
	slices.Sort(sorted)
	rank := int(math.Ceil(float64(len(sorted)) * p))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

// median returns the median of values.
func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	slices.Sort(sorted)
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}

// quartiles returns the 25th and 75th nearest-rank percentiles. With three
// samples these are the minimum and the maximum, so the difference is the range.
func quartiles(values []float64) (float64, float64) {
	if len(values) == 0 {
		return 0, 0
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	slices.Sort(sorted)
	at := func(p float64) float64 {
		rank := int(math.Ceil(float64(len(sorted)) * p))
		if rank < 1 {
			rank = 1
		}
		if rank > len(sorted) {
			rank = len(sorted)
		}
		return sorted[rank-1]
	}
	return at(0.25), at(0.75)
}

// summarize turns samples into a median with dispersion.
func summarize(values []float64) stat {
	if len(values) == 0 {
		return stat{}
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	slices.Sort(sorted)
	low, high := quartiles(sorted)
	return stat{
		Median: median(sorted),
		Min:    sorted[0],
		Max:    sorted[len(sorted)-1],
		P50:    float64(percentileF(sorted, 0.50)),
		P90:    float64(percentileF(sorted, 0.90)),
		Range:  high - low,
	}
}

// percentileF is percentile for a sorted float64 sample.
func percentileF(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(float64(len(sorted)) * p))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

// mkdirAll creates dir and returns a helpful error.
func mkdirAll(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return nil
}

// runCommand runs a command with a timeout and returns its combined output.
func runCommand(dir string, timeout time.Duration, env []string, name string, args ...string) (string, int, time.Duration, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	elapsed := time.Since(start)
	code := 0
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
			err = nil
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = -1
			err = fmt.Errorf("%s timed out after %s", name, timeout)
		}
	}
	return out.String(), code, elapsed, err
}

// tail keeps the last n bytes of a command's output so a raw CSV row stays
// readable.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

// newRand returns the seeded generator every trace uses.
func newRand(seed int64) *rand.Rand { return rand.New(rand.NewSource(seed)) }

// sortFiles orders files by path so every generated trace is stable.
func sortFiles(files []FileMeta) {
	slices.SortFunc(files, func(a, b FileMeta) int { return strings.Compare(a.Path, b.Path) })
}

// atoiDefault parses an integer flag with a fallback.
func atoiDefault(value string, fallback int) int {
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

// csvEscape quotes a field for the raw CSV.
func csvEscape(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if strings.ContainsAny(s, ",\"") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

// relSlash returns a slash-separated path relative to root.
func relSlash(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

// formatBytes renders a byte count for the report.
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// journalBytesFor returns the size of one session's access journal. The second
// result is false when no journal exists, which is how A and sessions without
// an observer are reported.
func journalBytesFor(stateDir, sessionID string) (int64, bool) {
	if stateDir == "" || sessionID == "" {
		return 0, false
	}
	matches, err := filepath.Glob(filepath.Join(stateDir, "ws-*", "journals", "journal-"+sessionID+"*.jsonl"))
	if err != nil || len(matches) == 0 {
		return 0, false
	}
	var total int64
	for _, match := range matches {
		if info, err := os.Stat(match); err == nil {
			total += info.Size()
		}
	}
	return total, true
}

// procIO holds the /proc/self/io counters that show how much work a session
// handed to the kernel. rchar and wchar count bytes moved by read and write
// syscalls, including bytes the page cache served. read_bytes and write_bytes
// count what reached the block layer, but writeback can finish after the
// session ends, so write_bytes is a lower bound.
type procIO struct {
	rchar      int64
	wchar      int64
	readBytes  int64
	writeBytes int64
	syscr      int64
	syscw      int64
}

// readProcIO reads the counters of the calling process. It returns zeroes when
// /proc is unavailable, which the benchmark treats as "not measured".
func readProcIO() procIO {
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return procIO{}
	}
	var value procIO
	for _, line := range strings.Split(string(data), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		number, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "rchar":
			value.rchar = number
		case "wchar":
			value.wchar = number
		case "read_bytes":
			value.readBytes = number
		case "write_bytes":
			value.writeBytes = number
		case "syscr":
			value.syscr = number
		case "syscw":
			value.syscw = number
		}
	}
	return value
}

// sub returns the counters accumulated between a and b.
func (b procIO) sub(a procIO) procIO {
	return procIO{
		rchar: b.rchar - a.rchar, wchar: b.wchar - a.wchar,
		readBytes: b.readBytes - a.readBytes, writeBytes: b.writeBytes - a.writeBytes,
		syscr: b.syscr - a.syscr, syscw: b.syscw - a.syscw,
	}
}
