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

package main

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"os"
	"path"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// fuseBackend is shared by every node of one mount.
type fuseBackend struct {
	volume *vfs.FS
	mount  string
}

// fuseNode is one path of the virtual tree exposed through FUSE.
type fuseNode struct {
	fs.Inode
	backend *fuseBackend
	path    string
}

// inodeFor derives a stable inode number from the virtual path.
func inodeFor(p string) uint64 {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(p))
	value := hash.Sum64()
	if value == 0 {
		return 1
	}
	return value
}

// childPath joins a FUSE name to a node path.
func childPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return path.Join(parent, name)
}

// modeBits maps a virtual kind to the FUSE type bits.
func modeBits(kind vfs.Kind) uint32 {
	switch kind {
	case vfs.KindDir:
		return syscall.S_IFDIR
	case vfs.KindSymlink:
		return syscall.S_IFLNK
	default:
		return syscall.S_IFREG
	}
}

// errno maps VFS errors to the errno a caller expects.
func errno(err error) syscall.Errno {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, vfs.ErrNotFound):
		return syscall.ENOENT
	case errors.Is(err, vfs.ErrNotDir):
		return syscall.ENOTDIR
	case errors.Is(err, vfs.ErrIsDir):
		return syscall.EISDIR
	case errors.Is(err, vfs.ErrNotEmpty):
		return syscall.ENOTEMPTY
	case errors.Is(err, vfs.ErrExists):
		return syscall.EEXIST
	case errors.Is(err, vfs.ErrReadOnly):
		return syscall.EROFS
	case errors.Is(err, vfs.ErrSymlinkLoop):
		return syscall.ELOOP
	case errors.Is(err, vfs.ErrUnsupported):
		return syscall.EOPNOTSUPP
	case errors.Is(err, os.ErrPermission):
		return syscall.EACCES
	case errors.Is(err, context.Canceled):
		return syscall.EINTR
	default:
		return syscall.EIO
	}
}

// fillAttr copies virtual metadata into a FUSE attribute record.
func fillAttr(out *fuse.Attr, attr vfs.Attr, p string) {
	out.Ino = inodeFor(p)
	out.Mode = modeBits(attr.Kind) | uint32(attr.Mode)
	out.Size = uint64(attr.Size)
	out.Blocks = uint64((attr.Size + 511) / 512)
	out.Nlink = 1
	if attr.Kind == vfs.KindDir {
		out.Nlink = 2
	}
	seconds := uint64(attr.ModTime.Unix())
	out.Mtime = seconds
	out.Atime = seconds
	out.Ctime = seconds
	out.Mtimensec = uint32(attr.ModTime.Nanosecond())
	out.Blksize = 128 << 10
}

// stableAttr is what go-fuse caches for a node.
func stableAttr(attr vfs.Attr, p string) fs.StableAttr {
	return fs.StableAttr{Mode: modeBits(attr.Kind), Ino: inodeFor(p)}
}

// Getattr reports the metadata of a path.
func (n *fuseNode) Getattr(ctx context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	attr, err := n.backend.volume.Stat(ctx, n.path)
	if err != nil {
		return errno(err)
	}
	fillAttr(&out.Attr, attr, n.path)
	return 0
}

// Lookup resolves one name below a directory.
func (n *fuseNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	p := childPath(n.path, name)
	attr, err := n.backend.volume.Stat(ctx, p)
	if err != nil {
		return nil, errno(err)
	}
	fillAttr(&out.Attr, attr, p)
	child := &fuseNode{backend: n.backend, path: p}
	return n.NewInode(ctx, child, stableAttr(attr, p)), 0
}

// Readdir lists a directory.
func (n *fuseNode) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	entries, err := n.backend.volume.ReadDir(ctx, n.path)
	if err != nil {
		return nil, errno(err)
	}
	out := make([]fuse.DirEntry, 0, len(entries))
	for _, entry := range entries {
		p := childPath(n.path, entry.Name)
		out = append(out, fuse.DirEntry{Name: entry.Name, Mode: modeBits(entry.Attr.Kind), Ino: inodeFor(p)})
	}
	return fs.NewListDirStream(out), 0
}

// Readlink returns a symlink target.
func (n *fuseNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	attr, err := n.backend.volume.Stat(ctx, n.path)
	if err != nil {
		return nil, errno(err)
	}
	if attr.Kind != vfs.KindSymlink {
		return nil, syscall.EINVAL
	}
	return []byte(attr.LinkTarget), 0
}

// Open opens a file for reading or writing. Opening for writing hydrates the
// file into the VFS spool, which is exactly the overlay the in-process variant
// uses.
func (n *fuseNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	handle, err := n.backend.volume.Open(ctx, n.path, int(flags), 0o644)
	if err != nil {
		return nil, 0, errno(err)
	}
	return &fuseHandle{handle: handle}, 0, 0
}

// Create creates a file and returns a handle.
func (n *fuseNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	p := childPath(n.path, name)
	handle, err := n.backend.volume.Open(ctx, p, int(flags)|os.O_CREATE, os.FileMode(mode))
	if err != nil {
		return nil, nil, 0, errno(err)
	}
	attr, err := n.backend.volume.Stat(ctx, p)
	if err != nil {
		handle.Close()
		return nil, nil, 0, errno(err)
	}
	fillAttr(&out.Attr, attr, p)
	child := &fuseNode{backend: n.backend, path: p}
	return n.NewInode(ctx, child, stableAttr(attr, p)), &fuseHandle{handle: handle}, 0, 0
}

// Mkdir creates a directory.
func (n *fuseNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	p := childPath(n.path, name)
	if err := n.backend.volume.Mkdir(ctx, p, os.FileMode(mode)); err != nil {
		return nil, errno(err)
	}
	attr, err := n.backend.volume.Stat(ctx, p)
	if err != nil {
		return nil, errno(err)
	}
	fillAttr(&out.Attr, attr, p)
	child := &fuseNode{backend: n.backend, path: p}
	return n.NewInode(ctx, child, stableAttr(attr, p)), 0
}

// Unlink removes a file.
func (n *fuseNode) Unlink(ctx context.Context, name string) syscall.Errno {
	return errno(n.backend.volume.Remove(ctx, childPath(n.path, name)))
}

// Rmdir removes a directory.
func (n *fuseNode) Rmdir(ctx context.Context, name string) syscall.Errno {
	return errno(n.backend.volume.Remove(ctx, childPath(n.path, name)))
}

// Rename moves a file or directory.
func (n *fuseNode) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, _ uint32) syscall.Errno {
	target, ok := newParent.(*fuseNode)
	if !ok {
		return syscall.EXDEV
	}
	return errno(n.backend.volume.Rename(ctx, childPath(n.path, name), childPath(target.path, newName)))
}

// Setattr implements truncate and ignores timestamp and permission changes,
// which the VFS does not model.
func (n *fuseNode) Setattr(ctx context.Context, _ fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if size, ok := in.GetSize(); ok {
		if err := n.backend.volume.Truncate(ctx, n.path, int64(size)); err != nil {
			return errno(err)
		}
	}
	attr, err := n.backend.volume.Stat(ctx, n.path)
	if err != nil {
		return errno(err)
	}
	fillAttr(&out.Attr, attr, n.path)
	return 0
}

// fuseHandle forwards read and write calls to the VFS handle.
type fuseHandle struct {
	handle *vfs.Handle
}

// Read reads a range of the file.
func (h *fuseHandle) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, err := h.handle.ReadAt(dest, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errno(err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

// Write writes a range of the file.
func (h *fuseHandle) Write(_ context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	n, err := h.handle.WriteAt(data, off)
	if err != nil {
		return uint32(n), errno(err)
	}
	return uint32(n), 0
}

// Flush is a no-op: the VFS has no delayed state to flush.
func (h *fuseHandle) Flush(_ context.Context) syscall.Errno { return 0 }

// Fsync syncs the spool file.
func (h *fuseHandle) Fsync(_ context.Context, _ uint32) syscall.Errno {
	if err := h.handle.Sync(); err != nil {
		return errno(err)
	}
	return 0
}

// Release closes the VFS handle.
func (h *fuseHandle) Release(_ context.Context) syscall.Errno {
	if err := h.handle.Close(); err != nil {
		return errno(err)
	}
	return 0
}

// Setattr truncates through an open handle.
func (h *fuseHandle) Setattr(_ context.Context, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if size, ok := in.GetSize(); ok {
		if err := h.handle.Truncate(int64(size)); err != nil {
			return errno(err)
		}
	}
	attr, err := h.handle.Stat()
	if err != nil {
		return errno(err)
	}
	fillAttr(&out.Attr, attr, h.handle.Path())
	return 0
}

// mountTime is a small helper so the caller can record how long mounting cost.
func mountTime(start time.Time) int64 { return time.Since(start).Microseconds() }
