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
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// objectDir is the subdirectory of a store that holds chunk and metadata
// objects. Fanning out on the first two hex characters keeps one directory from
// holding tens of thousands of entries, which some filesystems handle poorly.
const objectDir = "objects"

// Local is a content-addressed store in a local directory.
//
// The layout is objects/<first two hex characters>/<digest>. Nothing indexes
// it: the digest is the address, so the directory is the index and a store can
// be inspected, copied, or repaired with ordinary tools.
type Local struct {
	root string

	// compress stores objects as gzip frames under the .z suffix. The digest is
	// still the address of the uncompressed bytes, so a compressed and an
	// uncompressed store are interchangeable on the wire and in the cache.
	compress bool

	// reads and writes count object operations, which lets tests and the
	// benchmark tell a cache hit from a source fetch without instrumenting the
	// filesystem.
	reads  atomic.Int64
	writes atomic.Int64
}

// LocalOptions configures a local store.
type LocalOptions struct {
	// Compress stores each object as an independent gzip frame. Small JSON
	// metadata and repetitive chunks shrink; already-compressed content does
	// not, and the per-object frame bounds decompression to one read.
	Compress bool
}

// OpenLocal opens or creates a store rooted at dir.
func OpenLocal(dir string) (*Local, error) {
	return OpenLocalWithOptions(dir, LocalOptions{})
}

// OpenLocalWithOptions opens or creates a store rooted at dir with options.
func OpenLocalWithOptions(dir string, opts LocalOptions) (*Local, error) {
	if dir == "" {
		return nil, errors.New("store directory is required")
	}
	if err := os.MkdirAll(filepath.Join(dir, objectDir), 0o755); err != nil {
		return nil, fmt.Errorf("create store %s: %w", dir, err)
	}
	return &Local{root: dir, compress: opts.Compress}, nil
}

// Dir returns the store root.
func (l *Local) Dir() string { return l.root }

// Path returns the file that holds d in its uncompressed form.
func (l *Local) Path(d format.Digest) string {
	return filepath.Join(l.root, objectDir, d.Short(2), string(d))
}

// compressedPath returns the file that holds the compressed form of d.
func (l *Local) compressedPath(d format.Digest) string {
	return l.Path(d) + compressedSuffix
}

// compressedSuffix marks an object file whose bytes are a gzip frame. The
// suffix keeps the encoding self-describing without risking a collision with
// raw chunk bytes that happen to start with a magic prefix.
const compressedSuffix = ".z"

// Get reads and verifies one object, decompressing a compressed frame.
func (l *Local) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.reads.Add(1)
	data, compressed, err := l.readObject(d)
	if err != nil {
		return nil, err
	}
	if compressed {
		zr, zerr := gzip.NewReader(bytes.NewReader(data))
		if zerr != nil {
			return nil, fmt.Errorf("%w: object %s: %v", ErrCorruptObject, d, zerr)
		}
		raw, rerr := io.ReadAll(zr)
		closeErr := zr.Close()
		if rerr != nil {
			return nil, fmt.Errorf("%w: object %s: %v", ErrCorruptObject, d, rerr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("%w: object %s: %v", ErrCorruptObject, d, closeErr)
		}
		data = raw
	}
	if got := format.Sum(data); got != d {
		return nil, fmt.Errorf("%w: %s hashes to %s", ErrCorruptObject, d, got)
	}
	return data, nil
}

// readObject reads whichever encoding is on disk, preferring the raw form.
func (l *Local) readObject(d format.Digest) ([]byte, bool, error) {
	data, err := os.ReadFile(l.Path(d))
	if err == nil {
		return data, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("read object %s: %w", d, err)
	}
	compressed, cerr := os.ReadFile(l.compressedPath(d))
	if cerr == nil {
		return compressed, true, nil
	}
	if errors.Is(cerr, os.ErrNotExist) {
		return nil, false, fmt.Errorf("%w: %s", ErrNotFound, d)
	}
	return nil, false, fmt.Errorf("read object %s: %w", d, cerr)
}

// encodeObject returns the bytes to write and whether they are compressed.
func (l *Local) encodeObject(_ format.Digest, data []byte) ([]byte, bool, error) {
	if !l.compress {
		return data, false, nil
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, false, err
	}
	if _, err := zw.Write(data); err != nil {
		return nil, false, err
	}
	if err := zw.Close(); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

// Put writes one object, verifying that data hashes to d.
func (l *Local) Put(ctx context.Context, d format.Digest, data []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if got := format.Sum(data); got != d {
		return false, fmt.Errorf("%w: refusing to store %s under %s", ErrCorruptObject, got, d)
	}
	path := l.Path(d)
	if _, err := os.Stat(path); err == nil {
		return false, nil
	}
	if _, err := os.Stat(l.compressedPath(d)); err == nil {
		return false, nil
	}
	encoded, compressed, err := l.encodeObject(d, data)
	if err != nil {
		return false, err
	}
	if compressed {
		path = l.compressedPath(d)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("create object directory: %w", err)
	}
	l.writes.Add(1)
	if err := writeAtomic(path, encoded, 0o644, false); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return false, fmt.Errorf("%w: %w", ErrNoSpace, err)
		}
		return false, err
	}
	return true, nil
}

// Has reports whether the object is present.
func (l *Local) Has(ctx context.Context, d format.Digest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, path := range []string{l.Path(d), l.compressedPath(d)} {
		info, err := os.Stat(path)
		if err == nil {
			return !info.IsDir(), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// Reads returns how many Get calls the store served.
func (l *Local) Reads() int64 { return l.reads.Load() }

// Writes returns how many objects the store actually wrote.
func (l *Local) Writes() int64 { return l.writes.Load() }

// Memory is a Store held in memory. Tests use it to assert exactly which
// objects a code path read; the benchmark uses it to measure a run that has no
// disk at all.
type Memory struct {
	mu      sync.RWMutex
	objects map[format.Digest][]byte
	gets    atomic.Int64
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{objects: make(map[format.Digest][]byte)}
}

// Get returns a copy of the object so a caller cannot mutate the store.
func (m *Memory) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.gets.Add(1)
	m.mu.RLock()
	data, ok := m.objects[d]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, d)
	}
	return append([]byte(nil), data...), nil
}

// Put stores a copy of data.
func (m *Memory) Put(ctx context.Context, d format.Digest, data []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if got := format.Sum(data); got != d {
		return false, fmt.Errorf("%w: %s does not hash to %s", ErrCorruptObject, d, got)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objects[d]; ok {
		return false, nil
	}
	m.objects[d] = append([]byte(nil), data...)
	return true, nil
}

// Has reports whether the object is present.
func (m *Memory) Has(ctx context.Context, d format.Digest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.objects[d]
	return ok, nil
}

// Gets returns how many Get calls the store served, including misses.
func (m *Memory) Gets() int64 { return m.gets.Load() }

// Len returns how many objects the store holds.
func (m *Memory) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.objects)
}

// Delete removes one object, for tests that need to simulate a missing chunk.
func (m *Memory) Delete(d format.Digest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, d)
}
