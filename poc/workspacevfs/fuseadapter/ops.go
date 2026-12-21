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
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// ops is the FUSE half of the adapter: it translates kernel flags and fuse
// structures into calls on the shared semantic layer, and converts the answer
// back. Paths, errno meaning, and attributes live in ops; nothing here decides
// what a missing path means.
type ops struct {
	state *state
}

func (o *ops) semantics() *wops.Ops { return o.state.sem }

// mutable reports whether this mount accepts changes.
func (o *ops) mutable() syscall.Errno {
	if o.state.cfg.ReadOnly {
		return syscall.EROFS
	}
	return 0
}

func (o *ops) stat(ctx context.Context, path string) (vfs.Attr, syscall.Errno) {
	attr, err := o.semantics().Stat(ctx, path)
	if err != nil {
		return vfs.Attr{}, wops.Errno(err)
	}
	return attr, 0
}

// lookup resolves one name below a directory.
func (o *ops) lookup(ctx context.Context, dir, name string) (vfs.Attr, syscall.Errno) {
	attr, err := o.semantics().Lookup(ctx, dir, name)
	if err != nil {
		return vfs.Attr{}, wops.Errno(err)
	}
	return attr, 0
}

// readdir lists a directory.
func (o *ops) readdir(ctx context.Context, path string) ([]vfs.DirEntry, syscall.Errno) {
	entries, err := o.semantics().ReadDir(ctx, path)
	if err != nil {
		return nil, wops.Errno(err)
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
	handle, _, err := o.semantics().Open(ctx, path, plan.coreFlag, plan.perm)
	if err != nil {
		return nil, openPlan{}, wops.Errno(err)
	}
	return handle, plan, 0
}

// create creates a file below dir and opens it.
func (o *ops) create(ctx context.Context, dir, name string, flags uint32, mode uint32) (Handle, vfs.Attr, openPlan, syscall.Errno) {
	if e := o.mutable(); e != 0 {
		return nil, vfs.Attr{}, openPlan{}, e
	}
	coreFlag := openFlagsForCreate(flags)
	if coreFlag&os.O_CREATE == 0 {
		coreFlag |= os.O_CREATE
	}
	perm := os.FileMode(mode & 0o7777)
	if perm == 0 {
		perm = 0o644
	}
	handle, attr, err := o.semantics().Create(ctx, dir, name, coreFlag, perm)
	if err != nil {
		return nil, vfs.Attr{}, openPlan{}, wops.Errno(err)
	}
	return handle, attr, planOpen(flags, mode, attr, o.state.cfg), 0
}

// mkdir creates a directory.
func (o *ops) mkdir(ctx context.Context, dir, name string, mode uint32) (vfs.Attr, syscall.Errno) {
	if e := o.mutable(); e != 0 {
		return vfs.Attr{}, e
	}
	perm := os.FileMode(mode & 0o7777)
	if perm == 0 {
		perm = 0o755
	}
	attr, err := o.semantics().Mkdir(ctx, dir, name, perm)
	if err != nil {
		return vfs.Attr{}, wops.Errno(err)
	}
	return attr, 0
}

// symlink creates a link whose target is stored verbatim.
func (o *ops) symlink(ctx context.Context, dir, name, target string) (vfs.Attr, syscall.Errno) {
	attr, err := o.semantics().Symlink(ctx, dir, name, target)
	if err != nil {
		return vfs.Attr{}, wops.Errno(err)
	}
	return attr, 0
}

// chmod changes permission bits. Read-only is checked here so a transport
// cannot forget it.
func (o *ops) chmod(ctx context.Context, path string, mode uint32) syscall.Errno {
	if e := o.mutable(); e != 0 {
		return e
	}
	if err := o.semantics().Chmod(ctx, path, os.FileMode(mode&0o7777)); err != nil {
		return wops.Errno(err)
	}
	return 0
}

// chtimes changes the single recorded timestamp. Read-only is checked at this
// layer so a transport cannot forget it.
func (o *ops) chtimes(ctx context.Context, path string, atime, mtime time.Time) syscall.Errno {
	if e := o.mutable(); e != 0 {
		return e
	}
	if err := o.semantics().Chtimes(ctx, path, atime, mtime); err != nil {
		return wops.Errno(err)
	}
	return 0
}

// link creates a second name for a file's content and returns the new entry.
func (o *ops) link(ctx context.Context, dir, name, existing string) (vfs.Attr, syscall.Errno) {
	if err := o.semantics().Link(ctx, dir, name, existing); err != nil {
		return vfs.Attr{}, wops.Errno(err)
	}
	return o.lookup(ctx, dir, name)
}

// remove deletes a file, symlink, or empty directory.
func (o *ops) remove(ctx context.Context, dir, name string) syscall.Errno {
	if err := o.semantics().Remove(ctx, dir, name); err != nil {
		return wops.Errno(err)
	}
	o.state.inodes.forget(wops.Join(dir, name))
	return 0
}

// unlink deletes a file or symlink, refusing a directory.
func (o *ops) unlink(ctx context.Context, dir, name string) syscall.Errno {
	if err := o.semantics().Unlink(ctx, dir, name); err != nil {
		return wops.Errno(err)
	}
	o.state.inodes.forget(wops.Join(dir, name))
	return 0
}

// rmdir deletes an empty directory, refusing a file or symlink.
func (o *ops) rmdir(ctx context.Context, dir, name string) syscall.Errno {
	if err := o.semantics().Rmdir(ctx, dir, name); err != nil {
		return wops.Errno(err)
	}
	o.state.inodes.forget(wops.Join(dir, name))
	return 0
}

// rename moves one entry. Flags are rejected rather than ignored: RENAME_EXCHANGE
// and RENAME_NOREPLACE have no core equivalent.
func (o *ops) rename(ctx context.Context, fromDir, name, toDir, newName string, flags uint32) syscall.Errno {
	if flags != 0 {
		return syscall.EINVAL
	}
	if err := o.semantics().Rename(ctx, fromDir, name, toDir, newName); err != nil {
		return wops.Errno(err)
	}
	o.state.inodes.rename(wops.Join(fromDir, name), wops.Join(toDir, newName))
	return 0
}

// truncate sets the size of a file.
func (o *ops) truncate(ctx context.Context, path string, size int64) syscall.Errno {
	if err := o.semantics().Truncate(ctx, path, size); err != nil {
		return wops.Errno(err)
	}
	return 0
}

// readlink returns a stored link target.
func (o *ops) readlink(ctx context.Context, path string) ([]byte, syscall.Errno) {
	target, err := o.semantics().ReadLink(ctx, path)
	if err != nil {
		return nil, wops.Errno(err)
	}
	return []byte(target), 0
}

// statfs synthesizes mount statistics.
func (o *ops) statfs(out *fuse.StatfsOut) syscall.Errno {
	return o.state.statfs(out)
}
