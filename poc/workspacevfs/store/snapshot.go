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

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// snapshotsDir holds one directory per snapshot. A snapshot header is small
// and immutable, so it lives next to the objects rather than inside them: the
// ID is derived from the header, which makes a header stored as an object a
// circular reference.
const snapshotsDir = "snapshots"

// snapshotHeaderName is the file that makes a snapshot directory valid.
const snapshotHeaderName = "snapshot.json"

// snapshotMetaName is the mutable side file: build time, source, and similar
// facts that must not affect the snapshot ID.
const snapshotMetaName = "meta.json"

// SnapshotMeta records how a snapshot was produced. Nothing in it is part of
// the snapshot's identity.
type SnapshotMeta struct {
	CreatedAt   time.Time `json:"createdAt"`
	Source      string    `json:"source,omitempty"`
	Parent      string    `json:"parent,omitempty"`
	DurationMs  int64     `json:"durationMs,omitempty"`
	BuildBytes  int64     `json:"buildBytes,omitempty"`
	ToolVersion string    `json:"toolVersion,omitempty"`
}

// LoadSnapshotMeta reads the mutable side metadata of a snapshot. A snapshot
// written before the side file existed returns a zero value.
func (l *Local) LoadSnapshotMeta(ctx context.Context, id format.Digest) (SnapshotMeta, error) {
	var meta SnapshotMeta
	if err := ctx.Err(); err != nil {
		return meta, err
	}
	data, err := os.ReadFile(filepath.Join(l.root, snapshotsDir, string(id), snapshotMetaName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return meta, nil
		}
		return meta, fmt.Errorf("read snapshot metadata %s: %w", id, err)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("decode snapshot metadata %s: %w", id, err)
	}
	return meta, nil
}

// SnapshotStore keeps snapshot headers. It is separate from Source because a
// header is addressed by content that includes its own identity: the ID is the
// hash of the header, and the header names the root tree.
type SnapshotStore interface {
	// LoadSnapshot returns the header of id.
	LoadSnapshot(ctx context.Context, id format.Digest) (*format.Snapshot, error)

	// SaveSnapshot stores a header and returns its ID. created is false when
	// the header was already present; saving the same snapshot twice is not an
	// error, because the ID is derived from content.
	SaveSnapshot(ctx context.Context, snapshot *format.Snapshot, meta SnapshotMeta) (format.Digest, bool, error)

	// ListSnapshots returns every snapshot ID in the store, sorted.
	ListSnapshots(ctx context.Context) ([]format.Digest, error)
}

// LoadSnapshot reads snapshots/<id>/snapshot.json and validates it.
func (l *Local) LoadSnapshot(ctx context.Context, id format.Digest) (*format.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := l.SnapshotPath(id)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: snapshot %s", ErrNotFound, id)
		}
		return nil, fmt.Errorf("read snapshot %s: %w", id, err)
	}
	snapshot, err := format.DecodeSnapshot(data)
	if err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", id, err)
	}
	// The path is the ID, so a header under the wrong name means the directory
	// was copied or edited by hand. Refuse it instead of serving a snapshot
	// whose identity is a lie.
	derived, err := snapshot.ID()
	if err != nil {
		return nil, err
	}
	if derived != id {
		return nil, fmt.Errorf("%w: snapshot %s contains header %s", format.ErrCorrupt, id, derived)
	}
	return snapshot, nil
}

// SaveSnapshot writes a snapshot header and its metadata.
func (l *Local) SaveSnapshot(ctx context.Context, snapshot *format.Snapshot, meta SnapshotMeta) (format.Digest, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	id, err := snapshot.ID()
	if err != nil {
		return "", false, err
	}
	dir := filepath.Join(l.root, snapshotsDir, string(id))
	headerPath := filepath.Join(dir, snapshotHeaderName)
	if _, err := os.Stat(headerPath); err == nil {
		return id, false, nil
	}
	data, err := snapshot.Marshal()
	if err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false, fmt.Errorf("create snapshot directory: %w", err)
	}
	if err := WriteAtomic(headerPath, data, 0o644); err != nil {
		return "", false, err
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Now().UTC()
	}
	metaData, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return "", false, fmt.Errorf("encode snapshot metadata: %w", err)
	}
	// The meta side file is diagnostic and not part of the snapshot identity:
	// losing its last write never breaks a restore, so skip the fsync that the
	// header needs on the per-turn snapshot hot path.
	if err := WriteAtomicNoSync(filepath.Join(dir, snapshotMetaName), append(metaData, '\n'), 0o644); err != nil {
		return "", false, err
	}
	return id, true, nil
}

// ListSnapshots returns every snapshot ID that has a header.
func (l *Local) ListSnapshots(ctx context.Context) ([]format.Digest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(l.root, snapshotsDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	var ids []format.Digest
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, err := format.ParseDigest(entry.Name())
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(l.root, snapshotsDir, entry.Name(), snapshotHeaderName)); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// SnapshotPath returns the directory of a snapshot.
func (l *Local) SnapshotPath(id format.Digest) string {
	return filepath.Join(l.root, snapshotsDir, string(id), snapshotHeaderName)
}

// MemorySnapshots is an in-memory SnapshotStore for tests.
type MemorySnapshots struct {
	mu    sync.RWMutex
	snaps map[format.Digest]*format.Snapshot
}

// NewMemorySnapshots returns an empty snapshot store.
func NewMemorySnapshots() *MemorySnapshots {
	return &MemorySnapshots{snaps: make(map[format.Digest]*format.Snapshot)}
}

// LoadSnapshot returns a copy of the header of id.
func (m *MemorySnapshots) LoadSnapshot(ctx context.Context, id format.Digest) (*format.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	snapshot, ok := m.snaps[id]
	if !ok {
		return nil, fmt.Errorf("%w: snapshot %s", ErrNotFound, id)
	}
	copied := *snapshot
	copied.Stats = snapshot.Stats
	return &copied, nil
}

// SaveSnapshot stores a header.
func (m *MemorySnapshots) SaveSnapshot(ctx context.Context, snapshot *format.Snapshot, _ SnapshotMeta) (format.Digest, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	id, err := snapshot.ID()
	if err != nil {
		return "", false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.snaps[id]; ok {
		return id, false, nil
	}
	copied := *snapshot
	m.snaps[id] = &copied
	return id, true, nil
}

// ListSnapshots returns every ID, sorted.
func (m *MemorySnapshots) ListSnapshots(ctx context.Context) ([]format.Digest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]format.Digest, 0, len(m.snaps))
	for id := range m.snaps {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}
