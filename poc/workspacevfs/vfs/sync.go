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
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// SyncResult reports how much of a snapshot had to move between two stores.
type SyncResult struct {
	Snapshot           format.Digest `json:"snapshot"`
	Objects            int           `json:"objects"`
	TransferredObjects int           `json:"transferredObjects"`
	TransferredBytes   int64         `json:"transferredBytes"`
	ReusedObjects      int           `json:"reusedObjects"`
	Duration           time.Duration `json:"durationNs"`
	Direction          string        `json:"direction"`
}

// Push copies every object reachable from snapshot id that target does not
// already hold, then stores the header. A second snapshot that shares most
// objects with the first therefore transfers only its changed objects.
func Push(ctx context.Context, snapshots store.SnapshotStore, source store.Source, target store.Store, targetSnapshots store.SnapshotStore, id format.Digest) (SyncResult, error) {
	start := time.Now()
	result := SyncResult{Snapshot: id, Direction: "push"}
	header, err := snapshots.LoadSnapshot(ctx, id)
	if err != nil {
		return result, err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: source, MemoryBytes: 64 << 20})
	if err != nil {
		return result, err
	}
	defer cache.Close()
	digests, err := reachableObjects(ctx, header, cache)
	if err != nil {
		return result, err
	}
	for _, d := range digests {
		has, err := target.Has(ctx, d)
		if err != nil {
			return result, err
		}
		if has {
			result.Objects++
			result.ReusedObjects++
			continue
		}
		data, _, err := cache.Get(ctx, d)
		if err != nil {
			return result, err
		}
		if _, err := target.Put(ctx, d, data); err != nil {
			return result, err
		}
		result.Objects++
		result.TransferredObjects++
		result.TransferredBytes += int64(len(data))
	}
	if targetSnapshots != nil {
		if _, _, err := targetSnapshots.SaveSnapshot(ctx, header, store.SnapshotMeta{Source: "sync push"}); err != nil {
			return result, err
		}
	}
	result.Duration = time.Since(start)
	return result, nil
}

// Pull copies snapshot id and every object it needs from remote into local.
func Pull(ctx context.Context, local store.SnapshotStore, localObjects store.Store, remote store.Source, remoteSnapshots store.SnapshotStore, id format.Digest) (SyncResult, error) {
	start := time.Now()
	result := SyncResult{Snapshot: id, Direction: "pull"}
	header, err := remoteSnapshots.LoadSnapshot(ctx, id)
	if err != nil {
		return result, err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: remote, MemoryBytes: 64 << 20})
	if err != nil {
		return result, err
	}
	defer cache.Close()
	digests, err := reachableObjects(ctx, header, cache)
	if err != nil {
		return result, err
	}
	for _, d := range digests {
		has, err := localObjects.Has(ctx, d)
		if err != nil {
			return result, err
		}
		if has {
			result.Objects++
			result.ReusedObjects++
			continue
		}
		data, _, err := cache.Get(ctx, d)
		if err != nil {
			return result, err
		}
		if _, err := localObjects.Put(ctx, d, data); err != nil {
			return result, err
		}
		result.Objects++
		result.TransferredObjects++
		result.TransferredBytes += int64(len(data))
	}
	if _, _, err := local.SaveSnapshot(ctx, header, store.SnapshotMeta{Source: "sync pull"}); err != nil {
		return result, err
	}
	result.Duration = time.Since(start)
	return result, nil
}

// reachableObjects walks a snapshot tree and returns every store object digest
// it references: its pack objects plus unpacked tree/file/chunk objects.
func reachableObjects(ctx context.Context, header *format.Snapshot, reader *store.Cache) ([]format.Digest, error) {
	if err := reader.AddPacks(ctx, header.Packs); err != nil {
		return nil, fmt.Errorf("load snapshot packs: %w", err)
	}
	seen := make(map[format.Digest]struct{})
	var order []format.Digest
	addRaw := func(d format.Digest) {
		if _, ok := seen[d]; !ok {
			seen[d] = struct{}{}
			order = append(order, d)
		}
	}
	// Members travel inside their pack object; only the pack itself and
	// unpacked objects are individual store objects.
	add := func(d format.Digest) {
		if reader.IsPacked(d) {
			return
		}
		addRaw(d)
	}
	for _, pack := range header.Packs {
		addRaw(pack)
	}
	get := func(d format.Digest) ([]byte, error) {
		data, _, err := reader.Get(ctx, d)
		return data, err
	}
	var walk func(digest format.Digest) error
	walk = func(digest format.Digest) error {
		data, err := get(digest)
		if err != nil {
			return fmt.Errorf("read tree %s: %w", digest, err)
		}
		tree, err := format.DecodeTree(data)
		if err != nil {
			return fmt.Errorf("decode tree %s: %w", digest, err)
		}
		add(digest)
		for _, entry := range tree.Entries {
			switch entry.Type {
			case format.TypeDir:
				if err := walk(entry.Digest); err != nil {
					return err
				}
			case format.TypeFile:
				add(entry.Digest)
				fileData, err := get(entry.Digest)
				if err != nil {
					return fmt.Errorf("read file object %s: %w", entry.Digest, err)
				}
				object, err := format.DecodeFileObject(fileData, header.Layout())
				if err != nil {
					return fmt.Errorf("decode file object %s: %w", entry.Digest, err)
				}
				for _, chunk := range object.Chunks {
					add(chunk.Digest)
				}
			}
		}
		return nil
	}
	if err := walk(header.Root); err != nil {
		return nil, err
	}
	return order, nil
}
