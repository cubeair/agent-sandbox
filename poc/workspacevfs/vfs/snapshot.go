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
	"runtime"
	"slices"
	"sync"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// snapshotBindings collects overlay nodes that were chunked by one snapshot;
// after the snapshot header is committed the bindings let the next snapshot of
// unchanged content reuse the digest instead of reading and hashing the spool
// file again.
type snapshotBindings struct {
	mu      sync.Mutex
	entries []snapshotBinding
}

type snapshotBinding struct {
	node    *node
	gen     uint64
	size    int64
	digest  format.Digest
	chunks  []format.Chunk
}

func (b *snapshotBindings) add(n *node, gen uint64, size int64, digest format.Digest, chunks []format.Chunk) {
	b.mu.Lock()
	b.entries = append(b.entries, snapshotBinding{
		node: n, gen: gen, size: size, digest: digest,
		chunks: append([]format.Chunk(nil), chunks...),
	})
	b.mu.Unlock()
}

func (b *snapshotBindings) apply() {
	for _, entry := range b.entries {
		entry.node.bindSnapshot(entry.gen, entry.size, entry.digest, entry.chunks)
	}
}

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
	bindings := &snapshotBindings{}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}
	root, stats, err := f.snapshotDirectory(ctx, writer, f.root, "", bindings, make(chan struct{}, workers))
	f.mu.RUnlock()
	if err != nil {
		f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
		return SnapshotResult{}, err
	}
	stats, newPacks, err := writer.finalize(ctx, stats)
	if err != nil {
		f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
		return SnapshotResult{}, err
	}
	// Make the new packs readable through this volume's cache before a later
	// turn can reference objects that live in them. A subsequent snapshot in
	// the same mounted session inherits every pack written so far, not only
	// the packs of the snapshot the session originally opened.
	if len(newPacks) > 0 {
		if err := f.objects.AddPacks(ctx, newPacks); err != nil {
			f.emit(Event{Op: OpSnapshot, Duration: time.Since(start), Err: err})
			return SnapshotResult{}, fmt.Errorf("register snapshot packs: %w", err)
		}
	}
	// Unchanged files keep the file objects they had in the base snapshot,
	// which may live in the base snapshot's packs; a reader of this snapshot
	// needs both sets of packs.
	packs := mergePacks(f.snapshot.Packs, newPacks)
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
	bindings.apply()
	f.mu.Lock()
	f.snapshot = snapshot
	f.mu.Unlock()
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

// snapshotChildResult is one directory entry produced either inline or by a
// worker goroutine; results are assembled in sorted name order afterwards.
type snapshotChildResult struct {
	entry   format.Entry
	stats   format.Stats
	include bool
}

// snapshotDirectory writes one directory of the live tree. The caller holds
// f.mu for reading, so the structure cannot change underneath. rel is the
// directory's path relative to the volume root ("" for the root). Overlay files
// are chunked concurrently (bounded by sem) and reused through committed
// snapshot bindings when their content has not changed.
func (f *FS) snapshotDirectory(ctx context.Context, writer *objectWriter, n *node, rel string, bindings *snapshotBindings, sem chan struct{}) (format.Digest, format.Stats, error) {
	names := make([]string, 0, len(n.children))
	for name, child := range n.children {
		if child.removed {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	results := make([]snapshotChildResult, len(names))
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	setErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	for idx, name := range names {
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
		contentGen := child.contentGen
		snapGen := child.snapGen
		snapSize := child.snapSize
		snapDigest := child.snapDigest
		snapChunks := append([]format.Chunk(nil), child.snapChunks...)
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
			sub, subStats, err := f.snapshotDirectory(ctx, writer, child, childRel, bindings, sem)
			if err != nil {
				setErr(err)
				continue
			}
			entry.Type = format.TypeDir
			entry.Digest = sub
			results[idx] = snapshotChildResult{entry: entry, stats: subStats, include: true}
		case KindSymlink:
			entry.Type = format.TypeSymlink
			entry.Mode = 0
			results[idx] = snapshotChildResult{entry: entry, stats: format.Stats{Symlinks: 1}, include: true}
		default:
			entry.Type = format.TypeFile
			entry.Size = size
			if spooled {
				if snapDigest.Valid() && snapGen == contentGen && snapSize == size {
					entry.Digest = snapDigest
					entry.Size = snapSize
					writer.recordChunks(snapChunks)
					results[idx] = snapshotChildResult{entry: entry, stats: format.Stats{Files: 1, Bytes: entry.Size}, include: true}
					continue
				}
				wg.Add(1)
				go func(idx int, child *node, name, spoolPath string, size int64, contentGen uint64, cow bool, cowBase []format.Chunk, cowBaseSize int64, cowWritten []byteRange, entry format.Entry) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					var (
						newDigest format.Digest
						written   int64
						chunks    []format.Chunk
						err       error
					)
					if cow {
						newDigest, written, chunks, err = f.chunkCOWFile(ctx, writer, spoolPath, size, cowBase, cowBaseSize, cowWritten, func(ctx context.Context, digest format.Digest) ([]byte, error) {
							data, _, err := f.objects.Get(ctx, digest)
							return data, err
						})
					} else {
						newDigest, written, chunks, err = writer.chunkFileFast(ctx, spoolPath, size)
					}
					if err != nil {
						setErr(fmt.Errorf("chunk %s: %w", name, err))
						return
					}
					entry.Digest = newDigest
					entry.Size = written
					bindings.add(child, contentGen, size, newDigest, chunks)
					results[idx] = snapshotChildResult{entry: entry, stats: format.Stats{Files: 1, Bytes: written}, include: true}
				}(idx, child, name, spoolPath, size, contentGen, cow, cowBase, cowBaseSize, cowWritten, entry)
				continue
			}
			if !digest.Valid() {
				setErr(fmt.Errorf("%w: file %s has no content address", ErrCorruptManifest, name))
				continue
			}
			entry.Digest = digest
			chunks, _, err := f.fileChunks(ctx, child)
			if err != nil {
				setErr(err)
				continue
			}
			writer.recordChunks(chunks)
			results[idx] = snapshotChildResult{entry: entry, stats: format.Stats{Files: 1, Bytes: entry.Size}, include: true}
		}
	}
	wg.Wait()
	if firstErr != nil {
		return "", format.Stats{}, firstErr
	}

	stats := format.Stats{Dirs: 1}
	entries := make([]format.Entry, 0, len(names))
	for idx := range names {
		r := results[idx]
		if !r.include {
			continue
		}
		entries = append(entries, r.entry)
		stats.Add(r.stats)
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
