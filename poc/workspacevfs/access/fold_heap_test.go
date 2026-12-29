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
	"reflect"
	"slices"
	"strings"
	"testing"
)

// foldWithHeap runs one fold against a fixed lookup, so the assertions below are
// about the selection, not about a snapshot.
func foldWithHeap(model *Model, summary sessionSummary, session, capacity int) *Model {
	foldSummary(model, summary, session, func(string) (int64, string, bool) {
		return 1, "hash", true
	}, foldParams{hotSetCap: capacity, hotSetCapBytes: DefaultHotSetCapBytes, maxAffinity: 2048})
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
	want := expectedPrevious(previous, 2, 512)
	if !reflect.DeepEqual(model.Hot, want) {
		for i := range min(len(model.Hot), len(want)) {
			if !reflect.DeepEqual(model.Hot[i], want[i]) {
				t.Fatalf("entry %d: kept %+v, want %+v", i, model.Hot[i], want[i])
			}
		}
		t.Fatalf("kept %d entries, want %d", len(model.Hot), len(want))
	}
	if len(model.Hot) > 1 {
		first := scoreOf(model.Hot[0].Freq, 1, DefaultDecayHalfLifeSessions)
		last := scoreOf(model.Hot[len(model.Hot)-1].Freq, 1, DefaultDecayHalfLifeSessions)
		if last > first {
			t.Fatalf("derived scores are not descending: %v then %v", first, last)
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
	want := expectedPrevious(previous, 2, 512)
	if !reflect.DeepEqual(model.Hot, want) {
		t.Fatalf("kept %d entries, want %d", len(model.Hot), len(want))
	}
	for _, hot := range model.Hot {
		if hot.Size != 1 || hot.Hash != "hash" {
			t.Fatalf("%s: size %d hash %q", hot.Path, hot.Size, hot.Hash)
		}
	}
}

// expectedPrevious reproduces the sort-based fold for entries that the previous
// model kept and this session did not read: drop entries more than twelve
// sessions old, derive the score from the session distance, sort by score then
// path, and take the cap. Frequency is never decayed on write.
func expectedPrevious(previous []HotEntry, session, capacity int) []HotEntry {
	type scored struct {
		entry HotEntry
		score float64
	}
	items := make([]scored, 0, len(previous))
	for _, hot := range previous {
		distance := session - hot.LastSession
		if distance > 12 {
			continue
		}
		hot.Size = 1
		hot.Hash = "hash"
		items = append(items, scored{entry: hot, score: scoreOf(hot.Freq, distance, DefaultDecayHalfLifeSessions)})
	}
	slices.SortFunc(items, func(a, b scored) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.entry.Path, b.entry.Path)
	})
	out := make([]HotEntry, 0, len(items))
	for _, item := range items {
		out = append(out, item.entry)
	}
	if len(out) > capacity {
		out = out[:capacity]
	}
	return out
}
