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

// Package nfsmount serves a workspace snapshot over NFSv3 on loopback.
//
// It is the macOS transport: the client mounts an ordinary directory without a
// kernel extension. The package only translates NFS calls into calls on the
// shared ops layer, which is also what the FUSE transport uses, so both
// transports answer with the same errors and the same metadata.
package nfsmount

import (
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	gonfsfile "github.com/willscott/go-nfs/file"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// rootIno is the file id the protocol reports for the export root.
const rootIno = 1

// fileInfo is the os.FileInfo a billy filesystem returns. It carries what
// go-nfs needs: the type and permission bits, the size, and a Sys value that
// supplies the file id and owner. Reporting a host path's syscall.Stat_t would
// be wrong twice: the path is spool bookkeeping, and the snapshot has no owner.
type fileInfo struct {
	name string
	attr wops.Attr
	ino  uint64
	uid  uint32
	gid  uint32
}

func (fi fileInfo) Name() string { return fi.name }

func (fi fileInfo) Size() int64 { return wops.Size(fi.attr) }

// Mode uses Go's os.FileMode convention for the type bits, because go-nfs
// inspects them (IsDir, ModeSymlink). The numeric mode go-nfs puts on the wire
// keeps the permission bits in the low 12 bits, which is what an NFS client
// reads from fattr3.mode; the type travels separately in fattr3.type.
func (fi fileInfo) Mode() os.FileMode {
	mode := os.FileMode(fi.attr.Mode) & os.ModePerm
	switch fi.attr.Kind {
	case vfs.KindDir:
		return mode | os.ModeDir
	case vfs.KindSymlink:
		return mode | os.ModeSymlink
	default:
		return mode
	}
}

func (fi fileInfo) ModTime() time.Time { return wops.ModTime(fi.attr) }

func (fi fileInfo) IsDir() bool { return fi.attr.Kind == vfs.KindDir }

func (fi fileInfo) Sys() any {
	nlink := uint32(1)
	if fi.attr.Kind == vfs.KindDir {
		nlink = 2
	}
	return &gonfsfile.FileInfo{
		Nlink:  nlink,
		UID:    fi.uid,
		GID:    fi.gid,
		Fileid: fi.ino,
	}
}

// inoTable keeps one file id per path for the life of the server.
//
// NFS clients cache by file id and expect a rename to keep it. Core has no
// inode concept, so the table supplies one and follows renames. The ids are
// only meaningful until the server stops; a restarted server hands out
// different ones and every handle it issued before is stale, which is why a
// mount must be recreated after a restart.
type inoTable struct {
	mu     sync.Mutex
	next   uint64
	byPath map[string]uint64
}

func newInoTable() *inoTable {
	return &inoTable{next: rootIno + 1, byPath: make(map[string]uint64)}
}

// ino returns the file id for path, allocating one on first use.
func (t *inoTable) ino(path string) uint64 {
	if path == "" {
		return rootIno
	}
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

// forget drops path and every entry below it.
func (t *inoTable) forget(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forgetLocked(path)
}

func (t *inoTable) forgetLocked(path string) {
	delete(t.byPath, path)
	prefix := path + "/"
	for candidate := range t.byPath {
		if strings.HasPrefix(candidate, prefix) {
			delete(t.byPath, candidate)
		}
	}
}

// rename moves the ids of a subtree and drops whatever the target held.
func (t *inoTable) rename(from, to string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if from == "" {
		return
	}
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
	if to != "" {
		t.forgetLocked(to)
	}
	maps.Copy(t.byPath, moved)
}
