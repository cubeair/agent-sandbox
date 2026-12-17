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
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
)

// foldWithHeap runs one fold against a fixed lookup, so the assertions below are
// about the selection, not about a snapshot.
func foldWithHeap(model *Model, summary sessionSummary, session, cap int) *Model {
	foldSummary(model, summary, session, func(string) (int64, string, bool) {
		return 1, "hash", true
	}, foldParams{hotSetCap: cap, decay: 0.7, maxAffinity: 2048})
	return model
}

// summaryReading builds a one-session summary that reads every path once.
func summaryReading(paths []string) sessionSummary {
	summary := sessionSummary{paths: make(map[string]*usage, len(paths))}
	for _, path := range paths {
		summary.paths[path] = &usage{read: true, reads: 1, blocks: map[uint32]int{0: 1}}
		summary.firstReads = append(summary.firstReads, path)
	}
	return summary
}

// TestFoldHeapKeepsBestSameScore is the direction check: with more candidates
// than the cap and every score equal, the cap must keep the paths that sort
// first, not the ones that arrived last.
func TestFoldHeapKeepsBestSameScore(t *testing.T) {
	paths := make([]string, 600)
	for i := range paths {
		paths[i] = fmt.Sprintf("p%04d", i)
	}
	model := foldWithHeap(&Model{ModelVersion: ModelVersion}, summaryReading(paths), 1, 512)
	if len(model.Hot) != 512 {
		t.Fatalf("kept %d entries, want 512", len(model.Hot))
	}
	for i, hot := range model.Hot {
		want := fmt.Sprintf("p%04d", i)
		if hot.Path != want {
			t.Fatalf("entry %d is %s, want %s", i, hot.Path, want)
		}
	}
}

// TestFoldHeapKeepsHighestScores seeds a full model with distinct frequencies
// and checks that the fold keeps the highest-scoring half, not the lowest.
func TestFoldHeapKeepsHighestScores(t *testing.T) {
	const entries = 600
	previous := make([]HotEntry, 0, entries)
	for i := range entries {
		previous = append(previous, HotEntry{
			Path:         fmt.Sprintf("q%04d", i),
			Freq:         float64(i + 1),
			LastSession:  1,
			ReadSessions: 1,
		})
	}
	model := foldWithHeap(&Model{ModelVersion: ModelVersion, Hot: previous}, sessionSummary{paths: map[string]*usage{}}, 2, 512)
	want := expectedPrevious(previous, 2, 0.7)
	if !reflect.DeepEqual(model.Hot, want) {
		for i := range min(len(model.Hot), len(want)) {
			if !reflect.DeepEqual(model.Hot[i], want[i]) {
				t.Fatalf("entry %d: kept %+v, want %+v", i, model.Hot[i], want[i])
			}
		}
		t.Fatalf("kept %d entries, want %d", len(model.Hot), len(want))
	}
	if len(model.Hot) > 0 {
		if got := model.Hot[len(model.Hot)-1].Score; math.Abs(got-62.3) > 1e-9 {
			t.Fatalf("lowest kept score is %v, want 62.3", got)
		}
	}
}

// TestFoldHeapKeepsEverythingUnderCap checks that a session below the cap loses
// nothing and that every field survives the round trip.
func TestFoldHeapKeepsEverythingUnderCap(t *testing.T) {
	previous := make([]HotEntry, 0, 300)
	for i := range 300 {
		previous = append(previous, HotEntry{
			Path:         fmt.Sprintf("r%04d", i),
			Freq:         float64(i + 1),
			LastSession:  1,
			ReadSessions: 2,
			HotBlocks:    []uint32{uint32(i % 3)},
		})
	}
	model := foldWithHeap(&Model{ModelVersion: ModelVersion, Hot: previous}, sessionSummary{paths: map[string]*usage{}}, 2, 512)
	want := expectedPrevious(previous, 2, 0.7)
	if !reflect.DeepEqual(model.Hot, want) {
		t.Fatalf("kept %d entries, want %d", len(model.Hot), len(want))
	}
	for _, hot := range model.Hot {
		if hot.Size != 1 || hot.Hash != "hash" {
			t.Fatalf("%s: size %d hash %q", hot.Path, hot.Size, hot.Hash)
		}
	}
}

// expectedPrevious reproduces the old sort-based fold for entries that the
// previous model kept and this session did not read: decay the frequency, score
// it, sort by score then path, and take the cap.
func expectedPrevious(previous []HotEntry, session int, decay float64) []HotEntry {
	out := make([]HotEntry, 0, len(previous))
	for _, hot := range previous {
		hot.Freq *= decay
		if hot.Freq < 0.3 || session-hot.LastSession > 3 {
			continue
		}
		hot.Score = hot.Freq * recency(hot.LastSession, session)
		hot.Size = 1
		hot.Hash = "hash"
		out = append(out, hot)
	}
	slices.SortFunc(out, func(a, b HotEntry) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	if len(out) > 512 {
		out = out[:512]
	}
	return out
}
