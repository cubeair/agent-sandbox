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
	"maps"
	"strings"
	"sync"
)

// rootIno is the inode number of the mount root. Every other inode comes from
// the table, starting at 2.
const rootIno = 1

// inodeTable hands out inode numbers that stay stable for as long as a path
// exists.
//
// The kernel, and build tools that cache by inode, expect rename to keep the
// number and a new file at a reused path to get a new one. Core has no inode
// concept, so the adapter keeps the mapping and rewrites it on rename.
//
// The numbers are stable within one mount only; nothing is persisted.
type inodeTable struct {
	mu     sync.Mutex
	next   uint64
	byPath map[string]uint64
}

func newInodeTable() *inodeTable {
	return &inodeTable{next: rootIno + 1, byPath: make(map[string]uint64)}
}

// ino returns the inode number for path, allocating one the first time.
func (t *inodeTable) ino(path string) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ino, ok := t.byPath[path]; ok {
		return ino
	}
	ino := t.next
	t.next++
	t.byPath[path] = ino
	return ino
}

// forget drops path and everything below it. A caller that unlinks a directory
// subtree calls it once.
func (t *inodeTable) forget(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forgetLocked(path)
}

func (t *inodeTable) forgetLocked(path string) {
	delete(t.byPath, path)
	prefix := path + "/"
	for candidate := range t.byPath {
		if strings.HasPrefix(candidate, prefix) {
			delete(t.byPath, candidate)
		}
	}
}

// rename moves the numbers of a subtree from one path to another. The target
// subtree, if any, is dropped first: core replaced it.
func (t *inodeTable) rename(from, to string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	moved := make(map[string]uint64)
	prefix := from + "/"
	for candidate, ino := range t.byPath {
		if candidate == from {
			moved[to] = ino
			continue
		}
		if suffix, ok := strings.CutPrefix(candidate, prefix); ok {
			moved[to+"/"+suffix] = ino
		}
	}
	t.forgetLocked(from)
	t.forgetLocked(to)
	maps.Copy(t.byPath, moved)
}

// size reports how many paths hold an inode number. Tests use it to check for
// leaks.
func (t *inodeTable) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.byPath)
}
