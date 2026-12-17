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

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Provider is the part of the workspace VFS the adapter needs. It exists so the
// node and file logic can be tested with a mock, without a store, a snapshot, or
// /dev/fuse.
type Provider interface {
	Stat(ctx context.Context, path string) (vfs.Attr, error)
	// Lstat reports a path without following a symlink in its last component.
	// The kernel resolves links itself after Readlink, so lookups must not
	// resolve them here.
	Lstat(ctx context.Context, path string) (vfs.Attr, error)
	ReadDir(ctx context.Context, path string) ([]vfs.DirEntry, error)
	Open(ctx context.Context, path string, flag int, perm os.FileMode) (Handle, error)
	Mkdir(ctx context.Context, path string, mode os.FileMode) error
	Remove(ctx context.Context, path string) error
	Rename(ctx context.Context, from, to string) error
	Truncate(ctx context.Context, path string, size int64) error

	// TotalBytes is the logical size of the snapshot, used to size statfs.
	TotalBytes() int64
	// SnapshotID identifies the mounted snapshot.
	SnapshotID() string
}

// Handle is the part of a core file handle the adapter uses.
//
// ReadAt and WriteAt take an explicit offset because FUSE carries one per
// request, and a handle with its own cursor would race between threads. The
// adapter never calls Read, Write, or Seek.
type Handle interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Truncate(size int64) error
	Sync() error
	Close() error
	Stat() (vfs.Attr, error)
	Path() string
}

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
