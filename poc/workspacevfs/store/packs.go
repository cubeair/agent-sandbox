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

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// packRef locates one packed object inside its pack object.
type packRef struct {
	pack   format.Digest
	offset int64
	size   int64
}

// AddPacks loads the pack objects a snapshot header lists and registers their
// members so Get resolves a packed object from its pack. It is idempotent:
// loading the same pack again is a no-op.
func (c *Cache) AddPacks(ctx context.Context, packs []format.Digest) error {
	if len(packs) == 0 {
		return nil
	}
	packSet := make(map[format.Digest]struct{}, len(packs))
	for _, pack := range packs {
		if !pack.Valid() {
			return fmt.Errorf("%w: pack digest %q", ErrCorruptObject, pack)
		}
		packSet[pack] = struct{}{}
	}
	decoded := make([]*format.Pack, 0, len(packs))
	headerLens := make([]int64, 0, len(packs))
	for _, digest := range packs {
		data, _, err := c.Get(ctx, digest)
		if err != nil {
			return fmt.Errorf("load pack %s: %w", digest, err)
		}
		pack, err := format.DecodePack(data)
		if err != nil {
			return fmt.Errorf("%w: decode pack %s: %w", ErrCorruptObject, digest, err)
		}
		decoded = append(decoded, pack)
		headerLens = append(headerLens, int64(format.PackHeaderLen(data)))
	}
	c.packsMu.Lock()
	defer c.packsMu.Unlock()
	if c.packs == nil {
		c.packs = make(map[format.Digest]packRef)
	}
	if c.packDigests == nil {
		c.packDigests = make(map[format.Digest]struct{})
	}
	knownPacks := make(map[format.Digest]struct{}, len(c.packDigests)+len(packSet))
	for digest := range c.packDigests {
		knownPacks[digest] = struct{}{}
	}
	for digest := range packSet {
		if _, isMember := c.packs[digest]; isMember {
			return fmt.Errorf("%w: pack %s was already registered as a pack member", ErrCorruptObject, digest)
		}
		knownPacks[digest] = struct{}{}
	}
	// Validate every member before mutating the registry so a rejected pack
	// leaves no partial state behind and pack nesting cycles cannot form.
	for i, pack := range decoded {
		digest := packs[i]
		for _, entry := range pack.Entries {
			if _, isPack := knownPacks[entry.Digest]; isPack {
				return fmt.Errorf("%w: pack %s contains pack object %s", ErrCorruptObject, digest, entry.Digest)
			}
		}
	}
	for digest := range packSet {
		c.packDigests[digest] = struct{}{}
	}
	for i, pack := range decoded {
		digest := packs[i]
		for _, entry := range pack.Entries {
			if _, exists := c.packs[entry.Digest]; exists {
				continue
			}
			// Offsets are relative to the raw pack object so getPacked can slice
			// the fetched object bytes without decoding the payload.
			c.packs[entry.Digest] = packRef{pack: digest, offset: headerLens[i] + entry.Offset, size: entry.Size}
		}
	}
	return nil
}

// IsPacked reports whether d is currently served from a registered pack.
func (c *Cache) IsPacked(d format.Digest) bool {
	_, ok := c.lookupPack(d)
	return ok
}

func (c *Cache) lookupPack(d format.Digest) (packRef, bool) {
	c.packsMu.RLock()
	ref, ok := c.packs[d]
	c.packsMu.RUnlock()
	return ref, ok
}

// getPacked reads the member bytes out of its pack object. The pack itself goes
// through the normal cache path, so many members of one pack share one source
// fetch.
func (c *Cache) getPacked(ctx context.Context, d format.Digest, ref packRef) ([]byte, bool, error) {
	if ref.pack == d {
		return nil, false, fmt.Errorf("%w: pack %s lists itself", ErrCorruptObject, d)
	}
	packData, _, err := c.Get(ctx, ref.pack)
	if err != nil {
		return nil, false, fmt.Errorf("read pack %s for object %s: %w", ref.pack, d, err)
	}
	if ref.offset < 0 || ref.size < 0 || ref.offset > int64(len(packData)) ||
		ref.size > int64(len(packData))-ref.offset {
		return nil, false, fmt.Errorf("%w: object %s range [%d,%d) outside pack %s", ErrCorruptObject, d, ref.offset, ref.offset+ref.size, ref.pack)
	}
	data := packData[ref.offset : ref.offset+ref.size]
	if got := format.Sum(data); got != d {
		return nil, false, fmt.Errorf("%w: packed object %s hashes to %s", ErrCorruptObject, d, got)
	}
	if err := c.l2.put(d, data); err != nil {
		c.counters.fetchErrors.Add(1)
	}
	c.l1.put(d, data)
	return data, false, nil
}
