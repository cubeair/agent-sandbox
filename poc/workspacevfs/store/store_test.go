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
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

func TestLocalRoundTrip(t *testing.T) {
	dir := t.TempDir()
	local, err := OpenLocal(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	ctx := context.Background()
	data := []byte("hello workspace")
	d := format.Sum(data)

	if ok, err := local.Has(ctx, d); err != nil || ok {
		t.Fatalf("Has before Put = %v, %v", ok, err)
	}
	created, err := local.Put(ctx, d, data)
	if err != nil || !created {
		t.Fatalf("Put = %v, %v", created, err)
	}
	created, err = local.Put(ctx, d, data)
	if err != nil || created {
		t.Fatalf("second Put = %v, %v", created, err)
	}
	got, err := local.Get(ctx, d)
	if err != nil || string(got) != string(data) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if local.Writes() != 1 {
		t.Fatalf("Writes = %d, want 1", local.Writes())
	}

	if _, err := local.Put(ctx, d, []byte("other")); !errors.Is(err, ErrCorruptObject) {
		t.Fatalf("Put under a wrong digest = %v", err)
	}

	missing := format.Sum([]byte("missing"))
	if _, err := local.Get(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v", err)
	}
}

func TestLocalDetectsCorruption(t *testing.T) {
	dir := t.TempDir()
	local, err := OpenLocal(dir)
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	ctx := context.Background()
	data := []byte("payload")
	d := format.Sum(data)
	if _, err := local.Put(ctx, d, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := os.WriteFile(local.Path(d), []byte("payloaX"), 0o644); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if _, err := local.Get(ctx, d); !errors.Is(err, ErrCorruptObject) {
		t.Fatalf("Get of a tampered object = %v", err)
	}
}

func TestWriteAtomicReplacesWholeFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "file")
	if err := WriteAtomic(target, []byte("first"), 0o644); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	if err := WriteAtomic(target, []byte("second"), 0o644); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "second" {
		t.Fatalf("content = %q, %v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

// countingSource is a source that records every Get and can fail or corrupt a
// configurable number of calls.
type countingSource struct {
	mu      sync.Mutex
	objects map[format.Digest][]byte
	gets    atomic.Int64
	failFor atomic.Int32
	corrupt atomic.Int32
	block   chan struct{}
}

func newCountingSource() *countingSource {
	return &countingSource{objects: make(map[format.Digest][]byte)}
}

func (s *countingSource) add(t *testing.T, data []byte) format.Digest {
	t.Helper()
	d := format.Sum(data)
	s.mu.Lock()
	s.objects[d] = data
	s.mu.Unlock()
	return d
}

func (s *countingSource) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	s.gets.Add(1)
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.failFor.Add(-1) >= 0 {
		return nil, ErrNotFound
	}
	if s.corrupt.Add(-1) >= 0 {
		return []byte("corrupted"), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[d]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (s *countingSource) GetCount() int64 { return s.gets.Load() }

func TestCacheLevels(t *testing.T) {
	data := []byte("chunk")
	source := newCountingSource()
	d := source.add(t, data)
	cacheDir := t.TempDir()
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 1 << 20, DiskDir: cacheDir, DiskBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	ctx := context.Background()

	got, fetched, err := cache.Get(ctx, d)
	if err != nil || !fetched || string(got) != string(data) {
		t.Fatalf("first Get = %q, %v, fetch=%v", got, err, fetched)
	}
	got, fetched, err = cache.Get(ctx, d)
	if err != nil || fetched {
		t.Fatalf("second Get = %q, %v, fetch=%v", got, err, fetched)
	}
	if source.GetCount() != 1 {
		t.Fatalf("source served %d gets, want 1", source.GetCount())
	}
	stats := cache.Stats()
	if stats.L1Hits != 1 || stats.FetchedObjects != 1 {
		t.Fatalf("stats = %+v", stats)
	}

	// A new process with the same cache directory must serve from memory.
	second, err := OpenCache(CacheOptions{Source: source, DiskDir: cacheDir, DiskBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer second.Close()
	if _, fetched, err := second.Get(ctx, d); err != nil || fetched {
		t.Fatalf("Get after restart fetched=%v, err=%v", fetched, err)
	}
	if source.GetCount() != 1 {
		t.Fatalf("source served %d gets after restart, want 1", source.GetCount())
	}
	if second.Stats().L2Hits != 1 {
		t.Fatalf("second cache stats = %+v", second.Stats())
	}
}

func TestCacheDetectsCorruptDiskEntry(t *testing.T) {
	data := []byte("chunk")
	source := newCountingSource()
	d := source.add(t, data)
	dir := t.TempDir()
	first, err := OpenCache(CacheOptions{Source: source, DiskDir: dir, DiskBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	ctx := context.Background()
	if _, _, err := first.Get(ctx, d); err != nil {
		t.Fatalf("Get: %v", err)
	}
	first.Close()

	path := filepath.Join(dir, objectDir, d.Short(2), string(d))
	if err := os.WriteFile(path, []byte("chunX"), 0o644); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	second, err := OpenCache(CacheOptions{Source: source, DiskDir: dir, DiskBytes: 1 << 20, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer second.Close()
	got, fetched, err := second.Get(ctx, d)
	if err != nil || !fetched || string(got) != string(data) {
		t.Fatalf("Get over corrupt entry = %q, fetched=%v, err=%v", got, fetched, err)
	}
	if second.Stats().CorruptRecovered != 1 {
		t.Fatalf("stats = %+v", second.Stats())
	}
	if source.GetCount() != 2 {
		t.Fatalf("source served %d gets, want 2", source.GetCount())
	}
}

func TestCacheRetriesMissingObject(t *testing.T) {
	data := []byte("late chunk")
	source := newCountingSource()
	d := source.add(t, data)
	source.failFor.Store(2)
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 1 << 20, Retries: 3, Backoff: time.Millisecond})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	got, _, err := cache.Get(context.Background(), d)
	if err != nil || string(got) != string(data) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if source.GetCount() != 3 {
		t.Fatalf("source served %d gets, want 3", source.GetCount())
	}
}

func TestCacheGivesUpAfterRetries(t *testing.T) {
	source := newCountingSource()
	d := format.Sum([]byte("never"))
	source.failFor.Store(100)
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 1 << 20, Retries: 2, Backoff: time.Millisecond})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if _, _, err := cache.Get(context.Background(), d); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get = %v, want ErrNotFound", err)
	}
	if source.GetCount() != 3 {
		t.Fatalf("source served %d gets, want 3", source.GetCount())
	}
}

func TestCacheEvictsDownToQuota(t *testing.T) {
	source := newCountingSource()
	var digests []format.Digest
	for i := range 8 {
		data := make([]byte, 100)
		data[0] = byte(i)
		digests = append(digests, source.add(t, data))
	}
	dir := t.TempDir()
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 250, DiskDir: dir, DiskBytes: 250, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	ctx := context.Background()
	for _, d := range digests {
		if _, _, err := cache.Get(ctx, d); err != nil {
			t.Fatalf("Get: %v", err)
		}
	}
	stats := cache.Stats()
	if stats.L1Bytes > 250 || stats.L2Bytes > 250 {
		t.Fatalf("cache exceeded its quota: %+v", stats)
	}
	if stats.Evictions == 0 {
		t.Fatalf("no evictions recorded: %+v", stats)
	}
	// Evicted objects must still be readable, from the source.
	for _, d := range digests {
		if _, _, err := cache.Get(ctx, d); err != nil {
			t.Fatalf("Get after eviction: %v", err)
		}
	}
	// The first objects were evicted twice, so the source saw extra reads.
	if source.GetCount() < 8 {
		t.Fatalf("source served %d gets", source.GetCount())
	}
}

func TestCacheRetentionSkipsEviction(t *testing.T) {
	source := newCountingSource()
	var digests []format.Digest
	for i := range 4 {
		data := make([]byte, 100)
		data[0] = byte(i)
		digests = append(digests, source.add(t, data))
	}
	dir := t.TempDir()
	cache, err := OpenCache(CacheOptions{Source: source, DiskDir: dir, DiskBytes: 250, VerifyDiskRead: true})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	ctx := context.Background()
	cache.Retain(map[format.Digest]struct{}{digests[0]: {}})
	if _, _, err := cache.Get(ctx, digests[0]); err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, d := range digests[1:] {
		if _, _, err := cache.Get(ctx, d); err != nil {
			t.Fatalf("Get: %v", err)
		}
	}
	path := filepath.Join(dir, objectDir, digests[0].Short(2), string(digests[0]))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("retained object was evicted: %v", err)
	}
}

func TestCacheSingleflightFetchesOnce(t *testing.T) {
	source := newCountingSource()
	data := make([]byte, 4096)
	d := source.add(t, data)
	source.block = make(chan struct{})
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()

	const readers = 16
	var wg sync.WaitGroup
	errs := make([]error, readers)
	wg.Add(readers)
	for i := range readers {
		go func(i int) {
			defer wg.Done()
			_, _, errs[i] = cache.Get(context.Background(), d)
		}(i)
	}
	// Give the goroutines time to join the in-flight call, then release it.
	time.Sleep(20 * time.Millisecond)
	close(source.block)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("reader %d: %v", i, err)
		}
	}
	if got := source.GetCount(); got != 1 {
		t.Fatalf("source served %d gets for %d readers", got, readers)
	}
}

func TestCacheRespectsCancellation(t *testing.T) {
	source := newCountingSource()
	data := []byte("slow")
	d := source.add(t, data)
	source.block = make(chan struct{})
	defer close(source.block)
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := cache.Get(ctx, d); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get with a cancelled context = %v", err)
	}
}

func TestCacheContainsDoesNotFetch(t *testing.T) {
	ctx := context.Background()
	source := NewMemory()
	data := []byte("present")
	digest := format.Sum(data)
	if _, err := source.Put(ctx, digest, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if cache.Contains(digest) {
		t.Fatal("Contains reported an object before it was read")
	}
	if _, _, err := cache.Get(ctx, digest); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !cache.Contains(digest) {
		t.Fatal("Contains missed an object in L1")
	}
	if cache.Contains(format.Sum([]byte("absent"))) {
		t.Fatal("Contains reported an absent object")
	}
}

func TestCacheGetBatchRespectsBudget(t *testing.T) {
	ctx := context.Background()
	source := NewMemory()
	payloads := [][]byte{[]byte("alpha"), []byte("bravo"), []byte("charlie")}
	digests := make([]format.Digest, 0, len(payloads))
	for _, data := range payloads {
		digest := format.Sum(data)
		if _, err := source.Put(ctx, digest, data); err != nil {
			t.Fatalf("Put: %v", err)
		}
		digests = append(digests, digest)
	}
	cache, err := OpenCache(CacheOptions{Source: source, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()

	batch, err := cache.GetBatch(ctx, digests, int64(len(payloads[0])))
	if err != nil {
		t.Fatalf("GetBatch: %v", err)
	}
	if len(batch) != 1 {
		t.Fatalf("budget batch has %d objects, want 1", len(batch))
	}
	if string(batch[digests[0]]) != string(payloads[0]) {
		t.Fatalf("batch returned the wrong object")
	}
	batch, err = cache.GetBatch(ctx, digests, 1<<20)
	if err != nil {
		t.Fatalf("GetBatch again: %v", err)
	}
	if len(batch) != len(payloads) {
		t.Fatalf("second batch has %d objects, want %d", len(batch), len(payloads))
	}
	for i, digest := range digests {
		if string(batch[digest]) != string(payloads[i]) {
			t.Fatalf("object %d = %q", i, batch[digest])
		}
	}
}

func TestMemoryStoreIsCopyOnWrite(t *testing.T) {
	memory := NewMemory()
	ctx := context.Background()
	data := []byte("abc")
	d := format.Sum(data)
	if _, err := memory.Put(ctx, d, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	data[0] = 'X'
	got, err := memory.Get(ctx, d)
	if err != nil || string(got) != "abc" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	got[0] = 'Y'
	again, _ := memory.Get(ctx, d)
	if string(again) != "abc" {
		t.Fatalf("Get returned a mutable reference: %q", again)
	}
}

// TestMixedCompressionStore covers turning compression on for a store that
// already holds objects: the PVC is upgraded in place, so the same directory
// ends up with plain and gzip objects and every reader must handle both.
func TestMixedCompressionStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	plain, err := OpenLocal(dir)
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	oldData := []byte("written before compression was enabled\n")
	oldDigest := format.Sum(oldData)
	if _, err := plain.Put(ctx, oldDigest, oldData); err != nil {
		t.Fatalf("Put plain: %v", err)
	}

	compressed, err := OpenLocalWithOptions(dir, LocalOptions{Compress: true})
	if err != nil {
		t.Fatalf("OpenLocalWithOptions: %v", err)
	}
	if got, err := compressed.Get(ctx, oldDigest); err != nil || string(got) != string(oldData) {
		t.Fatalf("compressed store reading a plain object = %q, %v", got, err)
	}
	newData := []byte("written after compression was enabled\n")
	newDigest := format.Sum(newData)
	if _, err := compressed.Put(ctx, newDigest, newData); err != nil {
		t.Fatalf("Put compressed: %v", err)
	}
	if _, err := os.Stat(compressed.Path(newDigest) + zstdSuffix); err != nil {
		t.Fatalf("new object is not stored compressed: %v", err)
	}
	if _, err := os.Stat(compressed.Path(newDigest)); err == nil {
		t.Fatalf("new object was also written uncompressed, doubling the footprint")
	}

	// A reader that was never told about compression still reads both objects.
	reopened, err := OpenLocal(dir)
	if err != nil {
		t.Fatalf("OpenLocal reopen: %v", err)
	}
	for _, want := range []struct {
		digest format.Digest
		data   []byte
	}{{oldDigest, oldData}, {newDigest, newData}} {
		got, err := reopened.Get(ctx, want.digest)
		if err != nil || string(got) != string(want.data) {
			t.Fatalf("plain store reading %s = %q, %v", want.digest.Short(8), got, err)
		}
		ok, err := reopened.Has(ctx, want.digest)
		if err != nil || !ok {
			t.Fatalf("Has(%s) = %v, %v", want.digest.Short(8), ok, err)
		}
	}
}

// TestPutSkipsObjectsStoredInAnotherEncoding guards the "already present"
// check across encodings: an object written as a gzip frame by an earlier build
// must not be written a second time as zstd when the store turns compression on.
func TestPutSkipsObjectsStoredInAnotherEncoding(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	data := []byte("compressed by a previous build\n")
	d := format.Sum(data)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, objectDir, d.Short(2)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, objectDir, d.Short(2), string(d))+gzipSuffix, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := OpenLocalWithOptions(dir, LocalOptions{Compress: true})
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.Put(ctx, d, data)
	if err != nil || created {
		t.Fatalf("Put over a gzip object = %v, %v; want false, nil", created, err)
	}
	if _, err := os.Stat(store.Path(d) + zstdSuffix); err == nil {
		t.Fatal("Put wrote a second copy under .zst")
	}
	if got, err := store.Get(ctx, d); err != nil || string(got) != string(data) {
		t.Fatalf("Get = %q, %v", got, err)
	}
}
