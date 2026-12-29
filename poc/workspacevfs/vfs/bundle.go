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
)

// DefaultBundleBytes caps one directory bundle. A tree object holds only names,
// modes, and digests, so 512 KiB covers hundreds of directories; the cap keeps
// a single open from turning a wide tree into one huge request.
const DefaultBundleBytes = 512 << 10

// bundleBatchObjects bounds how many directory objects one batch may hold.
// Together with the byte cap it is the queue bound: the loader drains its
// frontier in batches of at most this many entries.
const bundleBatchObjects = 256

// BundleStats reports the metadata traffic of the bundled loader. It counts
// tree objects only; no file content or chunk is part of a bundle.
type BundleStats struct {
	Batches int   `json:"batches"`
	Objects int   `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

// BundleStats returns the metadata traffic of this volume's open.
func (f *FS) BundleStats() BundleStats {
	return BundleStats{
		Batches: int(f.bundleBatches.Load()),
		Objects: int(f.bundleObjects.Load()),
		Bytes:   f.bundleBytes.Load(),
	}
}

// pendingDir is one directory whose tree object has not been read yet.
type pendingDir struct {
	digest format.Digest
	node   *node
}

// loadTreeBundled reads the tree breadth first and fetches each frontier in
// batches. It requests tree objects only: the digest of a directory entry is
// the tree of that directory, never a file or a chunk.
//
// The queue is drained in batches of at most bundleBatchObjects entries and at
// most batchBytes of returned metadata. An entry that the byte budget leaves
// out is put back for the next batch, and GetBatch guarantees that one object
// is fetched per call, so the loop always makes progress.
func (f *FS) loadTreeBundled(ctx context.Context, digest format.Digest, batchBytes int64) (*node, error) {
	if batchBytes <= 0 {
		batchBytes = DefaultBundleBytes
	}
	data, err := f.loadMeta(ctx, digest, "tree")
	if err != nil {
		return nil, err
	}
	root := &node{kind: KindDir, mode: 0o755, mtime: f.now(), treeDigest: digest, seq: f.seq.Add(1)}
	queue, err := f.fillDirectory(root, data, digest)
	if err != nil {
		return nil, err
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		size := min(len(queue), bundleBatchObjects)
		batch := make([]pendingDir, size)
		copy(batch, queue[:size])
		queue = queue[size:]

		digests := make([]format.Digest, 0, len(batch))
		for _, item := range batch {
			digests = append(digests, item.digest)
		}
		objects, err := f.objects.GetBatch(ctx, digests, batchBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: tree bundle: %w", ErrCorruptManifest, err)
		}
		f.bundleBatches.Add(1)
		for _, item := range batch {
			data, ok := objects[item.digest]
			if !ok {
				// The byte budget ended the batch before this object; it goes
				// back on the queue and is fetched by the next one.
				queue = append(queue, item)
				continue
			}
			f.bundleObjects.Add(1)
			f.bundleBytes.Add(int64(len(data)))
			children, err := f.fillDirectory(item.node, data, item.digest)
			if err != nil {
				return nil, err
			}
			queue = append(queue, children...)
		}
	}
	return root, nil
}

// fillDirectory decodes one tree object into dir and returns the child
// directories whose objects still have to be read.
func (f *FS) fillDirectory(dir *node, data []byte, digest format.Digest) ([]pendingDir, error) {
	tree, err := format.DecodeTree(data)
	if err != nil {
		return nil, fmt.Errorf("%w: tree %s: %w", ErrCorruptManifest, digest, err)
	}
	dir.children = make(map[string]*node, len(tree.Entries))
	pending := make([]pendingDir, 0)
	for _, entry := range tree.Entries {
		child := &node{
			kind:   kindFromFormat(entry.Type),
			mode:   int(entry.Mode),
			mtime:  time.Unix(0, entry.ModTimeNs),
			target: entry.Target,
			size:   entry.Size,
			name:   entry.Name,
			parent: dir,
			seq:    f.seq.Add(1),
		}
		if child.kind == KindDir {
			// A directory node carries its tree digest so a later lazy load
			// can still fetch it, even though the bundle already has.
			child.treeDigest = entry.Digest
			pending = append(pending, pendingDir{digest: entry.Digest, node: child})
		} else {
			child.digest = entry.Digest
		}
		dir.children[entry.Name] = child
	}
	dir.dirLoaded.Store(true)
	return pending, nil
}
