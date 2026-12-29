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
	"errors"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
)

// File is one open file. It wraps exactly one core handle and never keeps a
// cursor: FUSE sends an offset with every read and write, and a shared cursor
// would race between kernel threads.
type File struct {
	state  *state
	handle Handle

	// ino is the inode number of the file this handle was opened for. Attributes
	// are recorded under it rather than under the path: after an unlink the path
	// is gone, and resolving it again would hand out a second number and leave
	// the one the kernel still holds with a stale size.
	ino uint64

	// append mirrors O_APPEND. Core is not given O_APPEND, so the adapter turns
	// each write into a WriteAt at the current size. The lock makes that
	// read-then-write atomic within this process; it says nothing about other
	// processes, which matches core's documented single-writer assumption.
	append   bool
	writable bool
}

var (
	_ fs.FileReader          = (*File)(nil)
	_ fs.FileWriter          = (*File)(nil)
	_ fs.FileFlusher         = (*File)(nil)
	_ fs.FileFsyncer         = (*File)(nil)
	_ fs.FileReleaser        = (*File)(nil)
	_ fs.FileGetattrer       = (*File)(nil)
	_ fs.FileSetattrer       = (*File)(nil)
	_ fs.FilePassthroughFder = (*File)(nil)
)

// Read serves one FUSE read at the offset the kernel asked for.
//
// A short read that ends at EOF succeeds: the bytes are the answer, and the
// kernel asks again only if it needs more. Only a read that moved no bytes at
// the end of the file returns no data.
func (f *File) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, err := f.handle.ReadAt(dest, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errno(err)
	}
	// io.EOF means the kernel asked at or past the end: the bytes already
	// copied, including none, are the answer.
	return fuse.ReadResultData(dest[:n]), 0
}

// Write serves one FUSE write. O_APPEND is resolved here, not in core.
func (f *File) Write(_ context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if f.state.cfg.ReadOnly {
		return 0, syscall.EROFS
	}
	if f.append {
		// One lock per mount, not per handle: every append from every caller of
		// this mount has to pick its offset after the previous append landed.
		f.state.appendMu.Lock()
		defer f.state.appendMu.Unlock()
		attr, err := f.handle.Stat()
		if err != nil {
			return 0, errno(err)
		}
		off = attr.Size
	}
	n, err := f.handle.WriteAt(data, off)
	if err != nil {
		return uint32(n), errno(err)
	}
	if attr, statErr := f.handle.Stat(); statErr == nil {
		f.state.remember(f.ino, attr)
	}
	return uint32(n), 0
}

// Flush has nothing to do: core writes through to the spool immediately, so
// there is no user-space buffer that a close would otherwise lose.
func (f *File) Flush(_ context.Context) syscall.Errno {
	return 0
}

// Fsync makes the spool durable for a writable handle. A read-only handle has
// immutable content, so there is nothing to sync and no reason to fail.
func (f *File) Fsync(_ context.Context, _ uint32) syscall.Errno {
	if !f.writable {
		return 0
	}
	if err := f.handle.Sync(); err != nil {
		return errno(err)
	}
	return 0
}

// Release closes the core handle. It is safe to call more than once.
func (f *File) Release(_ context.Context) syscall.Errno {
	if err := f.handle.Close(); err != nil {
		return errno(err)
	}
	return 0
}

// Getattr reports the attributes of the open file, so fstat works on a file
// that was unlinked after it was opened.
func (f *File) Getattr(_ context.Context, out *fuse.AttrOut) syscall.Errno {
	attr, err := f.handle.Stat()
	if err != nil {
		return errno(err)
	}
	f.state.remember(f.ino, attr)
	fillAttr(&out.Attr, attr, f.ino, f.state.cfg.UID, f.state.cfg.GID)
	out.SetTimeout(f.state.cfg.AttrTimeout)
	return 0
}

// Setattr supports truncation, mode, and modification-time changes through the
// handle, and rejects everything else.
func (f *File) Setattr(ctx context.Context, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if f.state.cfg.ReadOnly {
		return syscall.EROFS
	}
	var handled uint32
	if mode, ok := in.GetMode(); ok {
		if e := f.chmod(ctx, mode); e != 0 {
			return e
		}
		handled |= fuse.FATTR_MODE
	}
	if size, ok := in.GetSize(); ok {
		if err := f.handle.Truncate(int64(size)); err != nil {
			return errno(err)
		}
		handled |= fuse.FATTR_SIZE
	}
	if in.Valid&setattrTimeBits != 0 {
		atime, mtime, ok := setattrTimes(in)
		if !ok {
			return syscall.ENOTSUP
		}
		if e := f.chtimes(atime, mtime); e != 0 {
			return e
		}
		handled |= in.Valid & setattrTimeBits
	}
	if in.Valid&^handled&^setattrBookkeeping != 0 {
		return syscall.ENOTSUP
	}
	return f.Getattr(ctx, out)
}

// chmod changes the permission bits of the open file. It goes through the
// handle rather than the path the handle was opened with: a rename between open
// and fchmod would otherwise apply the change to whatever file now has that
// path.
func (f *File) chmod(_ context.Context, mode uint32) syscall.Errno {
	if f.state.cfg.ReadOnly {
		return syscall.EROFS
	}
	if err := f.handle.Chmod(os.FileMode(mode & 0o7777)); err != nil {
		return wops.Errno(err)
	}
	return 0
}

// chtimes changes the timestamp of the open file through its handle, so a
// rename between open and futimens cannot retarget the change.
func (f *File) chtimes(atime, mtime time.Time) syscall.Errno {
	if f.state.cfg.ReadOnly {
		return syscall.EROFS
	}
	if err := f.handle.Chtimes(atime, mtime); err != nil {
		return wops.Errno(err)
	}
	return 0
}

// PassthroughFd always declines. Handing the host descriptor to the kernel
// would bypass on-demand reads, the access journal, and the materialization
// accounting this adapter exists to provide.
func (f *File) PassthroughFd() (int, bool) {
	return 0, false
}
