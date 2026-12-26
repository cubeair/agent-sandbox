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

package access

import (
	"context"
	"fmt"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// VFSCore adapts a virtual file system to Core. The policy sees only lookups,
// prefetch, retention, and directory metadata; it cannot change read semantics.
type VFSCore struct {
	*vfs.FS
}

// Lookup returns the size and content hash of a path.
func (c VFSCore) Lookup(path string) (int64, string, bool) {
	size, digest, ok := c.FS.Lookup(path)
	return size, digest.String(), ok
}

// List reports one directory's entries without reading content.
func (c VFSCore) List(ctx context.Context, dir string) ([]ListEntry, error) {
	entries, err := c.FS.ReadDir(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make([]ListEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, ListEntry{
			Path:    joinName(dir, entry.Name),
			Name:    entry.Name,
			IsDir:   entry.Attr.Kind == vfs.KindDir,
			Size:    entry.Attr.Size,
			ModTime: entry.Attr.ModTime,
		})
	}
	return out, nil
}

// LookupBatch resolves many paths with one shared directory memo.
func (c VFSCore) LookupBatch(paths []string) ([]int64, []string, []bool, error) {
	return c.FS.LookupBatch(paths)
}

// SetRetentionBatch updates the cache mask once for many paths.
func (c VFSCore) SetRetentionBatch(ctx context.Context, paths []string, grade uint8) []error {
	return c.FS.SetRetentionBatch(ctx, paths, grade)
}

// ListMany lists directories with bounded parallelism.
func (c VFSCore) ListMany(ctx context.Context, dirs []string) ([][]ListEntry, []error) {
	entries, errs := c.FS.ReadDirBatch(ctx, dirs)
	out := make([][]ListEntry, len(entries))
	for i, dirEntries := range entries {
		if errs[i] != nil {
			continue
		}
		list := make([]ListEntry, 0, len(dirEntries))
		for _, entry := range dirEntries {
			list = append(list, ListEntry{
				Path:    joinName(dirs[i], entry.Name),
				Name:    entry.Name,
				IsDir:   entry.Attr.Kind == vfs.KindDir,
				Size:    entry.Attr.Size,
				ModTime: entry.Attr.ModTime,
			})
		}
		out[i] = list
	}
	return out, errs
}

// ChunkConfig identifies the block layout a model was written under. Block
// indices in a model mean nothing under another layout.
func (c VFSCore) ChunkConfig() string {
	layout := c.FS.Layout()
	return fmt.Sprintf("%d/%d", layout.ChunkSize, layout.SmallFileMax)
}

// ChunkSize returns the chunk size block indices refer to.
func (c VFSCore) ChunkSize() int64 { return c.FS.Layout().ChunkSize }
