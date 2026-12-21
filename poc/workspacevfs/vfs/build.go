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
	"path"
	"path/filepath"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// BuildOptions describes one snapshot build from a directory.
type BuildOptions struct {
	// Layout selects the chunking rules. Defaults to format.DefaultLayout.
	Layout format.Layout

	// IgnoreMTime stores a zero modification time for every entry, which makes
	// two trees with the same content but different timestamps share a
	// snapshot ID.
	IgnoreMTime bool

	// Exclude lists path.Match patterns against slash-separated relative
	// paths. A matching directory is skipped with its subtree.
	Exclude []string

	// Source records where the snapshot came from. It is metadata only.
	Source string

	// Parent records the snapshot this one was derived from, if any. It is
	// metadata only and never changes the snapshot ID.
	Parent format.Digest

	// ToolVersion is recorded in the snapshot metadata.
	ToolVersion string
}

// BuildResult reports what a build wrote and how much it shared with objects
// already in the store.
type BuildResult struct {
	ID            format.Digest
	Stats         format.Stats
	NewObjects    int
	NewBytes      int64
	ReusedObjects int
	ReusedBytes   int64
	MetaBytes     int64
	Duration      time.Duration
}

// Build writes a snapshot of source into the store.
//
// The tree is walked in sorted order and every object is encoded canonically,
// so building the same directory twice produces the same snapshot ID. Objects
// that already exist are not written again; the result reports how much was new
// and how much was shared.
func Build(ctx context.Context, snapshots store.SnapshotStore, objects store.Store, source string, opts BuildOptions) (BuildResult, error) {
	start := time.Now()
	if source == "" {
		return BuildResult{}, errors.New("source directory is required")
	}
	info, err := os.Stat(source)
	if err != nil {
		return BuildResult{}, fmt.Errorf("source directory: %w", err)
	}
	if !info.IsDir() {
		return BuildResult{}, fmt.Errorf("source %s is not a directory", source)
	}
	if opts.Layout == (format.Layout{}) {
		opts.Layout = format.DefaultLayout()
	}
	if err := opts.Layout.Validate(); err != nil {
		return BuildResult{}, err
	}
	writer := newObjectWriter(objects, opts.Layout)
	root, stats, err := buildDirectory(ctx, writer, source, "", opts)
	if err != nil {
		return BuildResult{}, err
	}
	stats = writer.finalize(stats)
	snapshot := &format.Snapshot{
		Format:       format.SnapshotFormat,
		ChunkSize:    opts.Layout.ChunkSize,
		SmallFileMax: opts.Layout.SmallFileMax,
		Compression:  format.CompressionNone,
		Root:         root,
		Stats:        stats,
	}
	id, _, err := snapshots.SaveSnapshot(ctx, snapshot, store.SnapshotMeta{
		Source:      opts.Source,
		Parent:      string(opts.Parent),
		DurationMs:  time.Since(start).Milliseconds(),
		ToolVersion: opts.ToolVersion,
	})
	if err != nil {
		return BuildResult{}, err
	}
	result := BuildResult{
		ID:            id,
		Stats:         stats,
		NewObjects:    writer.newObjects,
		NewBytes:      writer.newBytes,
		ReusedObjects: writer.reusedObjects,
		ReusedBytes:   writer.reusedBytes,
		MetaBytes:     writer.metaBytes,
		Duration:      time.Since(start),
	}
	return result, nil
}

// buildDirectory writes the tree object of one directory and returns its digest
// and the statistics of its subtree.
func buildDirectory(ctx context.Context, writer *objectWriter, absDir, relDir string, opts BuildOptions) (format.Digest, format.Stats, error) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return "", format.Stats{}, fmt.Errorf("read directory %s: %w", absDir, err)
	}
	var (
		stats   format.Stats
		objects []format.Entry
	)
	stats.Dirs = 1
	for _, entry := range entries {
		relPath := joinPath(relDir, entry.Name())
		if excluded(relPath, opts.Exclude) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return "", format.Stats{}, fmt.Errorf("stat %s: %w", relPath, err)
		}
		var modTimeNs int64
		if !opts.IgnoreMTime {
			modTimeNs = info.ModTime().UnixNano()
		}
		item := format.Entry{
			Name:      entry.Name(),
			Mode:      uint32(info.Mode().Perm()),
			ModTimeNs: modTimeNs,
		}
		switch {
		case info.IsDir():
			digest, sub, err := buildDirectory(ctx, writer, filepath.Join(absDir, entry.Name()), relPath, opts)
			if err != nil {
				return "", format.Stats{}, err
			}
			item.Type = format.TypeDir
			item.Digest = digest
			stats.Add(sub)
		case info.Mode().IsRegular():
			digest, size, err := writer.chunkFile(ctx, filepath.Join(absDir, entry.Name()), info.Size())
			if err != nil {
				return "", format.Stats{}, fmt.Errorf("chunk %s: %w", relPath, err)
			}
			item.Type = format.TypeFile
			item.Digest = digest
			item.Size = size
			stats.Files++
			stats.Bytes += size
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(filepath.Join(absDir, entry.Name()))
			if err != nil {
				return "", format.Stats{}, fmt.Errorf("read symlink %s: %w", relPath, err)
			}
			item.Type = format.TypeSymlink
			item.Target = target
			item.Mode = 0
			stats.Symlinks++
		default:
			return "", format.Stats{}, fmt.Errorf("%w: %s is a %s", ErrUnsupported, relPath, info.Mode().Type())
		}
		objects = append(objects, item)
	}
	tree := format.NewTree(objects)
	digest, err := tree.Digest()
	if err != nil {
		return "", format.Stats{}, err
	}
	data, err := tree.Marshal()
	if err != nil {
		return "", format.Stats{}, err
	}
	if err := writer.putMetaObject(ctx, digest, data); err != nil {
		return "", format.Stats{}, err
	}
	return digest, stats, nil
}

// excluded reports whether a relative path matches one of the patterns.
func excluded(rel string, patterns []string) bool {
	for _, pattern := range patterns {
		if ok, err := path.Match(pattern, rel); err == nil && ok {
			return true
		}
	}
	return false
}

// objectWriter writes objects and records how much was new.
type objectWriter struct {
	objects       store.Store
	layout        format.Layout
	buffer        []byte
	newObjects    int
	newBytes      int64
	reusedObjects int
	reusedBytes   int64
	metaBytes     int64
	chunkSet      map[format.Digest]int64
}

// newObjectWriter returns a writer that reuses one chunk buffer across files.
func newObjectWriter(objects store.Store, layout format.Layout) *objectWriter {
	return &objectWriter{
		objects:  objects,
		layout:   layout,
		buffer:   make([]byte, min(layout.ChunkSize, 1<<20)),
		chunkSet: make(map[format.Digest]int64),
	}
}

// putObject writes one object unless it is already present.
func (w *objectWriter) putObject(ctx context.Context, digest format.Digest, data []byte) error {
	created, err := w.objects.Put(ctx, digest, data)
	if err != nil {
		return fmt.Errorf("store object %s: %w", digest, err)
	}
	if created {
		w.newObjects++
		w.newBytes += int64(len(data))
	} else {
		w.reusedObjects++
		w.reusedBytes += int64(len(data))
	}
	return nil
}

// putMetaObject writes a tree or file object and charges its bytes to the
// metadata total. Chunks go through putObject directly, so content is never
// counted as metadata.
func (w *objectWriter) putMetaObject(ctx context.Context, digest format.Digest, data []byte) error {
	w.metaBytes += int64(len(data))
	return w.putObject(ctx, digest, data)
}

// recordChunks adds an already written file's chunks to the statistics. A
// snapshot that reuses a file object has to count its chunks, or the header
// would describe less content than the tree references.
func (w *objectWriter) recordChunks(chunks []format.Chunk) {
	for _, chunk := range chunks {
		if _, ok := w.chunkSet[chunk.Digest]; !ok {
			w.chunkSet[chunk.Digest] = chunk.Size
		}
	}
}

// chunkFile slices one file into chunks, writes the chunks and the file object,
// and returns the file object digest.
func (w *objectWriter) chunkFile(ctx context.Context, filePath string, size int64) (format.Digest, int64, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	return w.chunkReaderAt(ctx, file, size)
}

// chunkReaderAt slices the content behind r into chunks. It reads sequentially:
// a snapshot build is bounded by hashing and writing anyway, and sequential
// reads let the operating system read ahead.
func (w *objectWriter) chunkReaderAt(ctx context.Context, r io.ReaderAt, size int64) (format.Digest, int64, error) {
	count := w.layout.ChunkCount(size)
	chunks := make([]format.Chunk, 0, count)
	var offset int64
	for index := range count {
		length := w.layout.ChunkLength(size, index)
		var buf []byte
		if length <= int64(cap(w.buffer)) {
			buf = w.buffer[:length]
		} else {
			buf = make([]byte, length)
		}
		n, err := r.ReadAt(buf, offset)
		if err != nil && (!errors.Is(err, io.EOF) || int64(n) != length) {
			return "", 0, fmt.Errorf("read at %d: %w", offset, err)
		}
		chunk := buf[:n]
		digest := format.Sum(chunk)
		if err := w.putObject(ctx, digest, chunk); err != nil {
			return "", 0, err
		}
		if _, ok := w.chunkSet[digest]; !ok {
			w.chunkSet[digest] = int64(n)
		}
		chunks = append(chunks, format.Chunk{Digest: digest, Size: int64(n)})
		offset += int64(n)
	}
	object := &format.FileObject{Format: format.FileFormat, Size: size, Chunks: chunks}
	digest, err := object.Digest()
	if err != nil {
		return "", 0, err
	}
	data, err := object.Marshal()
	if err != nil {
		return "", 0, err
	}
	if err := w.putMetaObject(ctx, digest, data); err != nil {
		return "", 0, err
	}
	return digest, size, nil
}

// finalize fills in the chunk statistics from the unique chunks written.
func (w *objectWriter) finalize(stats format.Stats) format.Stats {
	stats.Chunks = len(w.chunkSet)
	for _, size := range w.chunkSet {
		stats.ChunkBytes += size
	}
	return stats
}
