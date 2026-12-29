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
	"os"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// openPlan is the translation of FUSE open flags into what core and the kernel
// need.
type openPlan struct {
	// coreFlag is what core sees. O_APPEND is removed: core keeps one cursor per
	// handle, and FUSE sends an offset with every write.
	coreFlag int
	perm     os.FileMode
	writable bool
	append   bool

	fuseFlags uint32
}

// planOpen translates the flags the kernel sent.
//
// DIRECT_IO is what makes mmap and exec fail loudly instead of reading a
// half-materialized file through the page cache, so it is set for every
// writable handle and for files at or above the threshold. KEEP_CACHE is set
// for read-only virtual files, whose content cannot change within a mount.
func planOpen(flags uint32, mode uint32, attr vfs.Attr, cfg Config) openPlan {
	coreFlag := int(flags) &^ syscall.O_APPEND
	plan := openPlan{
		coreFlag: coreFlag,
		perm:     os.FileMode(mode & 0o7777),
		append:   flags&syscall.O_APPEND != 0,
	}
	if plan.perm == 0 {
		plan.perm = 0o644
		if attr.Kind == vfs.KindDir {
			plan.perm = 0o755
		}
	}
	access := int(flags) & syscall.O_ACCMODE
	plan.writable = access != syscall.O_RDONLY
	if plan.writable || cfg.ForceDirectIO || (cfg.DirectIOThreshold > 0 && attr.Size >= cfg.DirectIOThreshold) {
		plan.fuseFlags |= fuse.FOPEN_DIRECT_IO
	} else if attr.Kind == vfs.KindFile {
		plan.fuseFlags |= fuse.FOPEN_KEEP_CACHE
	}
	return plan
}

// openFlagsForCreate is the flag set the adapter asks core for when the kernel
// sends CREATE: the file may not exist, and the create must respect O_EXCL and
// O_TRUNC.
func openFlagsForCreate(flags uint32) int {
	return int(flags) &^ syscall.O_APPEND
}
