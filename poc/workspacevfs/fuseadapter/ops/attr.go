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
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Attr is the metadata of one entry as the transports see it. It is an alias
// so both transports and core share one representation: a conversion layer
// here would be a second place for the type bits to drift.
type Attr = vfs.Attr

// POSIX file type bits. Core stores only permission bits in Attr.Mode, so a
// transport that speaks POSIX modes adds the type from Attr.Kind.
const (
	ModeDir  = uint32(0o040000)
	ModeFile = uint32(0o100000)
	ModeLink = uint32(0o120000)
)

// FileMode combines the type bits and the permission bits of an entry.
func FileMode(attr Attr) uint32 {
	switch attr.Kind {
	case vfs.KindDir:
		return ModeDir | uint32(attr.Mode)&0o7777
	case vfs.KindSymlink:
		return ModeLink | (uint32(attr.Mode) & 0o7777)
	default:
		return ModeFile | uint32(attr.Mode)&0o7777
	}
}

// Size is the length a transport reports. A directory has no byte size in the
// POSIX sense; reporting one would make tools such as du count it twice.
func Size(attr Attr) int64 {
	if attr.Kind == vfs.KindDir {
		return 0
	}
	return attr.Size
}

// ModTime returns the modification time, mapping the zero time to the Unix
// epoch so a protocol that carries seconds does not report year 1.
func ModTime(attr Attr) time.Time {
	if attr.ModTime.IsZero() {
		return time.Unix(0, 0)
	}
	return attr.ModTime
}
