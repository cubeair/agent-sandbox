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
	"slices"
	"sync"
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

// mergePacks returns the sorted, deduplicated union of two pack lists.
func mergePacks(first, second []format.Digest) []format.Digest {
	if len(first) == 0 && len(second) == 0 {
		return nil
	}
	merged := make([]format.Digest, 0, len(first)+len(second))
	merged = append(merged, first...)
	merged = append(merged, second...)
	slices.Sort(merged)
	unique := merged[:0]
	for _, pack := range merged {
		if len(unique) == 0 || unique[len(unique)-1] != pack {
			unique = append(unique, pack)
		}
	}
	return unique
}

// loadPackMembers reads the pack objects a parent snapshot references and
// returns the set of member digests, so a child build can reuse them.
func loadPackMembers(ctx context.Context, fetch func(context.Context, format.Digest) ([]byte, error), packs []format.Digest) (map[format.Digest]struct{}, error) {
	members := make(map[format.Digest]struct{})
	for _, digest := range packs {
		data, err := fetch(ctx, digest)
		if err != nil {
			return nil, fmt.Errorf("load pack %s: %w", digest, err)
		}
		pack, err := format.DecodePack(data)
		if err != nil {
			return nil, fmt.Errorf("decode pack %s: %w", digest, err)
		}
		for _, entry := range pack.Entries {
			members[entry.Digest] = struct{}{}
		}
	}
	return members, nil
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
	var parentPacks []format.Digest
	if opts.Parent != "" {
		parent, err := snapshots.LoadSnapshot(ctx, opts.Parent)
		if err != nil {
			return BuildResult{}, fmt.Errorf("load parent snapshot: %w", err)
		}
		parentPacks = parent.Packs
		if len(parentPacks) > 0 {
			members, err := loadPackMembers(ctx, func(ctx context.Context, d format.Digest) ([]byte, error) {
				return objects.Get(ctx, d)
			}, parentPacks)
			if err != nil {
				return BuildResult{}, err
			}
			writer.packed = func(d format.Digest) bool {
				_, ok := members[d]
				return ok
			}
		}
	}
	root, stats, err := buildDirectory(ctx, writer, source, "", opts)
	if err != nil {
		return BuildResult{}, err
	}
	stats, packs, err := writer.finalize(ctx, stats)
	if err != nil {
		return BuildResult{}, err
	}
	packs = mergePacks(parentPacks, packs)
	snapshot := &format.Snapshot{
		Format:       format.SnapshotFormatV2,
		ChunkSize:    opts.Layout.ChunkSize,
		SmallFileMax: opts.Layout.SmallFileMax,
		Compression:  format.CompressionNone,
		Root:         root,
		Stats:        stats,
		Packs:        packs,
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
			digest, size, _, err := writer.chunkFile(ctx, filepath.Join(absDir, entry.Name()), info.Size())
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
	// mu serializes the writer's maps and counters; chunk hashing and reading
	// happen outside the lock so snapshot files can be processed concurrently.
	mu            sync.Mutex
	objects       store.Store
	layout        format.Layout
	seen          map[format.Digest]struct{}
	newObjects    int
	newBytes      int64
	reusedObjects int
	reusedBytes   int64
	metaBytes     int64
	chunkSet      map[format.Digest]int64
	pending       map[format.Digest][]byte
	pendingBytes  int64
	packs         []format.Digest
	// packed lets an overlay snapshot tell whether an object already lives in
	// the base snapshot's packs, so unchanged trees are not wrapped again.
	packed func(format.Digest) bool
}

// newObjectWriter returns a writer that reuses one chunk buffer across files.
func newObjectWriter(objects store.Store, layout format.Layout) *objectWriter {
	return &objectWriter{
		objects:  objects,
		layout:   layout,
		seen:     make(map[format.Digest]struct{}),
		chunkSet: make(map[format.Digest]int64),
		pending:  make(map[format.Digest][]byte),
	}
}

// putObject writes one object unless it is already present. Small objects are
// gathered into pack objects and flushed by finalize, which cuts the number of
// store objects (and CAS requests) for trees, file objects and small chunks.
func (w *objectWriter) putObject(ctx context.Context, digest format.Digest, data []byte) error {
	return w.putObjectCheck(ctx, digest, data, true)
}

// putObjectFast skips the per-object existence stat. Overlay snapshots use it
// for changed content and file objects: unchanged files keep their digest or
// snapshot binding, so checking each new small object against the shared store
// would turn one turn's snapshot into hundreds of synchronous metadata calls.
// Packs are still content-addressed and deduplicated when stored.
func (w *objectWriter) putObjectFast(ctx context.Context, digest format.Digest, data []byte) error {
	return w.putObjectCheck(ctx, digest, data, false)
}

func (w *objectWriter) putObjectCheck(ctx context.Context, digest format.Digest, data []byte, checkExists bool) error {
	if int64(len(data)) <= format.DefaultPackObjectMax {
		w.mu.Lock()
		if _, ok := w.pending[digest]; ok {
			w.mu.Unlock()
			return nil
		}
		if _, ok := w.seen[digest]; ok {
			w.mu.Unlock()
			return nil
		}
		if w.packed != nil && w.packed(digest) {
			w.reusedObjects++
			w.reusedBytes += int64(len(data))
			w.seen[digest] = struct{}{}
			w.mu.Unlock()
			return nil
		}
		w.mu.Unlock()
		if checkExists {
			exists, err := w.hasExisting(ctx, digest)
			if err != nil {
				return fmt.Errorf("check object %s: %w", digest, err)
			}
			if exists {
				w.mu.Lock()
				if _, ok := w.pending[digest]; !ok {
					if _, ok := w.seen[digest]; !ok {
						w.reusedObjects++
						w.reusedBytes += int64(len(data))
						w.seen[digest] = struct{}{}
					}
				}
				w.mu.Unlock()
				return nil
			}
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if _, ok := w.pending[digest]; ok {
			return nil
		}
		if _, ok := w.seen[digest]; ok {
			return nil
		}
		if w.pendingBytes+int64(len(data)) > format.DefaultPackTargetBytes {
			if err := w.flushPackLocked(ctx); err != nil {
				return err
			}
		}
		// The chunk buffer is reused for the next chunk, so keep a copy.
		w.pending[digest] = append([]byte(nil), data...)
		w.pendingBytes += int64(len(data))
		w.seen[digest] = struct{}{}
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	created, err := w.objects.Put(ctx, digest, data)
	if err != nil {
		return fmt.Errorf("store object %s: %w", digest, err)
	}
	w.seen[digest] = struct{}{}
	if created {
		w.newObjects++
		w.newBytes += int64(len(data))
	} else {
		w.reusedObjects++
		w.reusedBytes += int64(len(data))
	}
	return nil
}

// hasExisting checks the destination without asking a remote CAS; a pod
// writing a new snapshot should not spend a network round trip per new object.
func (w *objectWriter) hasExisting(ctx context.Context, digest format.Digest) (bool, error) {
	type localHaser interface {
		HasLocal(context.Context, format.Digest) (bool, error)
	}
	if haser, ok := w.objects.(localHaser); ok {
		return haser.HasLocal(ctx, digest)
	}
	return w.objects.Has(ctx, digest)
}

// flushPack encodes the pending small objects as one pack object. The caller
// holds w.mu.
func (w *objectWriter) flushPackLocked(ctx context.Context) error {
	if len(w.pending) == 0 {
		return nil
	}
	pack := format.NewPack(w.pending)
	data, err := pack.Marshal()
	if err != nil {
		return fmt.Errorf("encode pack: %w", err)
	}
	digest := format.Sum(data)
	created, err := w.objects.Put(ctx, digest, data)
	if err != nil {
		return fmt.Errorf("store pack %s: %w", digest, err)
	}
	if created {
		w.newObjects++
		w.newBytes += int64(len(data))
	} else {
		w.reusedObjects++
		w.reusedBytes += int64(len(data))
	}
	w.seen[digest] = struct{}{}
	w.packs = append(w.packs, digest)
	clear(w.pending)
	w.pendingBytes = 0
	return nil
}

// putMetaObject writes a tree or file object and charges its bytes to the
// metadata total. Chunks go through putObject directly, so content is never
// counted as metadata.
func (w *objectWriter) putMetaObject(ctx context.Context, digest format.Digest, data []byte) error {
	return w.putMetaObjectCheck(ctx, digest, data, true)
}

func (w *objectWriter) putMetaObjectFast(ctx context.Context, digest format.Digest, data []byte) error {
	return w.putMetaObjectCheck(ctx, digest, data, false)
}

func (w *objectWriter) putMetaObjectCheck(ctx context.Context, digest format.Digest, data []byte, checkExists bool) error {
	w.mu.Lock()
	w.metaBytes += int64(len(data))
	w.mu.Unlock()
	return w.putObjectCheck(ctx, digest, data, checkExists)
}

// recordChunks adds an already written file's chunks to the statistics. A
// snapshot that reuses a file object has to count its chunks, or the header
// would describe less content than the tree references.
func (w *objectWriter) recordChunks(chunks []format.Chunk) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, chunk := range chunks {
		if _, ok := w.chunkSet[chunk.Digest]; !ok {
			w.chunkSet[chunk.Digest] = chunk.Size
		}
	}
}

// chunkFile slices one file into chunks, writes the chunks and the file object,
// and returns the file object digest.
func (w *objectWriter) chunkFile(ctx context.Context, filePath string, size int64) (format.Digest, int64, []format.Chunk, error) {
	return w.chunkFileCheck(ctx, filePath, size, true)
}

// chunkFileFast is the snapshot path for overlay files: no per-object
// existence stats on the shared store.
func (w *objectWriter) chunkFileFast(ctx context.Context, filePath string, size int64) (format.Digest, int64, []format.Chunk, error) {
	return w.chunkFileCheck(ctx, filePath, size, false)
}

func (w *objectWriter) chunkFileCheck(ctx context.Context, filePath string, size int64, checkExists bool) (format.Digest, int64, []format.Chunk, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", 0, nil, err
	}
	defer file.Close()
	return w.chunkReaderAtCheck(ctx, file, size, checkExists)
}

// chunkReaderAt slices the content behind r into chunks. It reads sequentially:
// a snapshot build is bounded by hashing and writing anyway, and sequential
// reads let the operating system read ahead.
func (w *objectWriter) chunkReaderAt(ctx context.Context, r io.ReaderAt, size int64) (format.Digest, int64, []format.Chunk, error) {
	return w.chunkReaderAtCheck(ctx, r, size, true)
}

func (w *objectWriter) chunkReaderAtCheck(ctx context.Context, r io.ReaderAt, size int64, checkExists bool) (format.Digest, int64, []format.Chunk, error) {
	count := w.layout.ChunkCount(size)
	chunks := make([]format.Chunk, 0, count)
	buf := make([]byte, min(w.layout.ChunkSize, 1<<20))
	var offset int64
	for index := range count {
		length := w.layout.ChunkLength(size, index)
		if length > int64(cap(buf)) {
			buf = make([]byte, length)
		}
		work := buf[:length]
		n, err := r.ReadAt(work, offset)
		if err != nil && (!errors.Is(err, io.EOF) || int64(n) != length) {
			return "", 0, nil, fmt.Errorf("read at %d: %w", offset, err)
		}
		chunk := work[:n]
		digest := format.Sum(chunk)
		if err := w.putObjectCheck(ctx, digest, chunk, checkExists); err != nil {
			return "", 0, nil, err
		}
		chunks = append(chunks, format.Chunk{Digest: digest, Size: int64(n)})
		w.recordChunks(chunks[len(chunks)-1:])
		offset += int64(n)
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
	if err := w.putMetaObjectCheck(ctx, digest, data, checkExists); err != nil {
		return "", 0, nil, err
	}
	return digest, size, chunks, nil
}

// finalize flushes the last pack, fills in the chunk statistics from the
// unique chunks written, and returns the sorted pack list for the header.
func (w *objectWriter) finalize(ctx context.Context, stats format.Stats) (format.Stats, []format.Digest, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.flushPackLocked(ctx); err != nil {
		return format.Stats{}, nil, err
	}
	slices.Sort(w.packs)
	packs := w.packs[:0]
	for _, pack := range w.packs {
		if len(packs) == 0 || packs[len(packs)-1] != pack {
			packs = append(packs, pack)
		}
	}
	stats.Chunks = len(w.chunkSet)
	for _, size := range w.chunkSet {
		stats.ChunkBytes += size
	}
	return stats, packs, nil
}
