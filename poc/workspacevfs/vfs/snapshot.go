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

package vfs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// SnapshotResult reports what writing the overlay cost and how much of it the
// store already had.
type SnapshotResult struct {
	ID            format.Digest
	Stats         format.Stats
	NewObjects    int
	NewBytes      int64
	ReusedObjects int
	ReusedBytes   int64
	MetaBytes     int64
	Duration      time.Duration
}

// Snapshot writes the current tree as a new snapshot.
//
// Unchanged files keep their existing file objects, so a snapshot after a small
// edit shares almost everything with its base and costs the new chunks plus one
// tree object per directory on the edited path.
//
// Snapshot does not copy spool files: it reads them while it chunks them.
// Callers that write concurrently with a snapshot get whatever bytes were
// there, which is the same non-guarantee a live filesystem gives a tar run.
func (f *FS) Snapshot(ctx context.Context) (SnapshotResult, error) {
	start := time.Now()
	if f.writes == nil {
		return SnapshotResult{}, errors.New("vfs: snapshot needs Options.Writes, the store new objects go to")
	}
	if err := ctx.Err(); err != nil {
		return SnapshotResult{}, err
	}
	// Snapshot writes the whole tree, so it needs every directory's entries.
	// Loading them here keeps the write path free of lazy fetches.
	if err := f.loadAllDirs(ctx); err != nil {
		f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
		return SnapshotResult{}, err
	}
	f.mu.RLock()
	writer := newObjectWriter(f.writes, f.layout)
	// Only objects in this snapshot's own parent packs may be reused by
	// reference; the cache is shared across sessions and may know packs from
	// unrelated snapshots that this header will not list.
	if len(f.snapshot.Packs) > 0 {
		members, err := loadPackMembers(ctx, func(ctx context.Context, d format.Digest) ([]byte, error) {
			data, _, err := f.objects.Get(ctx, d)
			return data, err
		}, f.snapshot.Packs)
		if err != nil {
			f.mu.RUnlock()
			f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
			return SnapshotResult{}, err
		}
		writer.packed = func(d format.Digest) bool {
			_, ok := members[d]
			return ok
		}
	}
	root, stats, err := f.snapshotDirectory(ctx, writer, f.root, "")
	f.mu.RUnlock()
	if err != nil {
		f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
		return SnapshotResult{}, err
	}
	stats, packs, err := writer.finalize(ctx, stats)
	if err != nil {
		f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
		return SnapshotResult{}, err
	}
	// Unchanged files keep the file objects they had in the base snapshot,
	// which may live in the base snapshot's packs; a reader of this snapshot
	// needs both sets of packs.
	packs = mergePacks(f.snapshot.Packs, packs)
	snapshot := &format.Snapshot{
		Format:       format.SnapshotFormatV2,
		ChunkSize:    f.layout.ChunkSize,
		SmallFileMax: f.layout.SmallFileMax,
		Compression:  format.CompressionNone,
		Root:         root,
		Stats:        stats,
		Packs:        packs,
	}
	id, _, err := f.snaps.SaveSnapshot(ctx, snapshot, store.SnapshotMeta{
		Source:     "overlay of " + string(f.id),
		Parent:     string(f.id),
		DurationMs: time.Since(start).Milliseconds(),
	})
	if err != nil {
		f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
		return SnapshotResult{}, err
	}
	result := SnapshotResult{
		ID:            id,
		Stats:         stats,
		NewObjects:    writer.newObjects,
		NewBytes:      writer.newBytes,
		ReusedObjects: writer.reusedObjects,
		ReusedBytes:   writer.reusedBytes,
		MetaBytes:     writer.metaBytes,
		Duration:      time.Since(start),
	}
	f.emit(Event{Op: OpSnapshot, Duration: result.Duration})
	return result, nil
}

// snapshotDirectory writes one directory of the live tree. The caller holds
// f.mu for reading, so the structure cannot change underneath. rel is the
// directory's path relative to the volume root ("" for the root).
func (f *FS) snapshotDirectory(ctx context.Context, writer *objectWriter, n *node, rel string) (format.Digest, format.Stats, error) {
	names := make([]string, 0, len(n.children))
	for name, child := range n.children {
		if child.removed {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	stats := format.Stats{Dirs: 1}
	entries := make([]format.Entry, 0, len(names))
	for _, name := range names {
		child := n.children[name]
		child.mu.Lock()
		kind := child.kind
		mode := child.mode
		mtime := child.mtime
		target := child.target
		size := child.size
		digest := child.digest
		spooled := child.spooled
		spoolPath := child.spoolPath
		cow := child.cow
		cowBase := append([]format.Chunk(nil), child.cowBase...)
		cowBaseSize := child.cowBaseSize
		cowWritten := append([]byteRange(nil), child.written...)
		child.mu.Unlock()

		childRel := name
		if rel != "" {
			childRel = rel + "/" + name
		}
		if f.snapshotSkip != nil && f.snapshotSkip(childRel, kind == KindDir) {
			continue
		}

		entry := format.Entry{
			Name:      name,
			Mode:      uint32(mode),
			ModTimeNs: mtime.UnixNano(),
			Target:    target,
		}
		switch kind {
		case KindDir:
			sub, subStats, err := f.snapshotDirectory(ctx, writer, child, childRel)
			if err != nil {
				return "", format.Stats{}, err
			}
			entry.Type = format.TypeDir
			entry.Digest = sub
			stats.Add(subStats)
		case KindSymlink:
			entry.Type = format.TypeSymlink
			entry.Mode = 0
			stats.Symlinks++
		default:
			entry.Type = format.TypeFile
			entry.Size = size
			if spooled {
				var (
					newDigest format.Digest
					written   int64
					err       error
				)
				if cow {
					newDigest, written, err = f.chunkCOWFile(ctx, writer, spoolPath, size, cowBase, cowBaseSize, cowWritten, func(ctx context.Context, digest format.Digest) ([]byte, error) {
						data, _, err := f.objects.Get(ctx, digest)
						return data, err
					})
				} else {
					newDigest, written, err = writer.chunkFile(ctx, spoolPath, size)
				}
				if err != nil {
					return "", format.Stats{}, fmt.Errorf("chunk %s: %w", name, err)
				}
				entry.Digest = newDigest
				entry.Size = written
			} else {
				if !digest.Valid() {
					return "", format.Stats{}, fmt.Errorf("%w: file %s has no content address", ErrCorruptManifest, name)
				}
				entry.Digest = digest
				chunks, _, err := f.fileChunks(ctx, child)
				if err != nil {
					return "", format.Stats{}, err
				}
				writer.recordChunks(chunks)
			}
			stats.Files++
			stats.Bytes += entry.Size
		}
		entries = append(entries, entry)
	}
	tree := format.NewTree(entries)
	digest, err := tree.Digest()
	if err != nil {
		return "", format.Stats{}, err
	}
	data, err := tree.Marshal()
	if err != nil {
		return "", format.Stats{}, err
	}
	if err := writer.putObject(ctx, digest, data); err != nil {
		return "", format.Stats{}, err
	}
	return digest, stats, nil
}
