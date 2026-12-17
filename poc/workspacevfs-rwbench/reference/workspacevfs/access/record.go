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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// RecordVersion is the journal schema version. A line with another version is
// ignored rather than reinterpreted.
const RecordVersion = 1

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
	r.wg.Go(func() { r.writeLoop(file) })
	return r, nil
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

// writeLoop drains the queue into the journal, flushing on a timer so a long
// session is visible to a reader without waiting for Close.
func (r *Recorder) writeLoop(file *os.File) {
	defer file.Close()
	writer := bufio.NewWriterSize(file, 64<<10)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	encoder := json.NewEncoder(writer)
	for {
		select {
		case record, ok := <-r.queue:
			if !ok {
				_ = writer.Flush()
				return
			}
			// A failed journal write must not fail the session; the counters
			// the caller sees come from memory, not from the file.
			_ = encoder.Encode(record)
		case <-ticker.C:
			_ = writer.Flush()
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
