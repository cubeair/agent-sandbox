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

// Package ops is the one place where workspace paths and snapshot errors get
// their meaning. The FUSE and NFS transports translate protocol messages into
// calls here and translate the answers back; neither of them normalizes a path
// or decides what ENOENT means.
package ops

import (
	"strings"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Resolve turns a protocol path into a normalized path inside the mounted
// snapshot. It rejects absolute paths and paths that climb above the root.
func Resolve(p string) (string, error) {
	return vfs.Normalize(p)
}

// Join appends one directory entry to a directory path. The root is "".
func Join(dir, name string) string {
	switch {
	case dir == "" || dir == ".":
		return name
	case name == "":
		return dir
	default:
		return dir + "/" + name
	}
}

// ValidName reports whether a name can be one directory entry. A protocol must
// never hand core a name that is empty, contains a slash, or is a dot entry,
// and the snapshot format already defines exactly that rule.
func ValidName(name string) error { return format.ValidateName(name) }

// Parent returns the directory part of a normalized path.
func Parent(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// Base returns the last element of a normalized path, or "" for the root.
func Base(p string) string {
	if p == "" {
		return ""
	}
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}
