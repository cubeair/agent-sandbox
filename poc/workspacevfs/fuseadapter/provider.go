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

package fuseadapter

import (
	"context"
	"os"
	"time"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Provider and Handle are the shared service interfaces from the ops package.
// The aliases keep existing callers and tests working while every transport
// uses one definition of the boundary.
type (
	// Provider is the part of the workspace VFS the transports need.
	Provider = wops.Provider

	// Handle is the part of a core file handle the transports use.
	Handle = wops.Handle
)

// CoreProvider adapts a vfs.FS to Provider.
type CoreProvider struct {
	FS *vfs.FS

	// SpoolDir is the directory core writes materialized files to. statfs
	// reports the free space of the filesystem that holds it, because that
	// filesystem, not the snapshot, bounds what the mount can store.
	SpoolDir string
}

// NewCoreProvider wraps fs. spoolDir must match the SpoolDir the volume was
// opened with; an empty value makes statfs fail with ENOSYS rather than claim
// free space the mount cannot provide.
func NewCoreProvider(fs *vfs.FS, spoolDir string) *CoreProvider {
	return &CoreProvider{FS: fs, SpoolDir: spoolDir}
}

func (p *CoreProvider) Stat(ctx context.Context, path string) (vfs.Attr, error) {
	return p.FS.Stat(ctx, path)
}

func (p *CoreProvider) Lstat(ctx context.Context, path string) (vfs.Attr, error) {
	return p.FS.Lstat(ctx, path)
}

func (p *CoreProvider) ReadDir(ctx context.Context, path string) ([]vfs.DirEntry, error) {
	return p.FS.ReadDir(ctx, path)
}

func (p *CoreProvider) Open(ctx context.Context, path string, flag int, perm os.FileMode) (Handle, error) {
	handle, err := p.FS.Open(ctx, path, flag, perm)
	if err != nil {
		return nil, err
	}
	return handle, nil
}

func (p *CoreProvider) Mkdir(ctx context.Context, path string, mode os.FileMode) error {
	return p.FS.Mkdir(ctx, path, mode)
}

func (p *CoreProvider) Symlink(ctx context.Context, path, target string) error {
	return p.FS.Symlink(ctx, path, target)
}

func (p *CoreProvider) Chmod(ctx context.Context, path string, mode os.FileMode) error {
	return p.FS.Chmod(ctx, path, mode)
}

func (p *CoreProvider) Chtimes(ctx context.Context, path string, atime, mtime time.Time) error {
	return p.FS.Chtimes(ctx, path, atime, mtime)
}

func (p *CoreProvider) Link(ctx context.Context, existing, path string) error {
	return p.FS.Link(ctx, existing, path)
}

func (p *CoreProvider) Remove(ctx context.Context, path string) error {
	return p.FS.Remove(ctx, path)
}

func (p *CoreProvider) Rename(ctx context.Context, from, to string) error {
	return p.FS.Rename(ctx, from, to)
}

func (p *CoreProvider) Truncate(ctx context.Context, path string, size int64) error {
	return p.FS.Truncate(ctx, path, size)
}

func (p *CoreProvider) TotalBytes() int64 { return p.FS.TotalBytes() }

func (p *CoreProvider) SnapshotID() string { return p.FS.SnapshotID() }
