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
	"io"
	"os"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// fileChunks returns the chunk list and size of a file node.
//
// The file object is loaded on first use, so opening a snapshot or statting a
// file never reads the metadata of files nobody asked for. Hydrated files have
// no chunk list until the next snapshot; their content lives in the spool.
func (f *FS) fileChunks(ctx context.Context, n *node) ([]format.Chunk, int64, error) {
	n.mu.Lock()
	spooled := n.spooled
	digest := n.digest
	size := n.size
	n.mu.Unlock()
	if spooled {
		return nil, size, nil
	}

	n.chunkMu.Lock()
	defer n.chunkMu.Unlock()
	if n.chunksLoaded {
		return n.chunks, size, nil
	}
	data, err := f.loadMeta(ctx, digest, "file")
	if err != nil {
		return nil, 0, err
	}
	object, err := format.DecodeFileObject(data, f.layout)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: file object %s: %w", ErrCorruptManifest, digest, err)
	}
	// The tree size and the file object have to agree. Reads size the chunk range
	// from the node, so a file object that is shorter than its entry would make
	// the range point past the chunk list.
	if object.Size != size {
		return nil, 0, fmt.Errorf("%w: file object %s is %d bytes, its entry says %d", ErrCorruptManifest, digest, object.Size, size)
	}
	n.chunks = object.Chunks
	n.chunksLoaded = true
	return object.Chunks, object.Size, nil
}

// readBaseAt serves a read from the immutable chunks of the snapshot.
//
// Only the chunks covering the requested range are fetched. A short read means
// the range ran past the end of the file; a failed chunk fetch is an error, never
// a short read, because a caller that sees n < len(p) without an error would
// treat missing bytes as file content.
func (f *FS) readBaseAt(ctx context.Context, n *node, p []byte, off int64) (int, ReadStat, error) {
	var stat ReadStat
	chunks, size, err := f.fileChunks(ctx, n)
	if err != nil {
		return 0, stat, err
	}
	if off < 0 {
		return 0, stat, fmt.Errorf("%w: negative offset %d", format.ErrInvalidRange, off)
	}
	// io.ReaderAt reports io.EOF at and past the end of the file. Returning
	// (0, nil) there makes io.Copy and io.ReadFull spin.
	if len(p) == 0 {
		return 0, stat, nil
	}
	if off >= size {
		return 0, stat, io.EOF
	}
	first, last, err := f.layout.ChunkRange(size, off, int64(len(p)))
	if err != nil {
		return 0, stat, err
	}
	if last < first {
		return 0, stat, nil
	}
	if last >= len(chunks) {
		return 0, stat, fmt.Errorf("%w: %d byte read at %d needs chunk %d, the file object has %d", ErrCorruptManifest, len(p), off, last, len(chunks))
	}
	stat.CacheHit = true
	var copied int
	for index := first; index <= last; index++ {
		chunk := chunks[index]
		data, fetched, err := f.objects.Get(ctx, chunk.Digest)
		if err != nil {
			return copied, stat, mapChunkError(chunk.Digest, err)
		}
		if int64(len(data)) != chunk.Size {
			return copied, stat, fmt.Errorf("%w: chunk %s is %d bytes, the chunk list says %d", ErrChunkCorrupt, chunk.Digest, len(data), chunk.Size)
		}
		if fetched {
			stat.BytesFromStore += int64(len(data))
			stat.Blocks = append(stat.Blocks, uint32(index))
			stat.CacheHit = false
		}
		chunkStart := f.layout.ChunkOffset(index)
		from := max(off, chunkStart) - chunkStart
		to := min(off+int64(len(p)), chunkStart+int64(len(data))) - chunkStart
		if to <= from {
			continue
		}
		copied += copy(p[chunkStart+from-off:chunkStart+to-off], data[from:to])
	}
	if copied < len(p) {
		return copied, stat, io.EOF
	}
	return copied, stat, nil
}

// mapChunkError turns a store error into the VFS error a caller matches.
func mapChunkError(digest format.Digest, err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%w: chunk %s: %w", ErrChunkMissing, digest, err)
	case errors.Is(err, store.ErrCorruptObject):
		return fmt.Errorf("%w: chunk %s: %w", ErrChunkCorrupt, digest, err)
	default:
		return fmt.Errorf("read chunk %s: %w", digest, err)
	}
}

// hydrate copies a file's content into the spool so it can be modified. Chunks
// are immutable and content addressed, so any partial write would have to build
// a new file anyway; doing it once up front keeps the write path simple and
// correct.
//
// The whole-file copy is the write amplification this design accepts. It is
// measured in the benchmark for the large-asset workload and documented as the
// first thing to improve if writes to large files turn out to matter.
func (f *FS) hydrate(ctx context.Context, n *node) error {
	n.hydrateMu.Lock()
	defer n.hydrateMu.Unlock()

	n.mu.Lock()
	if n.spooled {
		n.mu.Unlock()
		return nil
	}
	if f.readOnly {
		n.mu.Unlock()
		return ErrReadOnly
	}
	n.mu.Unlock()

	chunks, size, err := f.fileChunks(ctx, n)
	if err != nil {
		return err
	}
	spoolPath := f.spoolFile(n.seq)
	tmp := spoolPath + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create spool file: %w", err)
	}
	writeErr := f.copyChunks(ctx, out, chunks)
	closeErr := out.Close()
	if writeErr != nil {
		os.Remove(tmp)
		return writeErr
	}
	if closeErr != nil {
		os.Remove(tmp)
		return fmt.Errorf("close spool file: %w", closeErr)
	}
	if err := os.Rename(tmp, spoolPath); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("install spool file: %w", err)
	}
	n.mu.Lock()
	n.spooled = true
	n.spoolPath = spoolPath
	n.size = size
	n.mu.Unlock()
	return nil
}

// copyChunks writes every chunk of a file to out at its file offset.
func (f *FS) copyChunks(ctx context.Context, out *os.File, chunks []format.Chunk) error {
	var offset int64
	for _, chunk := range chunks {
		data, _, err := f.objects.Get(ctx, chunk.Digest)
		if err != nil {
			return mapChunkError(chunk.Digest, err)
		}
		if int64(len(data)) != chunk.Size {
			return fmt.Errorf("%w: chunk %s is %d bytes, the chunk list says %d", ErrChunkCorrupt, chunk.Digest, len(data), chunk.Size)
		}
		if _, err := out.WriteAt(data, offset); err != nil {
			return fmt.Errorf("write spool file: %w", err)
		}
		offset += chunk.Size
	}
	return nil
}

// Prefetch pulls a whole file into the cache without reading it. A failure is
// reported to the caller so it can be counted; a foreground read never depends
// on it.
func (f *FS) Prefetch(ctx context.Context, p string) error {
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return err
	}
	if n.kind != KindFile {
		return fmt.Errorf("%w: %s is a %s", ErrNotFile, rel, kindName(n.kind))
	}
	chunks, _, err := f.fileChunks(ctx, n)
	if err != nil {
		return err
	}
	for _, chunk := range chunks {
		// A chunk already in L1 or L2 needs no work. Skipping it makes a
		// repeated prefetch idempotent instead of re-reading and re-verifying
		// every byte the previous session put in the cache.
		if f.objects.Contains(chunk.Digest) {
			continue
		}
		if _, _, err := f.objects.Get(ctx, chunk.Digest); err != nil {
			return mapChunkError(chunk.Digest, err)
		}
	}
	return nil
}

// PrefetchBlocks pulls the given chunk indices of a file into the cache.
func (f *FS) PrefetchBlocks(ctx context.Context, p string, blocks []uint32) error {
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return err
	}
	if n.kind != KindFile {
		return fmt.Errorf("%w: %s is a %s", ErrNotFile, rel, kindName(n.kind))
	}
	chunks, _, err := f.fileChunks(ctx, n)
	if err != nil {
		return err
	}
	for _, index := range blocks {
		if int(index) >= len(chunks) {
			return fmt.Errorf("%w: block %d of %s has %d blocks", format.ErrInvalidRange, index, rel, len(chunks))
		}
		if f.objects.Contains(chunks[index].Digest) {
			continue
		}
		if _, _, err := f.objects.Get(ctx, chunks[index].Digest); err != nil {
			return mapChunkError(chunks[index].Digest, err)
		}
	}
	return nil
}

// SetRetention tells the cache to keep the chunks of a file (grade > 0) or to
// stop keeping them (grade 0). Retention only affects which cache entries
// eviction skips; it never changes what a read returns. The context bounds the
// metadata the call may fetch for a path whose directories were never listed.
func (f *FS) SetRetention(ctx context.Context, p string, grade uint8) error {
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	// The tree is lazy: a path whose directories were never listed still has to
	// resolve, and retention is not a reason to reject it.
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return err
	}
	if n.kind != KindFile {
		return fmt.Errorf("%w: %s is a %s", ErrNotFile, rel, kindName(n.kind))
	}
	chunks, _, err := f.fileChunks(ctx, n)
	if err != nil {
		return err
	}
	f.retainedMu.Lock()
	defer f.retainedMu.Unlock()
	for _, chunk := range chunks {
		if grade == 0 {
			delete(f.retained, chunk.Digest)
			continue
		}
		f.retained[chunk.Digest] = struct{}{}
	}
	protected := make(map[format.Digest]struct{}, len(f.retained))
	for digest := range f.retained {
		protected[digest] = struct{}{}
	}
	f.objects.Retain(protected)
	return nil
}

// ErrNotFile reports a path that is not a regular file.
var ErrNotFile = errors.New("not a file")
