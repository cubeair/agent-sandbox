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

package ops

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"syscall"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Class is the protocol-independent meaning of a failure. Transports map a
// Class to their own vocabulary once: Errno for FUSE, NFSStatus for NFS.
//
// Classifying here rather than in each transport is what keeps ENOENT and
// NFS3ERR_NOENT from drifting apart, and keeps a corrupt chunk from being
// reported as a missing file in one transport and an I/O error in the other.
type Class uint8

// Failure classes.
const (
	ClassOK Class = iota
	ClassNotFound
	ClassNotDir
	ClassIsDir
	ClassNotEmpty
	ClassPermission
	ClassAccess
	ClassLoop
	ClassReadOnly
	ClassExists
	ClassCorrupt
	ClassInvalidName
	ClassInvalidArgument
	ClassUnsupported
	ClassCanceled
	ClassTimeout
	ClassIO
)

// Classify groups an error into one class.
func Classify(err error) Class {
	switch {
	case err == nil:
		return ClassOK
	case errors.Is(err, vfs.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return ClassNotFound
	case errors.Is(err, vfs.ErrNotDir):
		return ClassNotDir
	case errors.Is(err, vfs.ErrIsDir):
		// ErrIsDir and ErrNotDir are separate sentinels in core; keeping them
		// apart here is what lets NFS answer ISDIR for the right calls.
		return ClassIsDir
	case errors.Is(err, vfs.ErrNotEmpty):
		return ClassNotEmpty
	case errors.Is(err, vfs.ErrPathEscapes):
		// The workspace boundary is a permission boundary: a path or link that
		// leaves the virtual root is not "elsewhere", it is forbidden.
		return ClassPermission
	case errors.Is(err, fs.ErrPermission):
		return ClassAccess
	case errors.Is(err, vfs.ErrSymlinkLoop):
		return ClassLoop
	case errors.Is(err, vfs.ErrReadOnly):
		return ClassReadOnly
	case errors.Is(err, vfs.ErrExists), errors.Is(err, fs.ErrExist):
		return ClassExists
	case errors.Is(err, vfs.ErrChunkMissing),
		errors.Is(err, vfs.ErrChunkCorrupt),
		errors.Is(err, vfs.ErrCorruptManifest):
		return ClassCorrupt
	case errors.Is(err, format.ErrInvalidPath), errors.Is(err, vfs.ErrCaseCollision):
		return ClassInvalidName
	case errors.Is(err, vfs.ErrInvalid):
		return ClassInvalidArgument
	case errors.Is(err, vfs.ErrUnsupported):
		return ClassUnsupported
	case errors.Is(err, context.Canceled):
		return ClassCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return ClassTimeout
	default:
		return ClassIO
	}
}

// Errno maps an error to the errno a POSIX transport should return.
func Errno(err error) syscall.Errno {
	switch Classify(err) {
	case ClassOK:
		return 0
	case ClassNotFound:
		return syscall.ENOENT
	case ClassNotDir:
		return syscall.ENOTDIR
	case ClassIsDir:
		return syscall.EISDIR
	case ClassNotEmpty:
		return syscall.ENOTEMPTY
	case ClassPermission:
		return syscall.EPERM
	case ClassAccess:
		return syscall.EACCES
	case ClassLoop:
		return syscall.ELOOP
	case ClassReadOnly:
		return syscall.EROFS
	case ClassExists:
		return syscall.EEXIST
	case ClassCorrupt:
		return syscall.EIO
	case ClassInvalidName:
		return syscall.EINVAL
	case ClassInvalidArgument:
		return syscall.EINVAL
	case ClassUnsupported:
		// EOPNOTSUPP is the POSIX name for "this operation is not supported",
		// and the value a caller checks after a refused hard link. On Linux it
		// equals ENOTSUP; on darwin the two differ.
		return syscall.EOPNOTSUPP
	case ClassCanceled:
		return syscall.EINTR
	case ClassTimeout:
		return syscall.ETIMEDOUT
	case ClassIO:
		if errors.Is(err, io.EOF) {
			// Read paths handle EOF themselves; reaching here means an
			// operation other than read ended at EOF, which is a protocol
			// error.
			return syscall.EIO
		}
		return syscall.EIO
	default:
		return syscall.EIO
	}
}
