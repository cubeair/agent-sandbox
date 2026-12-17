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
	"strings"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// ops is the protocol-independent half of the adapter: every method takes a
// workspace path and returns an errno, with no inode or kernel state involved.
//
// Keeping it separate is what makes the adapter testable without /dev/fuse.
// node.go is then a thin translation layer from FUSE calls to these methods.
type ops struct {
	state *state
}

// validName rejects names a directory entry cannot have. Core resolves paths and
// would accept "..", which must never come from the kernel.
func validName(name string) syscall.Errno {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return syscall.EINVAL
	}
	return 0
}

// stat reports one path without following a symlink in its last component.
// mutable reports whether this mount accepts changes.
func (o *ops) mutable() syscall.Errno {
	if o.state.cfg.ReadOnly {
		return syscall.EROFS
	}
	return 0
}

func (o *ops) stat(ctx context.Context, path string) (vfs.Attr, syscall.Errno) {
	attr, err := o.state.provider.Lstat(ctx, path)
	if err != nil {
		return vfs.Attr{}, errno(err)
	}
	return attr, 0
}

// lookup resolves one name below a directory.
func (o *ops) lookup(ctx context.Context, dir, name string) (vfs.Attr, syscall.Errno) {
	if e := validName(name); e != 0 {
		return vfs.Attr{}, e
	}
	return o.stat(ctx, joinPath(dir, name))
}

// readdir lists a directory.
func (o *ops) readdir(ctx context.Context, path string) ([]vfs.DirEntry, syscall.Errno) {
	entries, err := o.state.provider.ReadDir(ctx, path)
	if err != nil {
		return nil, errno(err)
	}
	return entries, 0
}

// open opens a file with the kernel's flags.
func (o *ops) open(ctx context.Context, path string, flags uint32, mode uint32) (Handle, openPlan, syscall.Errno) {
	attr, e := o.stat(ctx, path)
	if e != 0 {
		return nil, openPlan{}, e
	}
	if attr.Kind == vfs.KindDir {
		return nil, openPlan{}, syscall.EISDIR
	}
	plan := planOpen(flags, mode, attr, o.state.cfg)
	if plan.writable {
		if e := o.mutable(); e != 0 {
			return nil, openPlan{}, e
		}
	}
	handle, err := o.state.provider.Open(ctx, path, plan.coreFlag, plan.perm)
	if err != nil {
		return nil, openPlan{}, errno(err)
	}
	return handle, plan, 0
}

// create creates a file below dir and opens it.
func (o *ops) create(ctx context.Context, dir, name string, flags uint32, mode uint32) (Handle, vfs.Attr, openPlan, syscall.Errno) {
	if e := o.mutable(); e != 0 {
		return nil, vfs.Attr{}, openPlan{}, e
	}
	if e := validName(name); e != 0 {
		return nil, vfs.Attr{}, openPlan{}, e
	}
	path := joinPath(dir, name)
	coreFlag := openFlagsForCreate(flags)
	if coreFlag&os.O_CREATE == 0 {
		coreFlag |= os.O_CREATE
	}
	perm := os.FileMode(mode & 0o7777)
	if perm == 0 {
		perm = 0o644
	}
	handle, err := o.state.provider.Open(ctx, path, coreFlag, perm)
	if err != nil {
		return nil, vfs.Attr{}, openPlan{}, errno(err)
	}
	attr, err := handle.Stat()
	if err != nil {
		handle.Close()
		return nil, vfs.Attr{}, openPlan{}, errno(err)
	}
	return handle, attr, planOpen(flags, mode, attr, o.state.cfg), 0
}

// mkdir creates a directory.
func (o *ops) mkdir(ctx context.Context, dir, name string, mode uint32) (vfs.Attr, syscall.Errno) {
	if e := o.mutable(); e != 0 {
		return vfs.Attr{}, e
	}
	if e := validName(name); e != 0 {
		return vfs.Attr{}, e
	}
	path := joinPath(dir, name)
	perm := os.FileMode(mode & 0o7777)
	if perm == 0 {
		perm = 0o755
	}
	if err := o.state.provider.Mkdir(ctx, path, perm); err != nil {
		return vfs.Attr{}, errno(err)
	}
	return o.stat(ctx, path)
}

// remove deletes a file, symlink, or empty directory.
func (o *ops) remove(ctx context.Context, dir, name string) syscall.Errno {
	if e := o.mutable(); e != 0 {
		return e
	}
	if e := validName(name); e != 0 {
		return e
	}
	path := joinPath(dir, name)
	if err := o.state.provider.Remove(ctx, path); err != nil {
		return errno(err)
	}
	o.state.inodes.forget(path)
	return 0
}

// rename moves one entry. Flags are rejected rather than ignored: RENAME_EXCHANGE
// and RENAME_NOREPLACE have no core equivalent.
func (o *ops) rename(ctx context.Context, fromDir, name, toDir, newName string, flags uint32) syscall.Errno {
	if e := o.mutable(); e != 0 {
		return e
	}
	if flags != 0 {
		return syscall.EINVAL
	}
	if e := validName(name); e != 0 {
		return e
	}
	if e := validName(newName); e != 0 {
		return e
	}
	from := joinPath(fromDir, name)
	to := joinPath(toDir, newName)
	if err := o.state.provider.Rename(ctx, from, to); err != nil {
		return errno(err)
	}
	o.state.inodes.rename(from, to)
	return 0
}

// truncate sets the size of a file.
func (o *ops) truncate(ctx context.Context, path string, size int64) syscall.Errno {
	if e := o.mutable(); e != 0 {
		return e
	}
	if err := o.state.provider.Truncate(ctx, path, size); err != nil {
		return errno(err)
	}
	return 0
}

// readlink returns a stored link target.
func (o *ops) readlink(ctx context.Context, path string) ([]byte, syscall.Errno) {
	attr, e := o.stat(ctx, path)
	if e != 0 {
		return nil, e
	}
	if attr.Kind != vfs.KindSymlink {
		return nil, syscall.EINVAL
	}
	return []byte(attr.LinkTarget), 0
}

// statfs synthesizes mount statistics.
func (o *ops) statfs(out *fuse.StatfsOut) syscall.Errno {
	return o.state.statfs(out)
}
