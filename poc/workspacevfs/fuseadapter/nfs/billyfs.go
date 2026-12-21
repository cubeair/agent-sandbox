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

package nfsmount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	billy "github.com/go-git/go-billy/v5"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// FileSystem is the billy view of a workspace snapshot.
//
// It contains no path or error logic of its own: every method calls ops and
// translates the answer. That is what keeps the FUSE and NFS transports
// behaving the same on a rename that replaces its target.
type FileSystem struct {
	sem  *wops.Ops
	ctx  context.Context
	inos *inoTable
	uid  uint32
	gid  uint32
}

func newFileSystem(ctx context.Context, sem *wops.Ops, uid, gid uint32) *FileSystem {
	return &FileSystem{sem: sem, ctx: ctx, inos: newInoTable(), uid: uid, gid: gid}
}

// Join joins path components into a virtual path. The mount root is "".
//
// go-nfs builds every path by joining components it decoded from a handle, so
// the result never carries a leading slash. Trimming one here keeps a caller
// that passes an absolute path from escaping the export.
func (b *FileSystem) Join(elem ...string) string {
	parts := make([]string, 0, len(elem))
	for _, e := range elem {
		e = strings.Trim(e, "/")
		if e == "" || e == "." {
			continue
		}
		parts = append(parts, e)
	}
	return strings.Join(parts, "/")
}

// Root reports the virtual root. NFS never calls it; billy requires it.
func (b *FileSystem) Root() string { return "/" }

// Create creates or truncates a file, which is what NFS UNCHECKED create means.
func (b *FileSystem) Create(filename string) (billy.File, error) {
	return b.open(filename, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (b *FileSystem) Open(filename string) (billy.File, error) {
	return b.open(filename, os.O_RDONLY, 0)
}

// OpenFile opens a file with the caller's flags.
//
// go-nfs asks for O_WRONLY|O_EXCL when it truncates for SETATTR(size), even
// though it does not ask for O_CREATE. O_EXCL without O_CREATE has no meaning
// in POSIX and core rejects it, so the flag is dropped here. Every other flag
// reaches core unchanged.
func (b *FileSystem) OpenFile(filename string, flag int, perm os.FileMode) (billy.File, error) {
	if flag&os.O_CREATE == 0 {
		flag &^= os.O_EXCL
	}
	return b.open(filename, flag, perm)
}

func (b *FileSystem) open(filename string, flag int, perm os.FileMode) (billy.File, error) {
	rel, err := b.resolvePath(filename, flag&os.O_CREATE != 0)
	if err != nil {
		return nil, osPathError("open", filename, err)
	}
	var handle wops.Handle
	if flag&os.O_CREATE != 0 {
		handle, _, err = b.sem.Create(b.ctx, wops.Parent(rel), wops.Base(rel), flag, perm)
	} else {
		handle, _, err = b.sem.Open(b.ctx, rel, flag, perm)
	}
	if err != nil {
		return nil, osPathError("open", filename, err)
	}
	// Record the file id now so a handle taken before the first lookup keeps
	// the same identity afterwards.
	b.inos.ino(rel)
	return &File{handle: handle, path: rel}, nil
}

func (b *FileSystem) Stat(filename string) (os.FileInfo, error) {
	return b.stat("stat", filename)
}

func (b *FileSystem) Lstat(filename string) (os.FileInfo, error) {
	return b.stat("lstat", filename)
}

func (b *FileSystem) stat(op, filename string) (os.FileInfo, error) {
	rel, err := b.sem.Resolve(b.ctx, filename)
	if err != nil {
		return nil, osPathError(op, filename, err)
	}
	attr, err := b.sem.Stat(b.ctx, rel)
	if err != nil {
		return nil, osPathError(op, filename, err)
	}
	return b.info(rel, attr), nil
}

// info builds the FileInfo for rel. The name is the base name because that is
// what a directory entry reports.
func (b *FileSystem) info(rel string, attr wops.Attr) fileInfo {
	return fileInfo{
		name: wops.Base(rel),
		attr: attr,
		ino:  b.inos.ino(rel),
		uid:  b.uid,
		gid:  b.gid,
	}
}

// ReadDir lists a directory, sorted the way billy promises.
func (b *FileSystem) ReadDir(path string) ([]os.FileInfo, error) {
	rel, err := b.sem.Resolve(b.ctx, path)
	if err != nil {
		return nil, osPathError("readdir", path, err)
	}
	entries, err := b.sem.ReadDir(b.ctx, rel)
	if err != nil {
		return nil, osPathError("readdir", path, err)
	}
	out := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		out = append(out, b.info(wops.Join(rel, entry.Name), entry.Attr))
	}
	slices.SortFunc(out, func(a, c os.FileInfo) int {
		return strings.Compare(a.Name(), c.Name())
	})
	return out, nil
}

// resolvePath resolves an existing path with case folding when enabled. A
// creation that names a missing final component falls back to folding only the
// parent, because the new name has no existing spelling to match.
func (b *FileSystem) resolvePath(filename string, create bool) (string, error) {
	rel, err := b.sem.Resolve(b.ctx, filename)
	if err == nil || !create || !errors.Is(err, vfs.ErrNotFound) {
		return rel, err
	}
	return b.sem.ResolveParent(b.ctx, filename)
}

// MkdirAll creates one directory. The parent must exist.
//
// NFS MKDIR means "make this directory", not "make every missing parent".
// Creating intermediates would accept paths the client never proved, so the
// call goes to ops.Mkdir, which is single level.
func (b *FileSystem) MkdirAll(filename string, perm os.FileMode) error {
	rel, err := b.resolvePath(filename, true)
	if err != nil {
		return osPathError("mkdir", filename, err)
	}
	if rel == "" {
		return nil
	}
	if attr, err := b.sem.Stat(b.ctx, rel); err == nil {
		if attr.Kind == vfs.KindDir {
			return nil
		}
		return &os.PathError{Op: "mkdir", Path: filename, Err: os.ErrExist}
	}
	if _, err := b.sem.Mkdir(b.ctx, wops.Parent(rel), wops.Base(rel), perm); err != nil {
		return osPathError("mkdir", filename, err)
	}
	return nil
}

func (b *FileSystem) Rename(oldpath, newpath string) error {
	from, err := b.sem.Resolve(b.ctx, oldpath)
	if err != nil {
		return osPathError("rename", oldpath, err)
	}
	to, err := b.resolvePath(newpath, true)
	if err != nil {
		return osPathError("rename", newpath, err)
	}
	if err := b.sem.RenamePath(b.ctx, from, to); err != nil {
		return osPathError("rename", oldpath, err)
	}
	b.inos.rename(from, to)
	return nil
}

func (b *FileSystem) Remove(filename string) error {
	rel, err := b.sem.Resolve(b.ctx, filename)
	if err != nil {
		return osPathError("remove", filename, err)
	}
	if err := b.sem.RemovePath(b.ctx, rel); err != nil {
		return osPathError("remove", filename, err)
	}
	b.inos.forget(rel)
	return nil
}

func (b *FileSystem) Symlink(target, link string) error {
	rel, err := b.resolvePath(link, true)
	if err != nil {
		return osPathError("symlink", link, err)
	}
	if _, err := b.sem.Symlink(b.ctx, wops.Parent(rel), wops.Base(rel), target); err != nil {
		return osPathError("symlink", link, err)
	}
	return nil
}

func (b *FileSystem) Readlink(link string) (string, error) {
	target, err := b.sem.ReadLink(b.ctx, link)
	if err != nil {
		return "", osPathError("readlink", link, err)
	}
	return target, nil
}

// TempFile is not part of the NFS protocol; go-nfs never calls it.
func (b *FileSystem) TempFile(_, _ string) (billy.File, error) {
	return nil, fmt.Errorf("%w: temp file", billy.ErrNotSupported)
}

// Chroot would re-root the export. NFS has one export, so a second root is a
// caller mistake rather than a feature.
func (b *FileSystem) Chroot(_ string) (billy.Filesystem, error) {
	return nil, fmt.Errorf("%w: chroot", billy.ErrNotSupported)
}

// Capabilities tells go-nfs what to advertise before it calls anything. A
// read-only mount omits every mutating capability, so the server answers ROFS
// instead of letting a write reach ops and fail there.
func (b *FileSystem) Capabilities() billy.Capability {
	if b.sem.Config().ReadOnly {
		return billy.ReadCapability | billy.SeekCapability
	}
	return billy.WriteCapability | billy.ReadCapability |
		billy.ReadAndWriteCapability | billy.SeekCapability | billy.TruncateCapability
}

// ensure the compile-time contract is obvious when the interface changes.
var _ billy.Filesystem = (*FileSystem)(nil)
