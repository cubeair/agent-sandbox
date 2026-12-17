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

//go:build linux || darwin

package fuseadapter

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// diskSpaceOf reports the free space of the filesystem that holds path.
//
// The field types of unix.Statfs_t differ between Linux architectures and
// between Linux and Darwin, so every value is widened to uint64 before use.
func diskSpaceOf(path string) (diskSpace, error) {
	if path == "" {
		return diskSpace{}, fmt.Errorf("no spool directory to measure")
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return diskSpace{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	return diskSpace{
		Blocks: stat.Blocks,
		Bfree:  stat.Bfree,
		Bavail: stat.Bavail,
		Files:  stat.Files,
		Ffree:  stat.Ffree,
		Bsize:  uint32(stat.Bsize),
	}, nil
}
