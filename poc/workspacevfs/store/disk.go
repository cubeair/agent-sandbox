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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// l2 is a persistent cache directory shared by every process that points at it.
//
// The directory is a plain content-addressed store: a cached object is the same
// file a store would hold, so the cache can be inspected and a corrupt entry
// deleted with ordinary tools. Sizes come from a scan at open, so a file
// deleted behind the process is noticed and never counted twice.
//
// Recency is tracked per process and does not survive a restart. That loses
// some eviction quality across sessions and keeps the format trivial; the
// alternative, persisting an index, can only ever be a hint because the
// directory remains the source of truth.
type l2 struct {
	root      string
	max       int64
	mu        sync.Mutex
	entries   map[format.Digest]*l2Entry
	used      int64
	seq       uint64
	protected map[format.Digest]struct{}
	evicts    int64
	disabled  bool
}

// l2Entry records what the cache knows about one file.
type l2Entry struct {
	size int64
	last uint64
}

// openL2 scans dir and returns the cache state found there.
func openL2(dir string, maxBytes int64) (*l2, error) {
	if dir == "" {
		return &l2{disabled: true}, nil
	}
	root := filepath.Join(dir, objectDir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create cache directory %s: %w", dir, err)
	}
	c := &l2{
		root:      dir,
		max:       maxBytes,
		entries:   make(map[format.Digest]*l2Entry),
		protected: make(map[format.Digest]struct{}),
	}
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		digest, parseErr := format.ParseDigest(d.Name())
		if parseErr != nil {
			// A stray file is not this cache's object; leave it alone.
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		c.seq++
		c.entries[digest] = &l2Entry{size: info.Size(), last: c.seq}
		c.used += info.Size()
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan cache %s: %w", dir, err)
	}
	return c, nil
}

// path returns the file that holds d.
func (c *l2) path(d format.Digest) string {
	return filepath.Join(c.root, objectDir, d.Short(2), string(d))
}

// has reports whether d is present without reading or verifying it. A caller
// uses it to skip a prefetch that would only re-read a cached object.
func (c *l2) has(d format.Digest) bool {
	if c == nil || c.disabled {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[d]
	return ok
}

// get returns the cached bytes of d. The caller verifies the digest; this layer
// only knows what is on disk.
func (c *l2) get(d format.Digest) ([]byte, bool) {
	if c == nil || c.disabled {
		return nil, false
	}
	c.mu.Lock()
	entry, ok := c.entries[d]
	if ok {
		c.seq++
		entry.last = c.seq
	}
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	data, err := os.ReadFile(c.path(d))
	if err != nil {
		// Another process may have evicted it; forget it and let the caller
		// fall back to the source.
		c.drop(d)
		return nil, false
	}
	return data, true
}

// put stores the bytes of d, evicting the least recently used unprotected
// entries to stay inside the quota. A failed eviction is not fatal: the new
// object is still cached and the next put tries again.
func (c *l2) put(d format.Digest, data []byte) error {
	if c == nil || c.disabled {
		return nil
	}
	size := int64(len(data))
	if c.max > 0 && size > c.max {
		return nil
	}
	c.mu.Lock()
	if _, ok := c.entries[d]; ok {
		c.seq++
		c.entries[d].last = c.seq
		c.mu.Unlock()
		return nil
	}
	c.evictLocked(size)
	c.mu.Unlock()

	path := c.path(d)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create cache object directory: %w", err)
	}
	// The cache is disposable: a torn entry is caught by the digest check on
	// read and refetched, so it is not worth an fsync per chunk.
	if err := writeAtomic(path, data, 0o644, false); err != nil {
		return err
	}
	c.mu.Lock()
	if _, ok := c.entries[d]; !ok {
		c.seq++
		c.entries[d] = &l2Entry{size: size, last: c.seq}
		c.used += size
	}
	c.mu.Unlock()
	return nil
}

// evictLocked deletes least recently used entries until incoming more bytes
// fit. Protected digests are skipped: the policy layer marks the working set it
// wants to keep, and evicting those first would defeat the prefetch that put
// them there.
func (c *l2) evictLocked(incoming int64) {
	if c.max <= 0 {
		return
	}
	for c.used+incoming > c.max {
		victim := c.oldestLocked()
		if victim == "" {
			return
		}
		if err := os.Remove(c.path(victim)); err != nil && !errors.Is(err, os.ErrNotExist) {
			// Leave the accounting alone; a later attempt gets another chance.
			return
		}
		if entry, ok := c.entries[victim]; ok {
			c.used -= entry.size
			delete(c.entries, victim)
		}
		c.evicts++
	}
}

// oldestLocked returns the least recently used digest that is not protected.
func (c *l2) oldestLocked() format.Digest {
	var (
		found format.Digest
		last  uint64
		first = true
	)
	for digest, entry := range c.entries {
		if _, ok := c.protected[digest]; ok {
			continue
		}
		if first || entry.last < last {
			found, last, first = digest, entry.last, false
		}
	}
	return found
}

// drop removes one entry from the accounting and deletes its file.
func (c *l2) drop(d format.Digest) {
	if c == nil || c.disabled {
		return
	}
	c.mu.Lock()
	if entry, ok := c.entries[d]; ok {
		c.used -= entry.size
		delete(c.entries, d)
	}
	c.mu.Unlock()
	_ = os.Remove(c.path(d))
}

// setProtected replaces the set of digests eviction must skip.
func (c *l2) setProtected(digests map[format.Digest]struct{}) {
	if c == nil || c.disabled {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.protected = digests
}

// bytes returns how many bytes the cache directory holds.
func (c *l2) bytes() int64 {
	if c == nil || c.disabled {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// evictions returns how many entries eviction removed.
func (c *l2) evictions() int64 {
	if c == nil || c.disabled {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.evicts
}
