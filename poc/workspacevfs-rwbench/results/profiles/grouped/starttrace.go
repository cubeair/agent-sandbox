package access

// This file is a measurement instrument for the profiling round. It is not
// part of the delivered PoC: the benchmark sets WSVFS_START_TRACE to a path and
// each session appends one JSON line with the wall time of every Start phase.
// Timing only; no behaviour changes.

import (
	"encoding/json"
	"os"
	"time"
)

type startTrace struct {
	sessionID string
	mode      string
	at        string
	marks     map[string]int64
	order     []string
	fields    map[string]any
	last      time.Time
}

func newStartTrace(sessionID, mode string) *startTrace {
	if os.Getenv("WSVFS_START_TRACE") == "" {
		return nil
	}
	return &startTrace{
		sessionID: sessionID, mode: mode, at: time.Now().UTC().Format(time.RFC3339Nano),
		marks: make(map[string]int64), fields: make(map[string]any), last: time.Now(),
	}
}

func (t *startTrace) mark(name string) {
	if t == nil {
		return
	}
	now := time.Now()
	t.marks[name] = now.Sub(t.last).Microseconds()
	t.order = append(t.order, name)
	t.last = now
}

func (t *startTrace) set(key string, value any) {
	if t == nil {
		return
	}
	t.fields[key] = value
}

func (t *startTrace) write() {
	if t == nil {
		return
	}
	rec := map[string]any{
		"sessionID": t.sessionID, "mode": t.mode, "at": t.at,
		"marksUs": t.marks, "order": t.order, "fields": t.fields,
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	file, err := os.OpenFile(os.Getenv("WSVFS_START_TRACE"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.Write(append(data, '\n'))
}
