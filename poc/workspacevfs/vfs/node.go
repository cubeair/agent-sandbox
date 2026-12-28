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

package vfs

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// Kind is the type of a tree entry.
type Kind uint8

// Kinds an entry can have. There is no block or socket kind: a workspace
// snapshot holds files, directories, and symlinks, and anything else is
// refused when the snapshot is built.
const (
	KindFile Kind = iota + 1
	KindDir
	KindSymlink
)

// String returns the kind as it appears in the snapshot format.
func (k Kind) String() string {
	switch k {
	case KindFile:
		return format.TypeFile
	case KindDir:
		return format.TypeDir
	case KindSymlink:
		return format.TypeSymlink
	default:
		return fmt.Sprintf("Kind(%d)", uint8(k))
	}
}

// Attr is the metadata of one entry. Mode carries permission bits only; the
// type is Kind, because a virtual tree has no device nodes.
type Attr struct {
	Kind       Kind
	Mode       int
	Size       int64
	ModTime    time.Time
	LinkTarget string
	Digest     format.Digest
}

// DirEntry is one result of ReadDir.
type DirEntry struct {
	Name string
	Attr Attr
}

// Op names the operations the observer sees. The strings match the access
// journal schema, so a recorded event needs no translation.
type Op string

// Operations reported to an Observer.
const (
	OpStat     Op = "stat"
	OpList     Op = "list"
	OpOpen     Op = "open"
	OpRead     Op = "read"
	OpReadAt   Op = "readat"
	OpWrite    Op = "write"
	OpCreate   Op = "create"
	OpMkdir    Op = "mkdir"
	OpSymlink  Op = "symlink"
	OpChmod    Op = "chmod"
	OpChtimes  Op = "chtimes"
	OpLink     Op = "link"
	OpTruncate Op = "truncate"
	OpRename   Op = "rename"
	OpRemove   Op = "remove"
	OpSnapshot Op = "snapshot"
)

// Event is one observed operation.
type Event struct {
	Op           Op
	Path         string
	Offset       int64
	Length       int64
	BytesFetched int64
	Blocks       []uint32
	CacheHit     bool
	Duration     time.Duration
	Err          error
}

// Observer receives a copy of every operation. Implementations must not block:
// Open attaches it to the read path, and a slow observer would slow reads.
type Observer interface {
	Observe(Event)
}

// ReadStat describes what one read cost the store. The access layer records it
// and never infers these numbers itself.
type ReadStat struct {
	// BytesFromStore is how many bytes the read pulled from the source, after
	// deduplication by the cache.
	BytesFromStore int64

	// Blocks lists the chunk indices the read touched, ascending and without
	// duplicates.
	Blocks []uint32

	// CacheHit is true when the read was served entirely from cache.
	CacheHit bool
}

// node is one entry of the in-memory tree.
// Structure (children, parent, name, removed) is guarded by FS.mu. Content
// (size, digest, spooled, spoolPath, chunks, mode, mtime) is guarded by the
// node's own mutex, so a handle can read or write a file while another
// goroutine lists its directory.
type node struct {
	mu sync.Mutex

	// chunkMu serializes loading the file object. It is separate from mu so a
	// read that has to fetch metadata does not block a Stat of the same file.
	chunkMu sync.Mutex

	// hydrateMu serializes the copy of a base file into the spool, so two
	// writers cannot end up with two divergent copies of one file.
	hydrateMu sync.Mutex

	kind   Kind
	mode   int
	mtime  time.Time
	target string

	size         int64
	digest       format.Digest
	chunks       []format.Chunk
	chunksLoaded bool
	spooled      bool
	spoolPath    string

	// contentGen increments on every content mutation of a spooled/overlay node.
	// A committed snapshot binding is valid only while contentGen and size still
	// match the state that was chunked.
	contentGen uint64
	// The last snapshot binding for a spooled node avoids re-reading and
	// re-chunking every overlay file on each turn's snapshot.
	snapGen    uint64
	snapSize   int64
	snapDigest format.Digest
	snapChunks []format.Chunk

	// cow marks a file whose spool holds only the ranges that were written,
	// over the immutable base chunks. Reads combine the two and Snapshot
	// rewrites only the chunks a write touched.
	cow         bool
	cowBase     []format.Chunk
	cowBaseSize int64
	written     []byteRange

	name     string
	parent   *node
	children map[string]*node
	removed  bool
	seq      uint64

	// treeDigest identifies the tree object that lists this directory's
	// entries. A directory decoded from a snapshot starts with no children:
	// the loader fills them in when something asks for them.
	treeDigest format.Digest

	// dirLoaded reports whether children is complete. It is atomic so the read
	// path can test it without taking the volume lock.
	dirLoaded atomic.Bool

	// dirLoadMu serializes the fetch of one directory, so a burst of lookups
	// fetches its tree object once.
	dirLoadMu sync.Mutex
}

// attr returns a copy of the node's metadata.
func (n *node) attr() Attr {
	n.mu.Lock()
	defer n.mu.Unlock()
	attr := Attr{
		Kind:    n.kind,
		Mode:    n.mode,
		ModTime: n.mtime,
		Digest:  n.digest,
	}
	switch n.kind {
	case KindFile:
		attr.Size = n.size
	case KindSymlink:
		attr.LinkTarget = n.target
		attr.Size = int64(len(n.target))
	}
	return attr
}

// spoolState reports whether the node's content lives in the spool and where.
func (n *node) spoolState() (bool, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.spooled, n.spoolPath
}

// spoolPathLocked returns the spool path. The caller holds n.mu.
func (n *node) spoolPathLocked() string { return n.spoolPath }

// sizeLocked returns the file size. The caller holds n.mu.
func (n *node) sizeLocked() int64 { return n.size }

// recordWriteRange grows the file when a write went past the end, updates the
// modification time, and records the written range for a COW file.
func (n *node) recordWriteRange(start, end int64, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if end > n.size {
		n.size = end
	}
	n.contentGen++
	n.snapDigest = ""
	n.snapChunks = nil
	n.mtime = now
	if n.cow {
		n.written = addRange(n.written, start, end)
	}
}

// bindSnapshot records that the current overlay content was committed as
// digest. It returns false when the node changed since the caller captured
// gen/size, so a concurrent write is never hidden by a stale binding.
func (n *node) bindSnapshot(gen uint64, size int64, digest format.Digest, chunks []format.Chunk) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.spooled || n.contentGen != gen || n.size != size {
		return false
	}
	n.snapGen = gen
	n.snapSize = size
	n.snapDigest = digest
	n.snapChunks = append([]format.Chunk(nil), chunks...)
	return true
}
