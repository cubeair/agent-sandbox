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
	"fmt"
	"io"
	"os"
	"slices"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// byteRange is a half-open byte interval [start, end).
type byteRange struct {
	start int64
	end   int64
}

// addRange inserts [start, end) into a sorted, disjoint range list, merging
// overlapping or adjacent ranges.
func addRange(ranges []byteRange, start, end int64) []byteRange {
	if end <= start {
		return ranges
	}
	merged := make([]byteRange, 0, len(ranges)+1)
	inserted := false
	for _, r := range ranges {
		if r.end < start {
			merged = append(merged, r)
			continue
		}
		if r.start > end {
			if !inserted {
				merged = append(merged, byteRange{start: start, end: end})
				inserted = true
			}
			merged = append(merged, r)
			continue
		}
		start = min(start, r.start)
		end = max(end, r.end)
	}
	if !inserted {
		merged = append(merged, byteRange{start: start, end: end})
	}
	slices.SortFunc(merged, func(a, b byteRange) int { return int(a.start - b.start) })
	return merged
}

// clipRanges drops the part of every range at or past limit.
func clipRanges(ranges []byteRange, limit int64) []byteRange {
	out := make([]byteRange, 0, len(ranges))
	for _, r := range ranges {
		if r.start >= limit {
			continue
		}
		if r.end > limit {
			r.end = limit
		}
		out = append(out, r)
	}
	return out
}

// overlapsRange reports whether any written range intersects [start, end).
func overlapsRange(ranges []byteRange, start, end int64) bool {
	for _, r := range ranges {
		if r.start < end && r.end > start {
			return true
		}
	}
	return false
}

// isCOW reports whether the node carries a sparse overlay over base chunks.
func (n *node) isCOW() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cow
}

// prepareWrite makes n writable. A node that already has a spool file is left
// alone. A base file starts a chunk-level copy-on-write overlay: the base chunk
// list is recorded and an empty spool file holds only the bytes written later.
func (f *FS) prepareWrite(ctx context.Context, n *node) error {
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
	if err := createSpoolFile(spoolPath); err != nil {
		return err
	}
	n.mu.Lock()
	n.cow = true
	n.cowBase = append([]format.Chunk(nil), chunks...)
	n.cowBaseSize = size
	n.spooled = true
	n.spoolPath = spoolPath
	n.size = size
	n.mu.Unlock()
	return nil
}

// readCowAt serves a read from a COW file: written ranges come from the spool
// file and the rest from the immutable base chunks. Only base chunks covering
// unwritten bytes of the requested range are fetched.
func (f *FS) readCowAt(ctx context.Context, n *node, p []byte, off int64) (int, ReadStat, error) {
	var stat ReadStat
	if len(p) == 0 {
		return 0, stat, nil
	}
	n.mu.Lock()
	size := n.size
	spoolPath := n.spoolPath
	ranges := append([]byteRange(nil), n.written...)
	base := append([]format.Chunk(nil), n.cowBase...)
	baseSize := n.cowBaseSize
	n.mu.Unlock()
	if off < 0 {
		return 0, stat, fmt.Errorf("%w: negative offset %d", format.ErrInvalidRange, off)
	}
	if off >= size {
		return 0, stat, io.EOF
	}
	end := min(off+int64(len(p)), size)
	// Clear the caller's buffer first: holes beyond the base file and outside
	// written ranges are zeros, not leftover bytes from a previous use.
	clear(p[:end-off])

	var spool *os.File
	defer func() {
		if spool != nil {
			spool.Close()
		}
	}()
	pos := off
	stat.CacheHit = true
	for pos < end {
		// Find the next written range that intersects [pos, end).
		var hit *byteRange
		for i := range ranges {
			if ranges[i].end <= pos {
				continue
			}
			if ranges[i].start >= end {
				break
			}
			hit = &ranges[i]
			break
		}
		segmentEnd := end
		if hit != nil {
			segmentEnd = min(end, hit.start)
		}
		if pos < segmentEnd {
			// Unwritten segment: base content up to baseSize, zeros after it.
			baseEnd := min(segmentEnd, baseSize)
			if pos < baseEnd {
				got, bstat, err := f.readChunksAt(ctx, base, baseSize, p[pos-off:baseEnd-off], pos)
				mergeReadStat(&stat, bstat)
				if got != int(baseEnd-pos) && err != nil && err != io.EOF {
					return int(pos - off), stat, err
				}
			}
			pos = segmentEnd
			continue
		}
		// Written segment: read the intersection of hit and [pos, end) from spool.
		readEnd := min(end, hit.end)
		if spool == nil {
			file, err := os.Open(spoolPath)
			if err != nil {
				return int(pos - off), stat, fmt.Errorf("open spool file: %w", err)
			}
			spool = file
		}
		nread, err := spool.ReadAt(p[pos-off:readEnd-off], pos)
		if nread < int(readEnd-pos) && err != nil && err != io.EOF {
			return int(pos - off), stat, err
		}
		pos = readEnd
	}
	if end-off < int64(len(p)) {
		return int(end - off), stat, io.EOF
	}
	return int(end - off), stat, nil
}

func mergeReadStat(into *ReadStat, from ReadStat) {
	into.BytesFromStore += from.BytesFromStore
	if len(from.Blocks) > 0 {
		into.Blocks = append(into.Blocks, from.Blocks...)
	}
	if !from.CacheHit {
		into.CacheHit = false
	}
}

// chunkCOWFile writes the file object of a COW node. A chunk that still matches
// its base chunk with no written bytes inside it is reused by digest; any other
// chunk is assembled from the base bytes plus spool writes, hashed, and stored.
func (f *FS) chunkCOWFile(ctx context.Context, writer *objectWriter, spoolPath string, size int64, base []format.Chunk, baseSize int64, ranges []byteRange, load func(context.Context, format.Digest) ([]byte, error)) (format.Digest, int64, []format.Chunk, error) {
	spool, err := os.Open(spoolPath)
	if err != nil {
		return "", 0, nil, fmt.Errorf("open spool file: %w", err)
	}
	defer spool.Close()
	layout := f.layout
	count := layout.ChunkCount(size)
	chunks := make([]format.Chunk, 0, count)
	for index := range count {
		start := layout.ChunkOffset(index)
		length := layout.ChunkLength(size, index)
		end := start + length
		if reuse, ok := reusableBaseChunk(layout, base, baseSize, index, start, length, ranges); ok {
			chunks = append(chunks, reuse)
			writer.recordChunks(chunks[len(chunks)-1:])
			continue
		}
		buf := make([]byte, length)
		// Fill from the base file where it exists, then overwrite with spool
		// writes. Only chunks this range touches fetch their base chunk.
		if start < baseSize {
			baseEnd := min(end, baseSize)
			baseCount := layout.ChunkCount(baseSize)
			first := chunkIndexAt(layout, baseSize, start)
			last := chunkIndexAt(layout, baseSize, baseEnd-1)
			for bi := first; bi <= last && bi < len(base) && bi < baseCount; bi++ {
				bOff := layout.ChunkOffset(bi)
				bLen := layout.ChunkLength(baseSize, bi)
				data, err := load(ctx, base[bi].Digest)
				if err != nil {
					return "", 0, nil, mapChunkError(base[bi].Digest, err)
				}
				if int64(len(data)) != base[bi].Size || bLen > base[bi].Size {
					return "", 0, nil, fmt.Errorf("%w: chunk %s is %d bytes, the chunk list says %d", ErrChunkCorrupt, base[bi].Digest, len(data), base[bi].Size)
				}
				from := max(start, bOff)
				to := min(baseEnd, bOff+bLen)
				copy(buf[from-start:to-start], data[from-bOff:to-bOff])
			}
		}
		for _, r := range ranges {
			from := max(start, r.start)
			to := min(end, r.end)
			if to <= from {
				continue
			}
			nread, rerr := spool.ReadAt(buf[from-start:to-start], from)
			if nread < int(to-from) && rerr != nil && rerr != io.EOF {
				return "", 0, nil, fmt.Errorf("read spool range: %w", rerr)
			}
		}
		digest := format.Sum(buf)
		if err := writer.putObjectFast(ctx, digest, buf); err != nil {
			return "", 0, nil, err
		}
		chunk := format.Chunk{Digest: digest, Size: length}
		writer.recordChunks([]format.Chunk{chunk})
		chunks = append(chunks, chunk)
	}
	object := &format.FileObject{Format: format.FileFormat, Size: size, Chunks: chunks}
	digest, err := object.Digest()
	if err != nil {
		return "", 0, nil, err
	}
	data, err := object.Marshal()
	if err != nil {
		return "", 0, nil, err
	}
	if err := writer.putMetaObjectFast(ctx, digest, data); err != nil {
		return "", 0, nil, err
	}
	return digest, size, chunks, nil
}

// reusableBaseChunk reports whether chunk index of the new file is identical
// to the same-position base chunk and no write touched it.
func reusableBaseChunk(layout format.Layout, base []format.Chunk, baseSize int64, index int, start, length int64, ranges []byteRange) (format.Chunk, bool) {
	if index >= len(base) || start+length > baseSize {
		return format.Chunk{}, false
	}
	if layout.ChunkOffset(index) != start || layout.ChunkLength(baseSize, index) != length {
		return format.Chunk{}, false
	}
	if base[index].Size != length || overlapsRange(ranges, start, start+length) {
		return format.Chunk{}, false
	}
	return base[index], true
}

// chunkIndexAt returns the index of the chunk that holds off in a file of size.
func chunkIndexAt(layout format.Layout, size, off int64) int {
	if layout.ChunkCount(size) <= 1 {
		return 0
	}
	return int(off / layout.ChunkSize)
}
