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

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

const setattrTimeBits = fuse.FATTR_ATIME | fuse.FATTR_MTIME | fuse.FATTR_ATIME_NOW | fuse.FATTR_MTIME_NOW

// setattrTimes extracts a time update from a FUSE setattr request. Snapshots
// record one timestamp, so atime is accepted only alongside mtime and shares
// that value; an atime-only change has no representation and is rejected.
func setattrTimes(in *fuse.SetAttrIn) (atime, mtime time.Time, ok bool) {
	if in.Valid&setattrTimeBits == 0 {
		return time.Time{}, time.Time{}, false
	}
	mtime, hasMtime := in.GetMTime()
	if !hasMtime && in.Valid&fuse.FATTR_MTIME_NOW != 0 {
		mtime = time.Now()
		hasMtime = true
	}
	if !hasMtime {
		return time.Time{}, time.Time{}, false
	}
	if a, hasAtime := in.GetATime(); hasAtime {
		atime = a
	} else if in.Valid&fuse.FATTR_ATIME_NOW != 0 {
		atime = time.Now()
	} else {
		atime = mtime
	}
	return atime, mtime, true
}

const blockSize = uint32(4096)

// fillAttr converts a core Attr into a fuse Attr.
//
// uid and gid are the mount owner's: a snapshot does not record ownership, so
// reporting anything else would invent metadata. ModTime is passed through
// unchanged; calling time.Now here would change every getattr and break make.
func fillAttr(out *fuse.Attr, attr vfs.Attr, ino uint64, uid, gid uint32) {
	out.Ino = ino
	out.Size = uint64(wops.Size(attr))
	out.Blocks = (out.Size + 511) / 512
	out.Blksize = blockSize
	out.Mode = wops.FileMode(attr)
	out.Nlink = 1
	if attr.Kind == vfs.KindDir {
		out.Nlink = 2
	}
	out.Owner = fuse.Owner{Uid: uid, Gid: gid}
	mtime := wops.ModTime(attr)
	out.Atime = uint64(mtime.Unix())
	out.Mtime = uint64(mtime.Unix())
	out.Ctime = uint64(mtime.Unix())
	out.Atimensec = uint32(mtime.Nanosecond())
	out.Mtimensec = uint32(mtime.Nanosecond())
	out.Ctimensec = uint32(mtime.Nanosecond())
}

// typeMode returns the POSIX type bits for an entry.
func typeMode(attr vfs.Attr) uint32 {
	return wops.FileMode(attr) &^ 0o7777
}

// stableMode is the type part of fs.StableAttr, which go-fuse compares to route
// node operations.
func stableMode(kind vfs.Kind) uint32 {
	switch kind {
	case vfs.KindDir:
		return wops.ModeDir | 0o755
	case vfs.KindSymlink:
		return wops.ModeLink | 0o777
	default:
		return wops.ModeFile
	}
}
