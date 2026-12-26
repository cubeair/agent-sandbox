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

// Package vfs serves a snapshot as a virtual file tree with file-level
// on-demand reads, a bounded cache, a copy-on-write overlay, and snapshot,
// diff, and restore operations.
//
// The tree's metadata is loaded from tree objects at Open; file contents are
// never loaded until a read needs them, and then only the chunks the read
// covers. Writes hydrate the whole file into a local spool directory first,
// because chunks are immutable and content addressed: a partial write has to
// become a new file anyway.
//
// The package is pure Go and works on any platform whose os package supports
// os.Root, which includes Linux and macOS. It does not mount anything; the
// intended consumer is a library caller or a future FUSE adapter.
package vfs

import (
	"errors"
	"io/fs"
)

// Errors callers match with errors.Is. They are stable API: the CLI maps some
// of them to exit codes and the access layer records the rest as read failures.
var (
	// ErrNotFound reports a path that does not exist in the virtual tree.
	ErrNotFound = errors.New("path not found")

	// ErrNotDir reports that a path component is a file or symlink where a
	// directory was required.
	ErrNotDir = errors.New("not a directory")

	// ErrIsDir reports a directory where a file was required.
	ErrIsDir = errors.New("is a directory")

	// ErrNotEmpty reports a directory removal that would drop entries.
	ErrNotEmpty = errors.New("directory not empty")

	// ErrInvalid reports an operation on an entry of the wrong kind, such as
	// readlink on a regular file.
	ErrInvalid = errors.New("invalid argument")

	// ErrPathEscapes reports a path or symlink target that leaves the virtual
	// root. The VFS never follows such a link: the workspace is the boundary.
	ErrPathEscapes = errors.New("path escapes the workspace")

	// ErrSymlinkLoop reports more than MaxSymlinkHops link resolutions.
	ErrSymlinkLoop = errors.New("too many levels of symbolic links")

	// ErrReadOnly reports a write against a read-only volume.
	ErrReadOnly = errors.New("read-only volume")

	// ErrExists reports O_CREATE|O_EXCL on a path that exists.
	ErrExists = errors.New("file exists")

	// ErrChunkMissing reports a chunk the store does not have. It is
	// retryable: the store may still be receiving it.
	ErrChunkMissing = errors.New("chunk missing from store")

	// ErrChunkCorrupt reports a chunk whose bytes do not match its digest.
	ErrChunkCorrupt = errors.New("chunk failed verification")

	// ErrCorruptManifest reports a tree, file, or snapshot object that failed
	// validation. Opening or reading stops rather than returning partial data.
	ErrCorruptManifest = errors.New("corrupt snapshot metadata")

	// ErrCaseCollision reports two entries in one directory that differ only by
	// case. macOS volumes are case-insensitive by default, so restoring them
	// would silently merge two files into one.
	ErrCaseCollision = errors.New("directory entries differ only by case")

	// ErrUnsupported reports an operation this package deliberately does not
	// implement, such as mmap or exec of a virtual file.
	ErrUnsupported = errors.New("unsupported operation")

	// ErrUnstable reports a path that a concurrent rename kept replacing, so a
	// structural operation gave up instead of retrying forever.
	ErrUnstable = errors.New("path kept changing")
)

// MaxSymlinkHops bounds symlink resolution, matching the common kernel limit.
const MaxSymlinkHops = 40

// kindName returns a human readable kind for errors.
func kindName(k Kind) string {
	switch k {
	case KindDir:
		return "directory"
	case KindSymlink:
		return "symlink"
	default:
		return "file"
	}
}

// modePerm converts an entry mode to fs.FileMode.
func modePerm(mode uint32) fs.FileMode {
	return fs.FileMode(mode).Perm()
}
