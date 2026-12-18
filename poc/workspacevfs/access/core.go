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

// ChunkConfig identifies the block layout a model was written under. Block
// indices in a model mean nothing under another layout.
func (c VFSCore) ChunkConfig() string {
	layout := c.FS.Layout()
	return fmt.Sprintf("%d/%d", layout.ChunkSize, layout.SmallFileMax)
}

// ChunkSize returns the chunk size block indices refer to.
func (c VFSCore) ChunkSize() int64 { return c.FS.Layout().ChunkSize }
