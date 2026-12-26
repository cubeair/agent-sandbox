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
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Node is one inode of the mounted workspace. Its path comes from the live
// go-fuse tree, so a rename needs no bookkeeping here.
type Node struct {
	fs.Inode

	state *state
	ino   uint64
}

var (
	_ fs.NodeLookuper    = (*Node)(nil)
	_ fs.NodeGetattrer   = (*Node)(nil)
	_ fs.NodeReaddirer   = (*Node)(nil)
	_ fs.NodeOpendirer   = (*Node)(nil)
	_ fs.NodeOpener      = (*Node)(nil)
	_ fs.NodeCreater     = (*Node)(nil)
	_ fs.NodeMkdirer     = (*Node)(nil)
	_ fs.NodeUnlinker    = (*Node)(nil)
	_ fs.NodeRmdirer     = (*Node)(nil)
	_ fs.NodeRenamer     = (*Node)(nil)
	_ fs.NodeReadlinker  = (*Node)(nil)
	_ fs.NodeStatfser    = (*Node)(nil)
	_ fs.NodeSetattrer   = (*Node)(nil)
	_ fs.NodeAccesser    = (*Node)(nil)
	_ fs.NodeSymlinker   = (*Node)(nil)
	_ fs.NodeMknoder     = (*Node)(nil)
	_ fs.NodeLinker      = (*Node)(nil)
	_ fs.NodeGetxattrer  = (*Node)(nil)
	_ fs.NodeSetxattrer  = (*Node)(nil)
	_ fs.NodeListxattrer = (*Node)(nil)
)

// path returns the workspace-relative path of this node. The root is "".
func (n *Node) path() string {
	return n.Inode.Path(&n.state.root.Inode)
}

func (n *Node) operations() *ops { return &ops{state: n.state} }

// Lookup resolves one name below a directory.
func (n *Node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	attr, e := n.operations().lookup(ctx, n.path(), name)
	if e != 0 {
		return nil, e
	}
	child := n.newChild(ctx, name, attr)
	n.state.fillEntry(out, attr, child.ino)
	return child.EmbeddedInode(), 0
}

// newChild builds the go-fuse inode for a child entry.
func (n *Node) newChild(ctx context.Context, name string, attr vfs.Attr) *Node {
	childPath := wops.Join(n.path(), name)
	child := &Node{state: n.state, ino: n.state.inodes.ino(childPath)}
	n.NewInode(ctx, child, fs.StableAttr{Mode: stableMode(attr.Kind), Ino: child.ino})
	return child
}

// Getattr reports metadata for this node.
//
// fstat gives the kernel's open file to this call. The core handle still knows
// the file after its path is unlinked, so the handle is the accurate source;
// without one, an inode whose path no longer resolves is answered from the last
// attributes seen for it.
func (n *Node) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if file, ok := f.(*File); ok {
		return file.Getattr(ctx, out)
	}
	attr, e := n.operations().stat(ctx, n.path())
	if e != 0 {
		// An inode whose path was unlinked no longer resolves, but the kernel can
		// still ask for its attributes.
		if e == syscall.ENOENT {
			if cached, ok := n.state.recall(n.ino); ok {
				fillAttr(&out.Attr, cached, n.ino, n.state.cfg.UID, n.state.cfg.GID)
				out.SetTimeout(n.state.cfg.AttrTimeout)
				return 0
			}
		}
		return e
	}
	n.state.remember(n.ino, attr)
	fillAttr(&out.Attr, attr, n.ino, n.state.cfg.UID, n.state.cfg.GID)
	out.SetTimeout(n.state.cfg.AttrTimeout)
	return 0
}

// Readdir lists a directory. Core has no directory paging, so the whole
// directory is read once.
func (n *Node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	dir := n.path()
	entries, e := n.operations().readdir(ctx, dir)
	if e != 0 {
		return nil, e
	}
	stream := make([]fuse.DirEntry, 0, len(entries))
	for _, entry := range entries {
		stream = append(stream, fuse.DirEntry{
			Name: entry.Name,
			Mode: typeMode(entry.Attr),
			Ino:  n.state.inodes.ino(wops.Join(dir, entry.Name)),
		})
	}
	return fs.NewListDirStream(stream), 0
}

// Opendir checks that the node is a directory before the kernel reads it.
func (n *Node) Opendir(ctx context.Context) syscall.Errno {
	attr, e := n.operations().stat(ctx, n.path())
	if e != 0 {
		return e
	}
	if attr.Kind != vfs.KindDir {
		return syscall.ENOTDIR
	}
	return 0
}

// Open opens a file and returns the per-handle flags.
func (n *Node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	handle, plan, e := n.operations().open(ctx, n.path(), flags, 0)
	if e != 0 {
		return nil, 0, e
	}
	return &File{state: n.state, handle: handle, ino: n.ino, append: plan.append, writable: plan.writable}, plan.fuseFlags, 0
}

// Create creates a file and opens it in one step.
func (n *Node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	handle, attr, plan, e := n.operations().create(ctx, n.path(), name, flags, mode)
	if e != 0 {
		return nil, nil, 0, e
	}
	child := n.newChild(ctx, name, attr)
	n.state.fillEntry(out, attr, child.ino)
	return child.EmbeddedInode(), &File{state: n.state, handle: handle, ino: child.ino, append: plan.append, writable: true}, plan.fuseFlags, 0
}

// Mkdir creates a directory.
func (n *Node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	attr, e := n.operations().mkdir(ctx, n.path(), name, mode)
	if e != 0 {
		return nil, e
	}
	child := n.newChild(ctx, name, attr)
	n.state.fillEntry(out, attr, child.ino)
	return child.EmbeddedInode(), 0
}

// Unlink removes a file or symlink. A directory is refused with EISDIR: POSIX
// unlink does not remove directories, and core's Remove does not distinguish
// them.
func (n *Node) Unlink(ctx context.Context, name string) syscall.Errno {
	return n.operations().unlink(ctx, n.path(), name)
}

// Rmdir removes an empty directory. A file or symlink is refused with ENOTDIR.
func (n *Node) Rmdir(ctx context.Context, name string) syscall.Errno {
	return n.operations().rmdir(ctx, n.path(), name)
}

// Rename moves a child. Inode numbers follow the subtree; go-fuse updates its
// own tree once this returns 0.
func (n *Node) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	target, ok := newParent.(*Node)
	if !ok {
		return syscall.EXDEV
	}
	return n.operations().rename(ctx, n.path(), name, target.path(), newName, flags)
}

// Readlink returns a stored link target without resolving it.
func (n *Node) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	return n.operations().readlink(ctx, n.path())
}

// Statfs reports space. The writable capacity is the spool filesystem's.
func (n *Node) Statfs(_ context.Context, out *fuse.StatfsOut) syscall.Errno {
	return n.operations().statfs(out)
}

// setattrBookkeeping lists the Valid bits that accompany a change without
// being one. The kernel sets FATTR_FH whenever it sends a file handle, so a
// truncate on an open file carries it; FATTR_LOCKOWNER and FATTR_CTIME are
// kernel bookkeeping; FATTR_KILL_SUIDGID asks to drop setuid bits, which a
// snapshot does not model. Rejecting those bits made every truncate that
// arrived with a handle fail with ENOTSUP.
const setattrBookkeeping = fuse.FATTR_FH | fuse.FATTR_LOCKOWNER | fuse.FATTR_CTIME | fuse.FATTR_KILL_SUIDGID

// Setattr supports size, mode, and modification-time changes. chown would have
// to invent metadata the snapshot does not store, so it stays unsupported.
func (n *Node) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	var handled uint32
	if mode, ok := in.GetMode(); ok {
		var e syscall.Errno
		if file, ok := f.(*File); ok {
			e = file.chmod(ctx, mode)
		} else {
			e = n.operations().chmod(ctx, n.path(), mode)
		}
		if e != 0 {
			return e
		}
		handled |= fuse.FATTR_MODE
	}
	if size, ok := in.GetSize(); ok {
		if n.state.cfg.ReadOnly {
			return syscall.EROFS
		}
		var e syscall.Errno
		if file, ok := f.(*File); ok {
			e = errno(file.handle.Truncate(int64(size)))
		} else {
			e = n.operations().truncate(ctx, n.path(), int64(size))
		}
		if e != 0 {
			return e
		}
		handled |= fuse.FATTR_SIZE
	}
	if in.Valid&setattrTimeBits != 0 {
		atime, mtime, ok := setattrTimes(in)
		if !ok {
			return syscall.ENOTSUP
		}
		var e syscall.Errno
		if file, ok := f.(*File); ok {
			e = file.chtimes(atime, mtime)
		} else {
			e = n.operations().chtimes(ctx, n.path(), atime, mtime)
		}
		if e != 0 {
			return e
		}
		handled |= in.Valid & setattrTimeBits
	}
	if in.Valid&^handled&^setattrBookkeeping != 0 {
		return syscall.ENOTSUP
	}
	return n.Getattr(ctx, f, out)
}

// Access lets every caller through: attributes report the mounting user for
// every entry, so there is no ownership model to enforce.
func (n *Node) Access(_ context.Context, _ uint32) syscall.Errno {
	return 0
}

// Fsync on a directory is a no-op: entries are published immediately, so there
// is nothing buffered to sync. Tools such as Node's write-file-atomic fsync the
// parent directory of a rename and fail when a filesystem answers ENOTSUP.
func (n *Node) Fsync(_ context.Context, _ fs.FileHandle, _ uint32) syscall.Errno {
	return 0
}

// Flush on a directory is a no-op for the same reason.
func (n *Node) Flush(_ context.Context, _ fs.FileHandle) syscall.Errno {
	return 0
}

// Symlink creates a link. The target is stored verbatim; the next snapshot
// records it as a symlink entry.
func (n *Node) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	attr, e := n.operations().symlink(ctx, n.path(), name, target)
	if e != 0 {
		return nil, e
	}
	child := n.newChild(ctx, name, attr)
	n.state.fillEntry(out, attr, child.ino)
	return child.EmbeddedInode(), 0
}

// Mknod is unsupported: the tree holds only files, directories, and symlinks.
func (n *Node) Mknod(_ context.Context, _ string, _ uint32, _ uint32, _ *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	return nil, syscall.ENOTSUP
}

// Link creates a second name for a file's content. The core materializes it as
// an independent copy because snapshots have no inode identity; the kernel
// expects the newly created inode back on success.
func (n *Node) Link(ctx context.Context, target fs.InodeEmbedder, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	existing := ""
	if node, ok := target.(*Node); ok {
		existing = node.path()
	}
	attr, e := n.operations().link(ctx, n.path(), name, existing)
	if e != 0 {
		return nil, e
	}
	child := n.newChild(ctx, name, attr)
	n.state.fillEntry(out, attr, child.ino)
	return child.EmbeddedInode(), 0
}

// Getxattr is unsupported.
func (n *Node) Getxattr(_ context.Context, _ string, _ []byte) (uint32, syscall.Errno) {
	return 0, syscall.ENOTSUP
}

// Setxattr is unsupported.
func (n *Node) Setxattr(_ context.Context, _ string, _ []byte, _ uint32) syscall.Errno {
	return syscall.ENOTSUP
}

// Listxattr is unsupported. DisableXAttrs keeps the kernel from asking.
func (n *Node) Listxattr(_ context.Context, _ []byte) (uint32, syscall.Errno) {
	return 0, syscall.ENOTSUP
}
