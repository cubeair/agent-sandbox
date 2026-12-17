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
	"io/fs"
	"syscall"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// errno maps a core error to the errno the kernel should see.
//
// Every branch here is covered by errno_test.go, because a wrong mapping turns
// a clean failure into a silent one: ENOENT reported as EIO makes tools retry
// forever, and EROFS reported as EPERM makes them blame permissions.
func errno(err error) syscall.Errno {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, vfs.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, vfs.ErrNotDir):
		return syscall.ENOTDIR
	case errors.Is(err, vfs.ErrIsDir):
		return syscall.EISDIR
	case errors.Is(err, vfs.ErrNotEmpty):
		return syscall.ENOTEMPTY
	case errors.Is(err, vfs.ErrPathEscapes):
		// The workspace boundary is a permission boundary: a path or link that
		// leaves the virtual root is not "elsewhere", it is forbidden.
		return syscall.EPERM
	case errors.Is(err, vfs.ErrSymlinkLoop):
		return syscall.ELOOP
	case errors.Is(err, vfs.ErrReadOnly):
		return syscall.EROFS
	case errors.Is(err, vfs.ErrExists), errors.Is(err, fs.ErrExist):
		return syscall.EEXIST
	case errors.Is(err, vfs.ErrChunkMissing),
		errors.Is(err, vfs.ErrChunkCorrupt),
		errors.Is(err, vfs.ErrCorruptManifest):
		return syscall.EIO
	case errors.Is(err, vfs.ErrCaseCollision):
		return syscall.EINVAL
	case errors.Is(err, vfs.ErrUnsupported):
		return syscall.ENOTSUP
	case errors.Is(err, fs.ErrPermission):
		return syscall.EACCES
	case errors.Is(err, context.Canceled):
		return syscall.EINTR
	case errors.Is(err, context.DeadlineExceeded):
		return syscall.ETIMEDOUT
	case errors.Is(err, io.EOF):
		// Read paths handle EOF themselves; reaching here means an operation
		// other than read ended at EOF, which is a protocol error.
		return syscall.EIO
	default:
		return syscall.EIO
	}
}
