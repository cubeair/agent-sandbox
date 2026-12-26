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

// Package access records how a session uses a workspace snapshot and turns
// those records into a prefetch plan for later sessions.
//
// The package is an observer: it never changes what a read returns, never
// retries, and never touches the workspace. Its state lives outside the
// workspace, keyed by content-addressed snapshot ID, so a changed snapshot
// cannot match a stale model.
package access

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// RecordVersion is the schema version of the raw record lines that journals
// written by older builds contain. The reader still accepts them.
const RecordVersion = 1

// JournalVersion is the schema version of the compact journal. A compact
// journal holds one header line and one line per path with the final usage of
// that path in the session; it holds no per-event lines.
const JournalVersion = 2

// journalFlushInterval bounds how much of a session a crash can lose. A bulk
// scan writes each path once, so a longer interval costs no extra bytes.
const journalFlushInterval = time.Second

// DefaultMaxRecords caps one session's journal. A full-tree scan of twenty
// thousand files stays well below it; a runaway session stops recording instead
// of filling the disk.
const DefaultMaxRecords = 200_000

// Record is one line of a session journal. The field names are the schema; a
// reader of the JSONL file needs nothing else.
type Record struct {
	V            int      `json:"v"`
	SessionID    string   `json:"session_id"`
	WorkspaceID  string   `json:"workspace_id"`
	SnapshotID   string   `json:"snapshot_id"`
	Seq          uint64   `json:"seq"`
	TSUnixNano   int64    `json:"ts_unix_nano"`
	Op           string   `json:"op"`
	Path         string   `json:"path"`
	Offset       int64    `json:"offset,omitempty"`
	Length       int64    `json:"len,omitempty"`
	BytesFetched int64    `json:"bytes_fetched"`
	Blocks       []uint32 `json:"blocks,omitempty"`
	CacheHit     bool     `json:"cache_hit"`
	DurationUs   int64    `json:"duration_us"`
	Err          string   `json:"err,omitempty"`
}

// RecorderConfig configures one session's recording.
type RecorderConfig struct {
	// StateDir is the directory journals and metrics go to. Empty or unusable
	// disables persistence; the session still runs and still reports its own
	// counters.
	StateDir string

	WorkspaceID string
	SnapshotID  string
	SessionID   string

	// MaxRecords caps the journal. Defaults to DefaultMaxRecords.
	MaxRecords int

	// Now supplies timestamps.
	Now func() time.Time

	// Queue is how many records may wait for the writer. Defaults to 4096.
	Queue int
}

// SessionCounters are the numbers the recorder accumulates from the read path.
type SessionCounters struct {
	Ops            int64
	Reads          int64
	Hits           int64
	BytesRequested int64
	BytesFetched   int64
	FirstReadAt    time.Time
	LastReadAt     time.Time
	RecordsDropped int64
	JournalPath    string
}

// Recorder turns the observer callbacks of a session into journal lines.
//
// Observe never blocks and never returns an error: it copies the event into a
// bounded queue and drops it when the queue is full. A measurement facility
// that can stall a read would be worse than a lost record.
type Recorder struct {
	cfg       RecorderConfig
	layout    stateLayout
	queue     chan Record
	wg        sync.WaitGroup
	seq       atomic.Uint64
	closed    atomic.Bool
	ops       atomic.Int64
	reads     atomic.Int64
	hits      atomic.Int64
	requested atomic.Int64
	fetched   atomic.Int64
	dropped   atomic.Int64
	records   atomic.Int64
	firstRead atomic.Int64
	lastRead  atomic.Int64
	start     time.Time
	agg       *journalAggregate
}

// NewRecorder opens a recorder. A state directory that cannot be created is
// reported as an error so the caller can decide to degrade; an empty StateDir
// disables persistence without an error.
func NewRecorder(cfg RecorderConfig) (*Recorder, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxRecords <= 0 {
		cfg.MaxRecords = DefaultMaxRecords
	}
	if cfg.Queue <= 0 {
		cfg.Queue = 4096
	}
	if cfg.SessionID == "" {
		return nil, errors.New("access: session ID is required")
	}
	r := &Recorder{cfg: cfg, queue: make(chan Record, cfg.Queue), start: cfg.Now()}
	if cfg.StateDir == "" {
		return r, nil
	}
	layout, err := newStateLayout(cfg.StateDir, cfg.WorkspaceID)
	if err != nil {
		return nil, err
	}
	r.layout = layout
	if err := os.MkdirAll(layout.journalDir(), 0o755); err != nil {
		return nil, fmt.Errorf("create journal directory: %w", err)
	}
	path := layout.journalPath(cfg.SessionID)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open journal %s: %w", path, err)
	}
	r.cfg.SessionID = cfg.SessionID
	// The header makes an empty or truncated journal identifiable. A write
	// failure here is not fatal: the journal is best effort and the counters the
	// caller reads live in memory.
	header := journalHeader{
		V:             JournalVersion,
		Kind:          "header",
		SessionID:     cfg.SessionID,
		WorkspaceID:   cfg.WorkspaceID,
		SnapshotID:    cfg.SnapshotID,
		StartUnixNano: r.start.UnixNano(),
	}
	if data, err := json.Marshal(header); err == nil {
		_, _ = file.Write(append(data, '\n'))
	}
	r.agg = newJournalAggregate()
	r.wg.Go(func() { r.writeLoop(file) })
	return r, nil
}

// Summary returns the session's per-path usage. Call it after Close: the fold
// uses it to skip re-parsing the journal this session just wrote. The returned
// maps are shared with the recorder and must not be modified.
//
//nolint:revive // sessionSummary is the package-internal aggregate shared with policy folding.
func (r *Recorder) Summary() sessionSummary {
	if r == nil || r.agg == nil {
		return sessionSummary{paths: make(map[string]*usage)}
	}
	return r.agg.summary(filepath.Base(r.JournalPath()))
}

// journalHeader is the first line of a compact journal.
type journalHeader struct {
	V             int    `json:"v"`
	Kind          string `json:"kind"`
	SessionID     string `json:"session_id"`
	WorkspaceID   string `json:"workspace_id"`
	SnapshotID    string `json:"snapshot_id"`
	StartUnixNano int64  `json:"start_unix_nano"`
}

// journalUsage is the compact form of one path's usage in a session. A later
// line for the same path replaces an earlier one, so the reader takes the last
// value it sees.
type journalUsage struct {
	V            int            `json:"v"`
	Kind         string         `json:"kind"`
	Path         string         `json:"path"`
	First        int            `json:"first"`
	Reads        int            `json:"reads,omitempty"`
	BytesFetched int64          `json:"bytes_fetched,omitempty"`
	Written      bool           `json:"written,omitempty"`
	Blocks       []journalBlock `json:"blocks,omitempty"`
}

// journalBlock is one chunk index and how often the session read it.
type journalBlock struct {
	Index uint32 `json:"i"`
	Count int    `json:"n"`
}

// journalAggregate rolls a session's records up by path. Only the writer
// goroutine touches it while a session runs; after Close it is stable, and the
// fold reads it instead of parsing the journal again.
type journalAggregate struct {
	paths   map[string]*usage
	first   map[string]int
	order   []string
	dirty   map[string]struct{}
	next    int
	reads   int64
	fetched int64
}

// newJournalAggregate returns an empty aggregate.
func newJournalAggregate() *journalAggregate {
	return &journalAggregate{
		paths: make(map[string]*usage),
		first: make(map[string]int),
		dirty: make(map[string]struct{}),
	}
}

// add folds one record into the aggregate. Operations the model never reads
// (stat, list, open) are dropped: keeping them would only make the journal
// larger without changing what a fold learns.
func (a *journalAggregate) add(record Record) {
	if record.Err != "" {
		return
	}
	isRead := record.Op == "read" || record.Op == "readat"
	isWrite := record.Op == "write" || record.Op == "truncate" || record.Op == "create"
	if !isRead && !isWrite {
		return
	}
	entry := a.paths[record.Path]
	if entry == nil {
		entry = &usage{blocks: make(map[uint32]int)}
		a.paths[record.Path] = entry
	}
	if isRead {
		// The ordinal follows the first read, not the first touch, so the
		// affinity order matches the one a raw journal would produce.
		if _, ok := a.first[record.Path]; !ok {
			a.first[record.Path] = a.next
			a.next++
			// Appending here keeps the first-read order without a sort at
			// Close, which on a bulk session would move tens of thousands of
			// path strings.
			a.order = append(a.order, record.Path)
		}
		entry.read = true
		entry.reads++
		entry.fetched += record.BytesFetched
		a.reads++
		a.fetched += record.BytesFetched
		for _, block := range record.Blocks {
			entry.blocks[block]++
		}
	} else {
		entry.written = true
	}
	a.dirty[record.Path] = struct{}{}
}

// flush writes the paths that changed since the last flush.
func (a *journalAggregate) flush(encoder *json.Encoder) error {
	for path := range a.dirty {
		entry := a.paths[path]
		line := journalUsage{
			V:            JournalVersion,
			Kind:         "usage",
			Path:         path,
			First:        a.first[path],
			Reads:        entry.reads,
			BytesFetched: entry.fetched,
			Written:      entry.written,
			Blocks:       topBlockCounts(entry.blocks, 64),
		}
		if err := encoder.Encode(line); err != nil {
			return err
		}
		delete(a.dirty, path)
	}
	return nil
}

// summary returns the aggregate as the summary a fold consumes. It shares the
// per-path maps and the first-read slice, so callers must not modify them.
func (a *journalAggregate) summary(journal string) sessionSummary {
	return sessionSummary{journal: journal, paths: a.paths, reads: a.reads, fetched: a.fetched, firstReads: a.order}
}

// topBlockCounts returns the n most frequently read blocks with their counts,
// ascending by index. It bounds one path line to the blocks a fold can use.
func topBlockCounts(counts map[uint32]int, n int) []journalBlock {
	if len(counts) == 0 {
		return nil
	}
	blocks := make([]journalBlock, 0, len(counts))
	for index, count := range counts {
		blocks = append(blocks, journalBlock{Index: index, Count: count})
	}
	slices.SortFunc(blocks, func(a, b journalBlock) int {
		if order := cmp.Compare(b.Count, a.Count); order != 0 {
			return order
		}
		return cmp.Compare(a.Index, b.Index)
	})
	if len(blocks) > n {
		blocks = blocks[:n]
	}
	slices.SortFunc(blocks, func(a, b journalBlock) int { return cmp.Compare(a.Index, b.Index) })
	return blocks
}

// SessionID returns the session this recorder belongs to.
func (r *Recorder) SessionID() string { return r.cfg.SessionID }

// ObservedRecordCount returns how many records were written.
func (r *Recorder) ObservedRecordCount() int64 { return r.records.Load() }

// Observe implements vfs.Observer.
func (r *Recorder) Observe(ev vfs.Event) {
	if r == nil || r.closed.Load() {
		return
	}
	r.ops.Add(1)
	isRead := ev.Op == vfs.OpRead || ev.Op == vfs.OpReadAt
	// io.EOF is how a reader reports the end of a file, not a failure: a short
	// read that returned bytes succeeded, and a read that returned none simply
	// reached the end.
	atEOF := isRead && errors.Is(ev.Err, io.EOF)
	if isRead {
		r.reads.Add(1)
		r.requested.Add(ev.Length)
		r.fetched.Add(ev.BytesFetched)
		if (ev.Err == nil || atEOF) && ev.Length > 0 {
			now := r.cfg.Now().UnixNano()
			r.firstRead.CompareAndSwap(0, now)
			r.lastRead.Store(now)
		}
		// A read that asked for bytes and fetched none was served by the
		// cache; an empty read or a probe at the end of a file says nothing
		// about the cache and is not counted.
		if (ev.Err == nil || atEOF) && ev.BytesFetched == 0 && ev.Length > 0 {
			r.hits.Add(1)
		}
	}
	if r.layout.root == "" {
		return
	}
	if r.records.Load() >= int64(r.cfg.MaxRecords) {
		r.dropped.Add(1)
		return
	}
	record := Record{
		V:            RecordVersion,
		SessionID:    r.cfg.SessionID,
		WorkspaceID:  r.cfg.WorkspaceID,
		SnapshotID:   r.cfg.SnapshotID,
		Seq:          r.seq.Add(1),
		TSUnixNano:   r.cfg.Now().UnixNano(),
		Op:           string(ev.Op),
		Path:         ev.Path,
		Offset:       ev.Offset,
		Length:       ev.Length,
		BytesFetched: ev.BytesFetched,
		CacheHit:     ev.CacheHit,
		DurationUs:   ev.Duration.Microseconds(),
	}
	if len(ev.Blocks) > 0 {
		record.Blocks = append([]uint32(nil), ev.Blocks...)
	}
	if ev.Err != nil && !atEOF {
		record.Err = ev.Err.Error()
	}
	select {
	case r.queue <- record:
		r.records.Add(1)
	default:
		r.dropped.Add(1)
	}
}

// writeLoop rolls records up by path and appends the changed paths on a timer.
// The journal therefore grows with the number of paths a session touches, not
// with the number of events, which is what keeps a bulk scan's journal small.
func (r *Recorder) writeLoop(file *os.File) {
	defer file.Close()
	writer := bufio.NewWriterSize(file, 64<<10)
	ticker := time.NewTicker(journalFlushInterval)
	defer ticker.Stop()
	encoder := json.NewEncoder(writer)
	aggregate := r.agg
	flush := func() {
		// A failed journal write must not fail the session; the counters the
		// caller sees come from memory, not from the file.
		_ = aggregate.flush(encoder)
		_ = writer.Flush()
	}
	for {
		select {
		case record, ok := <-r.queue:
			if !ok {
				flush()
				return
			}
			aggregate.add(record)
		case <-ticker.C:
			flush()
		}
	}
}

// Counters returns the session counters.
func (r *Recorder) Counters() SessionCounters {
	counters := SessionCounters{
		Ops:            r.ops.Load(),
		Reads:          r.reads.Load(),
		Hits:           r.hits.Load(),
		BytesRequested: r.requested.Load(),
		BytesFetched:   r.fetched.Load(),
		RecordsDropped: r.dropped.Load(),
	}
	if first := r.firstRead.Load(); first > 0 {
		counters.FirstReadAt = time.Unix(0, first)
	}
	if last := r.lastRead.Load(); last > 0 {
		counters.LastReadAt = time.Unix(0, last)
	}
	if r.layout.root != "" {
		counters.JournalPath = r.layout.journalPath(r.cfg.SessionID)
	}
	return counters
}

// StartedAt returns when the session began.
func (r *Recorder) StartedAt() time.Time { return r.start }

// Close flushes the journal and writes the session metrics file.
func (r *Recorder) Close() error {
	if r == nil || r.closed.Swap(true) {
		return nil
	}
	if r.layout.root != "" {
		close(r.queue)
		r.wg.Wait()
	}
	return nil
}

// StateDir returns the configured state directory.
func (r *Recorder) StateDir() string { return r.cfg.StateDir }

// JournalPath returns where this session's journal lives.
func (r *Recorder) JournalPath() string {
	if r.layout.root == "" {
		return ""
	}
	return r.layout.journalPath(r.cfg.SessionID)
}

// readJournal reads a journal, skipping lines that do not parse. A process
// killed mid-write leaves a torn last line; a truncated journal is data loss,
// not a reason to abandon the model.
func readJournal(path string) ([]Record, int, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer file.Close()
	var (
		records []Record
		bad     int
	)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		record := Record{}
		if err := json.Unmarshal(line, &record); err != nil {
			bad++
			continue
		}
		if record.V != RecordVersion {
			bad++
			continue
		}
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil {
		return records, bad, err
	}
	return records, bad, nil
}

// listJournals returns the journal files of a workspace, sorted by name.
func (l stateLayout) listJournals() ([]string, error) {
	entries, err := os.ReadDir(l.journalDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		paths = append(paths, filepath.Join(l.journalDir(), entry.Name()))
	}
	return paths, nil
}

var _ vfs.Observer = (*Recorder)(nil)

var _ = context.Background
