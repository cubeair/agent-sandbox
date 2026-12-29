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
	"errors"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
)

// statfs translates the shared statistics into the structure the kernel wants.
//
// The spool filesystem bounds writes, so its free space is the answer. Without
// a spool there is no writable filesystem to report; the shared layer returns
// ErrNoSpool and this returns ENOSYS rather than falling back to the mountpoint,
// which would ask this same mount for its own statistics and re-enter here
// until the process runs out of threads.
func (s *state) statfs(out *fuse.StatfsOut) syscall.Errno {
	stats, err := s.sem.StatFS()
	if err != nil {
		if errors.Is(err, wops.ErrNoSpool) {
			return syscall.ENOSYS
		}
		return wops.Errno(err)
	}
	out.Bsize = stats.Bsize
	out.Frsize = stats.Bsize
	out.Blocks = stats.Blocks
	out.Bfree = stats.Bfree
	out.Bavail = stats.Bavail
	out.Files = stats.Files
	out.Ffree = stats.Ffree
	out.NameLen = 255
	return 0
}
