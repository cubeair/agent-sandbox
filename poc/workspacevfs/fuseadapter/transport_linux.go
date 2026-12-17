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

//go:build linux

package fuseadapter

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// mountPlatform serves the workspace over /dev/fuse.
//
// The options here are the ones the design pins down: short negative timeouts so
// a file created a moment ago is not cached as missing, no writeback cache (core
// writes through to the spool, and batching would hide that), no xattrs or
// locks, and a bounded request backlog so a burst of FUSE traffic cannot swamp
// the tree lock.
func mountPlatform(cfg Config, root *Node) (Server, error) {
	entryTimeout := cfg.EntryTimeout
	attrTimeout := cfg.AttrTimeout
	negativeTimeout := cfg.NegativeTimeout
	options := &fs.Options{
		MountOptions: fuse.MountOptions{
			AllowOther:    cfg.AllowOther,
			MaxWrite:      cfg.MaxWrite,
			MaxReadAhead:  cfg.MaxReadAhead,
			MaxBackground: cfg.MaxBackground,
			// The snapshot has no xattrs, ACLs, or locks; advertising support
			// would let a caller set something that cannot be stored.
			DisableXAttrs:  true,
			EnableLocks:    false,
			EnableAcl:      false,
			SingleThreaded: false,
			DirectMount:    cfg.DirectMount,
			Debug:          cfg.Debug,
		},
		EntryTimeout:    &entryTimeout,
		AttrTimeout:     &attrTimeout,
		NegativeTimeout: &negativeTimeout,
		UID:             cfg.UID,
		GID:             cfg.GID,
		// Keep the permission bits out of kernel-side access checks: every entry
		// reports the mount owner, so enforcing the recorded mode would deny the
		// owner access to their own files.
		NullPermissions: true,
	}
	server, err := fs.Mount(cfg.Mountpoint, root, options)
	if err == nil {
		return server, nil
	}
	// A minimal image or a user namespace has no fusermount; mounting through
	// /dev/fuse directly is the only way in. Retry only for that failure, so a
	// genuine mount error is reported as is.
	if !cfg.DirectMount && missingFusermount(err) {
		options.MountOptions.DirectMount = true
		server, directErr := fs.Mount(cfg.Mountpoint, root, options)
		if directErr == nil {
			return server, nil
		}
		err = directErr
	}
	return nil, fmt.Errorf("mount %s: %w", cfg.Mountpoint, err)
}

// missingFusermount reports whether a failed mount failed because the setuid
// helper is not installed.
func missingFusermount(err error) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	return strings.Contains(err.Error(), "fusermount")
}
