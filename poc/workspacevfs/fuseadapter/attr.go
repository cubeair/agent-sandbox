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
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Mode bits for the entry kinds a workspace snapshot can hold.
const (
	modeDir   = uint32(0o040000)
	modeFile  = uint32(0o100000)
	modeLink  = uint32(0o120000)
	blockSize = uint32(4096)
)

// fillAttr converts a core Attr into a fuse Attr.
//
// uid and gid are the mount owner's: a snapshot does not record ownership, so
// reporting anything else would invent metadata. ModTime is passed through
// unchanged; calling time.Now here would change every getattr and break make.
func fillAttr(out *fuse.Attr, attr vfs.Attr, ino uint64, uid, gid uint32) {
	out.Ino = ino
	out.Size = uint64(attr.Size)
	if attr.Kind == vfs.KindDir {
		out.Size = 0
	}
	out.Blocks = (out.Size + 511) / 512
	out.Blksize = blockSize
	out.Mode = typeMode(attr) | uint32(attr.Mode)&0o7777
	out.Nlink = 1
	if attr.Kind == vfs.KindDir {
		out.Nlink = 2
	}
	out.Owner = fuse.Owner{Uid: uid, Gid: gid}
	mtime := attr.ModTime
	if mtime.IsZero() {
		mtime = time.Unix(0, 0)
	}
	out.Atime = uint64(mtime.Unix())
	out.Mtime = uint64(mtime.Unix())
	out.Ctime = uint64(mtime.Unix())
	out.Atimensec = uint32(mtime.Nanosecond())
	out.Mtimensec = uint32(mtime.Nanosecond())
	out.Ctimensec = uint32(mtime.Nanosecond())
}

// typeMode returns the POSIX type bits for an entry. Core stores only
// permission bits in Attr.Mode, so the adapter adds the type.
func typeMode(attr vfs.Attr) uint32 {
	switch attr.Kind {
	case vfs.KindDir:
		return modeDir
	case vfs.KindSymlink:
		return modeLink
	default:
		return modeFile
	}
}

// stableMode is the type part of fs.StableAttr, which go-fuse compares to route
// node operations.
func stableMode(kind vfs.Kind) uint32 {
	switch kind {
	case vfs.KindDir:
		return modeDir | 0o755
	case vfs.KindSymlink:
		return modeLink | 0o777
	default:
		return modeFile
	}
}
