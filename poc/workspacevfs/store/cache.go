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
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// CacheStats is a snapshot of what the cache did. The benchmark reports these
// numbers directly, so their definitions are part of the contract:
//
//   - FetchedBytes counts bytes that came from the source. Bytes served from
//     either cache level are not counted, so a hit ratio is
//     1 - FetchedBytes/(FetchedBytes+served-from-cache) by byte.
//   - FetchedObjects counts source fetches; concurrent readers of one object
//     count once.
type CacheStats struct {
	L1Hits           int64 `json:"l1Hits"`
	L2Hits           int64 `json:"l2Hits"`
	Misses           int64 `json:"misses"`
	FetchedObjects   int64 `json:"fetchedObjects"`
	FetchedBytes     int64 `json:"fetchedBytes"`
	Evictions        int64 `json:"evictions"`
	CorruptRecovered int64 `json:"corruptRecovered"`
	FetchErrors      int64 `json:"fetchErrors"`
	L1Bytes          int64 `json:"l1Bytes"`
	L2Bytes          int64 `json:"l2Bytes"`
	Retained         int   `json:"retained"`
}

// CacheOptions configures the two cache levels. A zero MemoryBytes or an empty
// DiskDir disables that level, which is how the benchmark isolates the effect
// of memory from the effect of a persistent cache.
type CacheOptions struct {
	// Source is where cache misses are read from.
	Source Source

	// MemoryBytes bounds the in-process cache.
	MemoryBytes int64

	// DiskDir is the persistent cache directory, outside the workspace.
	DiskDir string

	// DiskBytes bounds the persistent cache.
	DiskBytes int64

	// VerifyDiskRead re-hashes objects read from DiskDir. It is on by default
	// because a cache file can be truncated by a crash or a full disk, and
	// returning those bytes would silently corrupt a read. Turning it off
	// trades correctness assurance for time on fast local disks.
	VerifyDiskRead bool

	// Retries is how many extra attempts a missing object gets before the read
	// fails. Defaults to DefaultFetchRetries.
	Retries int

	// Backoff is the pause before attempt n, multiplied by n. Defaults to
	// DefaultFetchBackoff.
	Backoff time.Duration
}

// Defaults for the retry policy, mirroring the sharded loader's behaviour: a
// transient miss is retried three times with a growing pause.
const (
	DefaultFetchRetries = 3
	DefaultFetchBackoff = 100 * time.Millisecond
)

// Cache is a bounded two-level cache in front of a Source.
type Cache struct {
	source      Source
	l1          *l1
	l2          *l2
	flight      *inflight
	retries     int
	backoff     time.Duration
	verify      bool
	closed      atomic.Bool
	packsMu     sync.RWMutex
	packs       map[format.Digest]packRef
	packDigests map[format.Digest]struct{}
	counters    struct {
		l1Hits, l2Hits, misses, fetchedObjects, fetchedBytes atomic.Int64
		corrupt, fetchErrors                                 atomic.Int64
	}
}

// OpenCache builds a cache over opts.Source. A DiskDir that cannot be created
// is an error: the caller asked for persistence and silently running without it
// would hide a misconfiguration.
func OpenCache(opts CacheOptions) (*Cache, error) {
	if opts.Source == nil {
		return nil, fmt.Errorf("cache needs a source")
	}
	if opts.Retries < 0 {
		return nil, fmt.Errorf("cache retries %d must not be negative", opts.Retries)
	}
	if opts.Retries == 0 {
		opts.Retries = DefaultFetchRetries
	}
	if opts.Backoff <= 0 {
		opts.Backoff = DefaultFetchBackoff
	}
	disk, err := openL2(opts.DiskDir, opts.DiskBytes)
	if err != nil {
		return nil, err
	}
	return &Cache{
		source:  opts.Source,
		l1:      newL1(opts.MemoryBytes),
		l2:      disk,
		flight:  newInflight(),
		retries: opts.Retries,
		backoff: opts.Backoff,
		verify:  opts.VerifyDiskRead,
	}, nil
}

// Get returns the object addressed by d.
//
// fetched is true only for the caller whose call read the bytes from the
// source; every other reader, including one that hits a cache level, gets
// false. The returned slice is owned by the cache and must be treated as
// read-only.
func (c *Cache) Get(ctx context.Context, d format.Digest) (data []byte, fetched bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if data, ok := c.l1.get(d); ok {
		c.counters.l1Hits.Add(1)
		return data, false, nil
	}
	if data, ok := c.l2.get(d); ok {
		if c.verify && format.Sum(data) != d {
			// A torn or corrupted cache file is dropped and fetched again.
			c.l2.drop(d)
			c.counters.corrupt.Add(1)
		} else {
			c.l1.put(d, data)
			c.counters.l2Hits.Add(1)
			return data, false, nil
		}
	}
	if ref, ok := c.lookupPack(d); ok {
		return c.getPacked(ctx, d, ref)
	}
	c.counters.misses.Add(1)
	return c.flight.do(ctx, d, func(ctx context.Context) ([]byte, bool, error) {
		return c.fetch(ctx, d)
	})
}

// fetch reads one object from the source, verifies it, and fills both cache
// levels.
func (c *Cache) fetch(ctx context.Context, d format.Digest) ([]byte, bool, error) {
	data, err := c.readSource(ctx, d)
	if err != nil {
		c.counters.fetchErrors.Add(1)
		return nil, false, err
	}
	if err := c.l2.put(d, data); err != nil {
		// A cache write failure is not a read failure: the bytes are correct
		// and the caller gets them. Losing the disk level only costs a refetch.
		c.counters.fetchErrors.Add(1)
	}
	c.l1.put(d, data)
	c.counters.fetchedObjects.Add(1)
	c.counters.fetchedBytes.Add(int64(len(data)))
	return data, true, nil
}

// readSource implements the retry policy: a missing object gets Retries extra
// attempts with a growing pause, because a store that is still uploading may
// serve it shortly. A corrupt object gets exactly one extra attempt, because
// reading it again from the same source is unlikely to help but cheap to try.
func (c *Cache) readSource(ctx context.Context, d format.Digest) ([]byte, error) {
	var lastErr error
	attempts := c.retries + 1
	for attempt := range attempts {
		if attempt > 0 {
			if err := sleep(ctx, time.Duration(attempt)*c.backoff); err != nil {
				return nil, err
			}
		}
		data, err := c.source.Get(ctx, d)
		if err != nil {
			lastErr = err
			continue
		}
		if got := format.Sum(data); got != d {
			lastErr = fmt.Errorf("%w: source returned %s for %s", ErrCorruptObject, got, d)
			continue
		}
		return data, nil
	}
	return nil, fmt.Errorf("fetch object %s: %w", d, lastErr)
}

// sleep waits for d or the context, whichever comes first.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Retain tells the cache which objects the adaptive policy wants to keep. They
// are skipped by eviction. Callers bound the set themselves; passing a set
// larger than the cache would otherwise pin everything and turn eviction into a
// no-op.
func (c *Cache) Retain(digests map[format.Digest]struct{}) {
	c.l2.setProtected(digests)
}

// Stats returns a consistent-enough snapshot of the counters.
func (c *Cache) Stats() CacheStats {
	return CacheStats{
		L1Hits:           c.counters.l1Hits.Load(),
		L2Hits:           c.counters.l2Hits.Load(),
		Misses:           c.counters.misses.Load(),
		FetchedObjects:   c.counters.fetchedObjects.Load(),
		FetchedBytes:     c.counters.fetchedBytes.Load(),
		Evictions:        c.l1.evictions() + c.l2.evictions(),
		CorruptRecovered: c.counters.corrupt.Load(),
		FetchErrors:      c.counters.fetchErrors.Load(),
		L1Bytes:          c.l1.bytes(),
		L2Bytes:          c.l2.bytes(),
	}
}

// Close releases the cache. It is safe to call more than once.
func (c *Cache) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return nil
}

// Prefetch fetches an object into the cache and discards the result. The error
// is returned so a caller can count prefetch failures; a foreground read must
// never depend on it.
func (c *Cache) Prefetch(ctx context.Context, d format.Digest) error {
	_, _, err := c.Get(ctx, d)
	return err
}

// Contains reports whether d is already in either cache level, without reading
// or verifying it. It is a hint for a prefetch: false only means a fetch is
// still needed, true means the bytes are there and a read would not touch the
// source.
func (c *Cache) Contains(d format.Digest) bool {
	if _, ok := c.l1.get(d); ok {
		return true
	}
	return c.l2.has(d)
}

// GetBatch fetches several objects in one call, stopping before the next
// object would take the returned bytes past budget. It always fetches at least
// one object, so a budget smaller than one object still makes progress.
//
// A caller uses this for a directory bundle: the requested digests are tree
// objects, so no file content or chunk is pulled. The returned map holds the
// objects that were fetched; an object left out because of the budget must be
// requested again in the next bundle.
func (c *Cache) GetBatch(ctx context.Context, digests []format.Digest, budget int64) (map[format.Digest][]byte, error) {
	out := make(map[format.Digest][]byte, len(digests))
	var total int64
	for index, digest := range digests {
		if index > 0 && budget > 0 && total >= budget {
			break
		}
		data, _, err := c.Get(ctx, digest)
		if err != nil {
			return out, err
		}
		out[digest] = data
		total += int64(len(data))
	}
	return out, nil
}
