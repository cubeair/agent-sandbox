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

	"github.com/klauspost/compress/zstd"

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

	// compress stores objects as zstd frames under the .zst suffix. The digest
	// is still the address of the uncompressed bytes, so a compressed and an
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
	// Compress stores each object as an independent zstd frame. Small JSON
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

// Encodings an object file can use. The suffix keeps the encoding
// self-describing without risking a collision with raw chunk bytes that happen
// to start with a magic prefix.
const (
	// gzipSuffix marks a gzip frame. Writes use zstd, which decodes several
	// times faster at a better ratio; gzip stays readable so objects written by
	// an earlier build keep working.
	gzipSuffix = ".z"
	// zstdSuffix marks a zstd frame, the encoding a compressing store writes.
	zstdSuffix = ".zst"
)

// zstdCodecs are shared across objects. Both EncodeAll and DecodeAll are safe
// to call concurrently, and reusing them keeps the per-object allocation out of
// a restore that reads thousands of small objects.
var (
	zstdEncoderOnce sync.Once
	zstdEncoder     *zstd.Encoder
	zstdDecoderOnce sync.Once
	zstdDecoder     *zstd.Decoder
)

func encoder() *zstd.Encoder {
	zstdEncoderOnce.Do(func() {
		zstdEncoder, _ = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedFastest),
			zstd.WithEncoderConcurrency(1))
	})
	return zstdEncoder
}

func decoder() *zstd.Decoder {
	zstdDecoderOnce.Do(func() {
		zstdDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	})
	return zstdDecoder
}

// Get reads and verifies one object, decompressing whichever encoding is on
// disk.
func (l *Local) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.reads.Add(1)
	data, encoding, err := l.readObject(d)
	if err != nil {
		return nil, err
	}
	switch encoding {
	case gzipSuffix:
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
	case zstdSuffix:
		raw, derr := decoder().DecodeAll(data, nil)
		if derr != nil {
			return nil, fmt.Errorf("%w: object %s: %v", ErrCorruptObject, d, derr)
		}
		data = raw
	}
	if got := format.Sum(data); got != d {
		return nil, fmt.Errorf("%w: %s hashes to %s", ErrCorruptObject, d, got)
	}
	return data, nil
}

// objectEncodings lists the file suffix of every encoding an object may have,
// raw first because that is what an uncompressed store writes.
var objectEncodings = []string{"", gzipSuffix, zstdSuffix}

// readObject reads whichever encoding is on disk and reports which one it was.
func (l *Local) readObject(d format.Digest) ([]byte, string, error) {
	for _, encoding := range objectEncodings {
		data, err := os.ReadFile(l.Path(d) + encoding)
		if err == nil {
			return data, encoding, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("read object %s: %w", d, err)
		}
	}
	return nil, "", fmt.Errorf("%w: %s", ErrNotFound, d)
}

// encodeObject returns the bytes to write and the suffix they belong under.
func (l *Local) encodeObject(data []byte) ([]byte, string, error) {
	if !l.compress {
		return data, "", nil
	}
	return encoder().EncodeAll(data, nil), zstdSuffix, nil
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
	// Any encoding satisfies the address: a digest already on disk under .z or
	// .zst must not be written a second time under the new suffix.
	for _, encoding := range objectEncodings {
		if _, err := os.Stat(path + encoding); err == nil {
			return false, nil
		}
	}
	encoded, suffix, err := l.encodeObject(data)
	if err != nil {
		return false, err
	}
	path += suffix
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
	for _, encoding := range objectEncodings {
		info, err := os.Stat(l.Path(d) + encoding)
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
