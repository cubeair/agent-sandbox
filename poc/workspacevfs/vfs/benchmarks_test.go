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
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// benchVolume builds an in-memory snapshot of one file of size bytes and
// returns a read-only volume over it. The source is memory, so the benchmark
// measures the VFS read path and verification rather than the filesystem.
func benchVolume(b *testing.B, size int64, memoryBytes int64) *FS {
	b.Helper()
	source := b.TempDir()
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i*7 + i/1024)
	}
	if err := os.WriteFile(filepath.Join(source, "data.bin"), content, 0o644); err != nil {
		b.Fatalf("WriteFile: %v", err)
	}
	objects := store.NewMemory()
	snapshots := store.NewMemorySnapshots()
	result, err := Build(context.Background(), snapshots, objects, source, BuildOptions{Layout: format.DefaultLayout()})
	if err != nil {
		b.Fatalf("Build: %v", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: memoryBytes, VerifyDiskRead: true})
	if err != nil {
		b.Fatalf("OpenCache: %v", err)
	}
	volume, err := Open(context.Background(), Options{
		Snapshots: snapshots,
		Objects:   cache,
		Writes:    objects,
		ID:        result.ID,
		ReadOnly:  true,
		SpoolDir:  b.TempDir(),
		Now:       func() time.Time { return time.Unix(0, 0) },
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() {
		volume.Close()
		cache.Close()
	})
	return volume
}

// BenchmarkReadAtWarm measures a 64 KiB range read served from the in-process
// cache: the cost is the copy out of the chunk, not a fetch.
func BenchmarkReadAtWarm(b *testing.B) {
	const size = 8 << 20
	volume := benchVolume(b, size, 64<<20)
	handle, err := volume.Open(context.Background(), "data.bin", os.O_RDONLY, 0)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	buffer := make([]byte, 64<<10)
	// Warm every chunk first.
	for off := int64(0); off < size; off += int64(len(buffer)) {
		if _, err := handle.ReadAt(buffer, off); err != nil {
			b.Fatalf("warm read: %v", err)
		}
	}
	b.SetBytes(int64(len(buffer)))
	b.ResetTimer()
	b.ReportAllocs()
	stride := int64(len(buffer))
	off := int64(0)
	for range b.N {
		if _, err := handle.ReadAt(buffer, off); err != nil {
			b.Fatalf("ReadAt: %v", err)
		}
		off = (off + stride) % (size - stride)
	}
}

// BenchmarkReadAtCold measures a 64 KiB range read that must fetch and verify
// a chunk: the cache holds one byte, so every read misses it.
func BenchmarkReadAtCold(b *testing.B) {
	const size = 8 << 20
	volume := benchVolume(b, size, 1)
	handle, err := volume.Open(context.Background(), "data.bin", os.O_RDONLY, 0)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	buffer := make([]byte, 64<<10)
	b.SetBytes(int64(len(buffer)))
	b.ResetTimer()
	b.ReportAllocs()
	stride := int64(len(buffer))
	off := int64(0)
	for range b.N {
		if _, err := handle.ReadAt(buffer, off); err != nil {
			b.Fatalf("ReadAt: %v", err)
		}
		off = (off + stride) % (size - stride)
	}
}

// BenchmarkCacheGetWarm measures the cache hit path by itself.
func BenchmarkCacheGetWarm(b *testing.B) {
	const size = 1 << 20
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i)
	}
	source := store.NewMemory()
	digest := format.Sum(payload)
	if _, err := source.Put(context.Background(), digest, payload); err != nil {
		b.Fatalf("Put: %v", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 8 << 20})
	if err != nil {
		b.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, _, err := cache.Get(context.Background(), digest); err != nil {
		b.Fatalf("warm: %v", err)
	}
	b.SetBytes(size)
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		if _, _, err := cache.Get(context.Background(), digest); err != nil {
			b.Fatalf("Get: %v", err)
		}
	}
}

// BenchmarkBuildChunking measures hashing and slicing 8 MiB into chunks without
// filesystem IO, which is the part of a snapshot build the VFS controls.
func BenchmarkBuildChunking(b *testing.B) {
	const size = 8 << 20
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i * 13)
	}
	layout := format.DefaultLayout()
	b.SetBytes(size)
	b.ResetTimer()
	b.ReportAllocs()
	for range b.N {
		writer := newObjectWriter(store.NewMemory(), layout)
		digest, written, _, err := writer.chunkReaderAt(context.Background(), readerAt{payload: payload}, size)
		if err != nil {
			b.Fatalf("chunk: %v", err)
		}
		if written != size || digest == "" {
			b.Fatalf("unexpected result %d %q", written, digest)
		}
	}
}

// readerAt adapts a byte slice to io.ReaderAt.
type readerAt struct{ payload []byte }

// ReadAt copies from the payload.
func (r readerAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.payload)) {
		return 0, fmt.Errorf("offset %d past %d", off, len(r.payload))
	}
	return copy(p, r.payload[off:]), nil
}
