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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// GCResult reports what one garbage collection pass kept and removed.
type GCResult struct {
	KeptSnapshots    int   `json:"keptSnapshots"`
	RemovedSnapshots int   `json:"removedSnapshots"`
	KeptObjects      int   `json:"keptObjects"`
	RemovedObjects   int   `json:"removedObjects"`
	FreedBytes       int64 `json:"freedBytes"`
}

// GC keeps the snapshots listed in keep and every object reachable from them,
// then deletes every other snapshot header and object. An empty keep list is
// treated as an error: running GC with nothing pinned would delete the whole
// store, which is almost never what a caller meant.
func (l *Local) GC(ctx context.Context, keep []format.Digest) (GCResult, error) {
	var result GCResult
	if len(keep) == 0 {
		return result, errors.New("gc needs at least one snapshot to keep")
	}
	kept := make(map[format.Digest]struct{}, len(keep))
	for _, id := range keep {
		kept[id] = struct{}{}
	}
	headers := make([]*format.Snapshot, 0, len(kept))
	for id := range kept {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		header, err := l.LoadSnapshot(ctx, id)
		if err != nil {
			return result, fmt.Errorf("gc keep snapshot %s: %w", id, err)
		}
		result.KeptSnapshots++
		headers = append(headers, header)
	}
	marked := make(map[format.Digest]struct{})
	packs, err := l.loadGCPacks(ctx, headers)
	if err != nil {
		return result, err
	}
	for id := range packs.packs {
		marked[id] = struct{}{}
	}
	for _, header := range headers {
		if err := l.markSnapshot(ctx, header, marked, packs); err != nil {
			return result, err
		}
	}
	result.KeptObjects = len(marked)

	// Remove snapshot directories that are not kept. Doing this before sweeping
	// objects means a crash between the two steps leaves orphaned objects, never
	// a kept snapshot with missing content.
	entries, err := os.ReadDir(filepath.Join(l.root, snapshotsDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("list snapshots: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, err := format.ParseDigest(entry.Name())
		if err != nil {
			continue
		}
		if _, ok := kept[id]; ok {
			continue
		}
		dir := filepath.Join(l.root, snapshotsDir, entry.Name())
		if err := os.RemoveAll(dir); err != nil {
			return result, fmt.Errorf("remove snapshot %s: %w", id, err)
		}
		result.RemovedSnapshots++
	}

	objectsRoot := filepath.Join(l.root, objectDir)
	err = filepath.WalkDir(objectsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := strings.TrimSuffix(strings.TrimSuffix(d.Name(), gzipSuffix), zstdSuffix)
		digest, perr := format.ParseDigest(name)
		if perr != nil {
			return nil
		}
		if _, ok := marked[digest]; ok {
			return nil
		}
		info, ierr := d.Info()
		if ierr == nil {
			result.FreedBytes += info.Size()
		}
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("remove object %s: %w", digest, rerr)
		}
		result.RemovedObjects++
		return nil
	})
	if err != nil {
		return result, err
	}
	return result, nil
}

// gcPackMember locates one packed object inside a kept snapshot's pack.
type gcPackMember struct {
	pack   format.Digest
	offset int64
	size   int64
}

// gcPacks resolves objects packed by the kept snapshots while GC walks them.
type gcPacks struct {
	local   *Local
	packs   map[format.Digest]*format.Pack
	members map[format.Digest]gcPackMember
}

func (l *Local) loadGCPacks(ctx context.Context, headers []*format.Snapshot) (*gcPacks, error) {
	packSet := make(map[format.Digest]struct{})
	for _, header := range headers {
		for _, pack := range header.Packs {
			packSet[pack] = struct{}{}
		}
	}
	packs := &gcPacks{
		local:   l,
		packs:   make(map[format.Digest]*format.Pack, len(packSet)),
		members: make(map[format.Digest]gcPackMember),
	}
	for id := range packSet {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := l.Get(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("gc read pack %s: %w", id, err)
		}
		pack, err := format.DecodePack(data)
		if err != nil {
			return nil, fmt.Errorf("gc decode pack %s: %w", id, err)
		}
		packs.packs[id] = pack
		for _, entry := range pack.Entries {
			if _, isPack := packSet[entry.Digest]; isPack {
				return nil, fmt.Errorf("%w: pack %s contains pack object %s", ErrCorruptObject, id, entry.Digest)
			}
			if _, exists := packs.members[entry.Digest]; !exists {
				packs.members[entry.Digest] = gcPackMember{pack: id, offset: entry.Offset, size: entry.Size}
			}
		}
	}
	return packs, nil
}

// markSnapshot walks one snapshot and records every reachable object digest.
func (l *Local) markSnapshot(ctx context.Context, header *format.Snapshot, marked map[format.Digest]struct{}, packs *gcPacks) error {
	read := func(digest format.Digest) ([]byte, error) {
		if member, ok := packs.members[digest]; ok {
			marked[member.pack] = struct{}{}
			pack := packs.packs[member.pack]
			return pack.Data[member.offset : member.offset+member.size], nil
		}
		return l.Get(ctx, digest)
	}
	var walkTree func(digest format.Digest) error
	walkTree = func(digest format.Digest) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		marked[digest] = struct{}{}
		data, err := read(digest)
		if err != nil {
			return fmt.Errorf("read tree %s: %w", digest, err)
		}
		tree, err := format.DecodeTree(data)
		if err != nil {
			return fmt.Errorf("decode tree %s: %w", digest, err)
		}
		for _, entry := range tree.Entries {
			switch entry.Type {
			case format.TypeDir:
				if err := walkTree(entry.Digest); err != nil {
					return err
				}
			case format.TypeFile:
				marked[entry.Digest] = struct{}{}
				fileData, err := read(entry.Digest)
				if err != nil {
					return fmt.Errorf("read file object %s: %w", entry.Digest, err)
				}
				object, err := format.DecodeFileObject(fileData, header.Layout())
				if err != nil {
					return fmt.Errorf("decode file object %s: %w", entry.Digest, err)
				}
				for _, chunk := range object.Chunks {
					marked[chunk.Digest] = struct{}{}
				}
			}
		}
		return nil
	}
	return walkTree(header.Root)
}
