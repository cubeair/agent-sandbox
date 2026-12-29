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

// VerifyResult reports what a full verification read.
type VerifyResult struct {
	Trees    int
	Files    int
	Chunks   int
	Bytes    int64
	Duration time.Duration
}

// Verify reads every object of a snapshot and checks it end to end: each tree
// and file object decodes, each chunk hashes to its digest, and the counts
// match the header.
//
// Verification reads chunk bytes, so it is a recovery tool and a test oracle,
// not something the read path does. It never writes to a workspace.
func Verify(ctx context.Context, snapshots store.SnapshotStore, objects *store.Cache, id format.Digest) (VerifyResult, error) {
	start := time.Now()
	result := VerifyResult{}
	snapshot, err := snapshots.LoadSnapshot(ctx, id)
	if err != nil {
		return result, fmt.Errorf("load snapshot: %w", err)
	}
	if err := objects.AddPacks(ctx, snapshot.Packs); err != nil {
		return result, fmt.Errorf("load snapshot packs: %w", err)
	}
	verifier := &verifier{
		objects: objects,
		layout:  snapshot.Layout(),
		chunks:  make(map[format.Digest]struct{}),
		result:  &result,
		stats:   format.Stats{},
	}
	if err := verifier.walkTree(ctx, snapshot.Root); err != nil {
		return result, err
	}
	result.Chunks = len(verifier.chunks)
	result.Bytes = verifier.stats.Bytes
	result.Duration = time.Since(start)
	verifier.stats.Chunks = len(verifier.chunks)
	if verifier.stats != snapshot.Stats {
		return result, fmt.Errorf("%w: snapshot header says %+v, the objects say %+v", ErrCorruptManifest, snapshot.Stats, verifier.stats)
	}
	return result, nil
}

// verifier accumulates what it saw while walking.
type verifier struct {
	objects *store.Cache
	layout  format.Layout
	chunks  map[format.Digest]struct{}
	result  *VerifyResult
	stats   format.Stats
}

// walkTree verifies one directory and its subtree.
func (v *verifier) walkTree(ctx context.Context, digest format.Digest) error {
	tree, err := loadTreeObject(ctx, v.objects, digest)
	if err != nil {
		return err
	}
	v.result.Trees++
	v.stats.Dirs++
	for _, entry := range tree.Entries {
		switch entry.Type {
		case format.TypeDir:
			if err := v.walkTree(ctx, entry.Digest); err != nil {
				return err
			}
		case format.TypeFile:
			if err := v.verifyFile(ctx, entry); err != nil {
				return err
			}
			v.result.Files++
			v.stats.Files++
			v.stats.Bytes += entry.Size
		case format.TypeSymlink:
			v.stats.Symlinks++
		}
	}
	return nil
}

// verifyFile reads one file object and every chunk it references.
func (v *verifier) verifyFile(ctx context.Context, entry format.Entry) error {
	data, _, err := v.objects.Get(ctx, entry.Digest)
	if err != nil {
		return fmt.Errorf("%w: file object %s: %w", ErrCorruptManifest, entry.Digest, err)
	}
	object, err := format.DecodeFileObject(data, v.layout)
	if err != nil {
		return fmt.Errorf("%w: file object %s: %w", ErrCorruptManifest, entry.Digest, err)
	}
	if object.Size != entry.Size {
		return fmt.Errorf("%w: file object %s is %d bytes, its entry says %d", ErrCorruptManifest, entry.Digest, object.Size, entry.Size)
	}
	for _, chunk := range object.Chunks {
		content, _, err := v.objects.Get(ctx, chunk.Digest)
		if err != nil {
			return mapChunkError(chunk.Digest, err)
		}
		if int64(len(content)) != chunk.Size {
			return fmt.Errorf("%w: chunk %s is %d bytes, the file object says %d", ErrChunkCorrupt, chunk.Digest, len(content), chunk.Size)
		}
		if _, ok := v.chunks[chunk.Digest]; !ok {
			v.chunks[chunk.Digest] = struct{}{}
			v.stats.ChunkBytes += chunk.Size
		}
	}
	return nil
}
