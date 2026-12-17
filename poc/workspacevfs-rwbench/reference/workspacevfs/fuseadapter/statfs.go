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
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"
)

// diskSpace is the writable capacity of one filesystem, in blocks.
type diskSpace struct {
	Blocks uint64
	Bfree  uint64
	Bavail uint64
	Files  uint64
	Ffree  uint64
	Bsize  uint32
}

// statfs synthesizes the mount's statistics.
//
// The snapshot contributes logical occupancy only: its bytes are not on the
// local disk until a file is materialized. Everything the mount can actually
// write lives in the spool directory, so f_bavail and f_bfree must come from
// that filesystem. Reporting the snapshot size as free space is the mistake
// that makes an agent write 20 GB into a 2 GB volume.
func (s *state) statfs(out *fuse.StatfsOut) syscall.Errno {
	spool := s.cfg.SpoolDir
	if spool == "" {
		// Without a spool there is no writable filesystem to report. Falling
		// back to the mountpoint would call statfs on this same FUSE mount and
		// re-enter this function until the process runs out of threads.
		return syscall.ENOSYS
	}
	space, err := diskSpaceOf(spool)
	if err != nil {
		return errno(err)
	}
	bsize := space.Bsize
	if bsize == 0 {
		bsize = blockSize
	}
	virtual := uint64(0)
	if total := s.provider.TotalBytes(); total > 0 {
		virtual = uint64(total+int64(bsize)-1) / uint64(bsize)
	}
	out.Bsize = bsize
	out.Frsize = bsize
	out.Blocks = space.Blocks + virtual
	out.Bfree = space.Bfree
	out.Bavail = space.Bavail
	out.Files = space.Files
	out.Ffree = space.Ffree
	out.NameLen = 255
	return 0
}
