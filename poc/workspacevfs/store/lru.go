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
	"container/list"
	"sync"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// l1 is the in-process byte-bounded cache. Eviction is least recently used,
// which is the smallest policy that still keeps the working set of a session in
// memory.
//
// A returned slice is owned by the cache and must not be modified. Evicting an
// entry only drops the map reference, so a reader that already holds the slice
// keeps reading valid bytes; that is why reads need no pinning or copy.
type l1 struct {
	mu     sync.Mutex
	max    int64
	used   int64
	order  *list.List
	items  map[format.Digest]*list.Element
	evicts int64
}

// l1Entry is one cached object.
type l1Entry struct {
	digest format.Digest
	data   []byte
}

func newL1(maxBytes int64) *l1 {
	return &l1{
		max:   maxBytes,
		order: list.New(),
		items: make(map[format.Digest]*list.Element),
	}
}

// get returns the object and marks it most recently used.
func (c *l1) get(d format.Digest) ([]byte, bool) {
	if c == nil || c.max <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[d]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*l1Entry).data, true
}

// put inserts the object, evicting least recently used entries until the cache
// fits again. An object larger than the whole cache is not stored, because
// admitting it would evict everything for a single read.
func (c *l1) put(d format.Digest, data []byte) {
	if c == nil || c.max <= 0 {
		return
	}
	size := int64(len(data))
	if size > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[d]; ok {
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&l1Entry{digest: d, data: data})
	c.items[d] = elem
	c.used += size
	for c.used > c.max {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeLocked(oldest)
		c.evicts++
	}
}

// removeLocked drops one element.
func (c *l1) removeLocked(elem *list.Element) {
	entry := elem.Value.(*l1Entry)
	c.order.Remove(elem)
	delete(c.items, entry.digest)
	c.used -= int64(len(entry.data))
}

// bytes returns how many bytes are cached.
func (c *l1) bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// evictions returns how many entries were evicted.
func (c *l1) evictions() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.evicts
}
