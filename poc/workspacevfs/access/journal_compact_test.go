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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// TestModeOffWritesNoJournal is the counter-proof for the journal cost of the
// default mode: a session that runs no policy must not pay for a journal it will
// never fold.
func TestModeOffWritesNoJournal(t *testing.T) {
	stateDir := t.TempDir()
	core := newFakeCore(map[string]int64{"a.txt": 10})
	session := newSession(t, stateDir, ModeOff, core, nil)
	observeRead(session, "a.txt", 10, 10)
	if _, err := session.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if journal := session.JournalPath(); journal != "" {
		t.Fatalf("off mode configured a journal at %s", journal)
	}
	layout, err := newStateLayout(stateDir, "ws-test")
	if err != nil {
		t.Fatalf("newStateLayout: %v", err)
	}
	entries, err := os.ReadDir(layout.journalDir())
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("off mode wrote %d journal files", len(entries))
	}
}

// TestJournalStaysUnderSixMiB feeds a bulk-sized trace through a recorder and
// checks the journal stays bounded: one line per path instead of one line per
// event.
func TestJournalStaysUnderSixMiB(t *testing.T) {
	stateDir := t.TempDir()
	recorder, err := NewRecorder(RecorderConfig{
		StateDir:    stateDir,
		WorkspaceID: "ws-test",
		SnapshotID:  "snap-1",
		SessionID:   "bulk",
		Now:         time.Now,
	})
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	const (
		events = 200_000
		paths  = 10_000
	)
	for i := range events {
		path := fmt.Sprintf("pkg/dir%04d/file%04d.go", i%paths, i%paths)
		recorder.Observe(vfs.Event{
			Op:           vfs.OpReadAt,
			Path:         path,
			Offset:       int64(i % 4096),
			Length:       4096,
			BytesFetched: 4096,
			CacheHit:     i%3 == 0,
			Blocks:       []uint32{uint32(i % 8), uint32((i + 1) % 8)},
			Duration:     time.Millisecond,
		})
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := recorder.JournalPath()
	if path == "" {
		t.Fatal("no journal was written")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	t.Logf("journal bytes for %d events over %d paths: %d", events, paths, info.Size())
	const budget = 6 << 20
	if info.Size() > budget {
		t.Fatalf("journal is %d bytes, budget %d", info.Size(), budget)
	}
	// The queue is bounded, so a tight producer can outrun the writer; every
	// event is either recorded or counted as dropped.
	if got, dropped := recorder.ObservedRecordCount(), recorder.Counters().RecordsDropped; got+dropped != events {
		t.Fatalf("observed records = %d, dropped = %d, want %d together", got, dropped, events)
	}
}

// TestCompactJournalFoldsTheSameModel compares the model built from a compact
// journal with the model built from the same events written as raw records: the
// compaction must not change what the policy learns.
func TestCompactJournalFoldsTheSameModel(t *testing.T) {
	stateDir := t.TempDir()
	recorder, err := NewRecorder(RecorderConfig{
		StateDir:    stateDir,
		WorkspaceID: "ws-test",
		SnapshotID:  "snap-1",
		SessionID:   "fold-equal",
		Now:         time.Now,
	})
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	order := []string{"a.txt", "b.txt", "c.txt", "b.txt", "a.txt"}
	for i, path := range order {
		recorder.Observe(vfs.Event{
			Op:           vfs.OpReadAt,
			Path:         path,
			Length:       64,
			BytesFetched: 64,
			Blocks:       []uint32{uint32(i % 2)},
			Duration:     time.Millisecond,
		})
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	summary, err := loadSummary(recorder.JournalPath())
	if err != nil {
		t.Fatalf("loadSummary: %v", err)
	}
	if len(summary.paths) != 3 {
		t.Fatalf("summary has %d paths, want 3", len(summary.paths))
	}
	if summary.reads != int64(len(order)) {
		t.Fatalf("summary reads = %d, want %d", summary.reads, len(order))
	}
	want := []string{"a.txt", "b.txt", "c.txt"}
	if fmt.Sprint(summary.firstReads) != fmt.Sprint(want) {
		t.Fatalf("first reads = %v, want %v", summary.firstReads, want)
	}
	if got := summary.paths["b.txt"].reads; got != 2 {
		t.Fatalf("b.txt reads = %d, want 2", got)
	}
	if got := len(summary.paths["b.txt"].blocks); got == 0 {
		t.Fatal("block counts were lost")
	}

	// The same events written the old way must fold to the same model.
	journalDir := filepath.Dir(recorder.JournalPath())
	raw := filepath.Join(journalDir, "raw.jsonl")
	file, err := os.Create(raw)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for i, path := range order {
		if _, err := fmt.Fprintf(file, `{"v":1,"session_id":"raw","op":"readat","path":%q,"len":64,"bytes_fetched":64,"blocks":[%d]}`+"\n", path, i%2); err != nil {
			t.Fatalf("write record: %v", err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close file: %v", err)
	}
	legacySummary, err := loadSummary(raw)
	if err != nil {
		t.Fatalf("loadSummary(raw): %v", err)
	}
	if fmt.Sprint(legacySummary.firstReads) != fmt.Sprint(summary.firstReads) {
		t.Fatalf("raw first reads = %v, compact = %v", legacySummary.firstReads, summary.firstReads)
	}
	for path, usage := range summary.paths {
		legacy := legacySummary.paths[path]
		if legacy == nil {
			t.Fatalf("raw summary lost %s", path)
		}
		if legacy.reads != usage.reads || legacy.written != usage.written {
			t.Fatalf("%s: raw %+v, compact %+v", path, legacy, usage)
		}
	}
}

// TestRecorderSummaryMatchesJournal guards the fold shortcut: the summary the
// recorder hands to Close must describe the same session as the journal file,
// so skipping the re-read cannot change what the policy learns.
func TestRecorderSummaryMatchesJournal(t *testing.T) {
	stateDir := t.TempDir()
	recorder, err := NewRecorder(RecorderConfig{
		StateDir:    stateDir,
		WorkspaceID: "ws-test",
		SnapshotID:  "snap-1",
		SessionID:   "summary-equal",
		Now:         time.Now,
	})
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	type event struct {
		op      vfs.Op
		path    string
		fetched int64
		blocks  []uint32
	}
	events := []event{
		{vfs.OpReadAt, "a.txt", 64, []uint32{0}},
		{vfs.OpReadAt, "b.txt", 32, []uint32{0, 1}},
		{vfs.OpStat, "b.txt", 0, nil},
		{vfs.OpWrite, "c.txt", 0, nil},
		{vfs.OpReadAt, "a.txt", 64, []uint32{0}},
		{vfs.OpReadAt, "c.txt", 16, []uint32{0}},
	}
	for _, item := range events {
		recorder.Observe(vfs.Event{
			Op:           item.op,
			Path:         item.path,
			Length:       item.fetched,
			BytesFetched: item.fetched,
			Blocks:       item.blocks,
			Duration:     time.Millisecond,
		})
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fromJournal, err := loadSummary(recorder.JournalPath())
	if err != nil {
		t.Fatalf("loadSummary: %v", err)
	}
	inMemory := recorder.Summary()
	if len(inMemory.paths) != len(fromJournal.paths) {
		t.Fatalf("in-memory %d paths, journal %d", len(inMemory.paths), len(fromJournal.paths))
	}
	for path, want := range fromJournal.paths {
		got := inMemory.paths[path]
		if got == nil {
			t.Fatalf("in-memory summary lost %s", path)
		}
		if got.read != want.read || got.written != want.written || got.reads != want.reads || got.fetched != want.fetched {
			t.Fatalf("%s: in-memory %+v, journal %+v", path, got, want)
		}
		if len(got.blocks) != len(want.blocks) {
			t.Fatalf("%s: in-memory blocks %v, journal %v", path, got.blocks, want.blocks)
		}
	}
	if fmt.Sprint(inMemory.firstReads) != fmt.Sprint(fromJournal.firstReads) {
		t.Fatalf("first reads: in-memory %v, journal %v", inMemory.firstReads, fromJournal.firstReads)
	}
	if inMemory.reads != fromJournal.reads || inMemory.fetched != fromJournal.fetched {
		t.Fatalf("totals: in-memory %d/%d, journal %d/%d", inMemory.reads, inMemory.fetched, fromJournal.reads, fromJournal.fetched)
	}
}
