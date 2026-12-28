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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// Open opens p. Flags are the usual os.O_* set:
//
//	O_RDONLY  read base chunks on demand
//	O_WRONLY  hydrate on first write
//	O_RDWR    both
//	O_CREATE  create the file when it does not exist
//	O_EXCL    with O_CREATE, fail when it exists
//	O_TRUNC   empty the file, without hydrating the old content
//	O_APPEND  every write goes to the current end of the file
//
// O_APPEND is not atomic across writers, which is a documented POSIX gap.
func (f *FS) Open(ctx context.Context, p string, flag int, perm os.FileMode) (*Handle, error) {
	start := time.Now()
	handle, err := f.open(ctx, p, flag, perm)
	f.emit(Event{Op: OpOpen, Path: p, Duration: time.Since(start), Err: err})
	return handle, err
}

func (f *FS) open(ctx context.Context, p string, flag int, perm os.FileMode) (*Handle, error) {
	rel, err := Normalize(p)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		return nil, fmt.Errorf("%w: cannot open the root as a file", ErrIsDir)
	}
	access := flag & (os.O_WRONLY | os.O_RDWR)
	readable := access != os.O_WRONLY
	writable := access == os.O_WRONLY || access == os.O_RDWR
	if writable && f.readOnly {
		return nil, fmt.Errorf("%w: open %s for writing", ErrReadOnly, rel)
	}
	// O_CREATE only mutates the tree when it actually creates the file. On a
	// read-only volume, refuse the create but allow the POSIX open-or-create
	// idiom to open a file that already exists.
	if flag&os.O_CREATE != 0 && f.readOnly {
		if err := f.checkReadOnlyCreate(ctx, rel, flag); err != nil {
			return nil, err
		}
		flag &^= os.O_CREATE
	}

	n, err := f.openNode(ctx, rel, flag, perm)
	if err != nil {
		return nil, err
	}
	if n.kind == KindDir {
		return nil, fmt.Errorf("%w: %s", ErrIsDir, rel)
	}
	if n.kind == KindSymlink {
		return nil, fmt.Errorf("%w: %s is a symlink to %q", ErrUnsupported, rel, n.target)
	}
	if writable && flag&os.O_TRUNC != 0 {
		if err := f.resetToEmpty(n); err != nil {
			return nil, err
		}
	}
	if writable {
		if err := f.prepareWrite(ctx, n); err != nil {
			return nil, err
		}
	}
	handle := &Handle{
		fs:       f,
		node:     n,
		path:     rel,
		flag:     flag,
		readable: readable,
		writable: writable,
		append:   flag&os.O_APPEND != 0,
		ctx:      ctx,
	}
	return handle, nil
}

// checkReadOnlyCreate reports whether an O_CREATE open on a read-only volume may
// go ahead. It may when the path exists and O_EXCL is clear, because POSIX then
// treats the call as an ordinary open; a path that would have to be created is
// a write this volume cannot perform.
func (f *FS) checkReadOnlyCreate(ctx context.Context, rel string, flag int) error {
	_, err := f.resolve(ctx, rel)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w: create %s", ErrReadOnly, rel)
		}
		return err
	}
	if flag&os.O_EXCL != 0 {
		return fmt.Errorf("%w: %s", ErrExists, rel)
	}
	return nil
}

// openNode resolves the node to open, creating the file when the flags ask for
// it. Creation and resolution happen under the structure lock; hydration and
// content IO happen outside it.
func (f *FS) openNode(ctx context.Context, rel string, flag int, perm os.FileMode) (*node, error) {
	if flag&os.O_CREATE == 0 {
		return f.resolve(ctx, rel)
	}
	parentRel := parentPath(rel)
	dirs, err := f.lockLoadedDirs(ctx, parentRel)
	if err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	parent := dirs[0]
	name := basePath(rel)
	if err := format.ValidateName(name); err != nil {
		return nil, err
	}
	if existing, ok := parent.children[name]; ok {
		if flag&os.O_EXCL != 0 {
			return nil, fmt.Errorf("%w: %s", ErrExists, rel)
		}
		return existing, nil
	}
	created := &node{
		kind:         KindFile,
		mode:         int(perm.Perm()),
		mtime:        f.now(),
		name:         name,
		parent:       parent,
		seq:          f.seq.Add(1),
		spooled:      true,
		chunksLoaded: true,
	}
	created.spoolPath = f.spoolFile(created.seq)
	if err := createSpoolFile(created.spoolPath); err != nil {
		return nil, err
	}
	parent.children[name] = created
	f.emit(Event{Op: OpCreate, Path: rel, Duration: 0})
	return created, nil
}

// resetToEmpty discards a file's content without materializing it first. The
// spool file still has to exist: an empty file is content, and Snapshot reads
// the spool for every spooled node.
func (f *FS) resetToEmpty(n *node) error {
	n.hydrateMu.Lock()
	defer n.hydrateMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.spooled {
		n.spooled = true
		n.spoolPath = f.spoolFile(n.seq)
		n.digest = ""
		n.chunks = nil
		n.chunksLoaded = true
	}
	if err := createSpoolFile(n.spoolPath); err != nil {
		return err
	}
	if err := os.Truncate(n.spoolPath, 0); err != nil {
		return fmt.Errorf("truncate spool file: %w", err)
	}
	n.size = 0
	n.contentGen++
	n.snapDigest = ""
	n.snapChunks = nil
	n.mtime = f.now()
	return nil
}

// Handle is an open file. Its methods are safe for concurrent use and are
// serialized against each other, which matches the guarantees of an os.File
// for a single descriptor.
type Handle struct {
	fs   *FS
	node *node
	path string
	flag int

	mu       sync.Mutex
	off      int64
	file     *os.File
	readable bool
	writable bool
	append   bool
	closed   bool
	ctx      context.Context
}

// Path returns the path the handle was opened with.
func (h *Handle) Path() string { return h.path }

// Stat returns the metadata of the open file, including writes made through
// this or any other handle.
func (h *Handle) Stat() (Attr, error) {
	if h.isClosed() {
		return Attr{}, os.ErrClosed
	}
	return h.node.attr(), nil
}

// Read reads from the current offset.
func (h *Handle) Read(p []byte) (int, error) {
	start := time.Now()
	offset := h.currentOffset()
	n, stat, err := h.readAt(p, offset)
	h.advance(n)
	h.emitRead(OpRead, offset, n, stat, time.Since(start), err)
	return n, err
}

// ReadAt reads at an explicit offset without moving the current offset.
func (h *Handle) ReadAt(p []byte, off int64) (int, error) {
	start := time.Now()
	n, stat, err := h.readAt(p, off)
	h.emitRead(OpReadAt, off, n, stat, time.Since(start), err)
	return n, err
}

// readAt serves one read, from the spool when the file has been written and
// from the snapshot chunks otherwise.
func (h *Handle) readAt(p []byte, off int64) (int, ReadStat, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, ReadStat{}, os.ErrClosed
	}
	if !h.readable {
		return 0, ReadStat{}, fmt.Errorf("%w: %s is open write-only", ErrUnsupported, h.path)
	}
	if off < 0 {
		return 0, ReadStat{}, fmt.Errorf("%w: negative offset %d", ErrUnsupported, off)
	}
	if h.node.isCOW() {
		return h.fs.readCowAt(h.context(), h.node, p, off)
	}
	spooled, spoolPath := h.node.spoolState()
	if spooled {
		file, err := h.ensureSpoolFile(spoolPath)
		if err != nil {
			return 0, ReadStat{}, err
		}
		n, err := file.ReadAt(p, off)
		// A local read fetched nothing from the store. The spool file reports
		// io.EOF for a short read, which is the contract every read path here
		// follows.
		return n, ReadStat{CacheHit: true}, err
	}
	return h.fs.readBaseAt(h.context(), h.node, p, off)
}

// Write writes at the current offset, or at the end of the file with O_APPEND.
func (h *Handle) Write(p []byte) (int, error) {
	start := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, os.ErrClosed
	}
	offset := h.off
	if h.append {
		offset = h.node.sizeLocked()
	}
	n, err := h.writeAtLocked(p, offset)
	h.off = offset + int64(n)
	h.fs.emit(Event{Op: OpWrite, Path: h.path, Offset: offset, Length: int64(n), Duration: time.Since(start), Err: err})
	return n, err
}

// WriteAt writes at an explicit offset without moving the current offset.
func (h *Handle) WriteAt(p []byte, off int64) (int, error) {
	start := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	n, err := h.writeAtLocked(p, off)
	h.fs.emit(Event{Op: OpWrite, Path: h.path, Offset: off, Length: int64(n), Duration: time.Since(start), Err: err})
	return n, err
}

// writeAtLocked performs one write into the spool.
func (h *Handle) writeAtLocked(p []byte, off int64) (int, error) {
	if h.closed {
		return 0, os.ErrClosed
	}
	if !h.writable {
		return 0, fmt.Errorf("%w: %s is open read-only", ErrUnsupported, h.path)
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrUnsupported, off)
	}
	if err := h.fs.prepareWrite(h.context(), h.node); err != nil {
		return 0, err
	}
	spoolPath := h.node.spoolPathLocked()
	file, err := h.ensureSpoolFile(spoolPath)
	if err != nil {
		return 0, err
	}
	n, err := file.WriteAt(p, off)
	if n > 0 {
		h.node.recordWriteRange(off, off+int64(n), h.fs.now())
	}
	return n, err
}

// Seek moves the current offset.
func (h *Handle) Seek(offset int64, whence int) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, os.ErrClosed
	}
	var base int64
	switch whence {
	case io.SeekStart:
		base = 0
	case io.SeekCurrent:
		base = h.off
	case io.SeekEnd:
		base = h.node.sizeLocked()
	default:
		return 0, fmt.Errorf("%w: seek whence %d", ErrUnsupported, whence)
	}
	next := base + offset
	if next < 0 {
		return 0, fmt.Errorf("%w: seek to negative offset %d", ErrUnsupported, next)
	}
	h.off = next
	return next, nil
}

// Truncate changes the size of the open file.
func (h *Handle) Truncate(size int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return os.ErrClosed
	}
	if !h.writable {
		return fmt.Errorf("%w: %s is open read-only", ErrUnsupported, h.path)
	}
	return h.fs.truncateNode(h.context(), h.node, size)
}

// Chmod changes the permission bits of the open file. It acts on the node the
// handle was opened for, so a rename between open and chmod cannot move the
// change onto whichever file now holds the old path.
func (h *Handle) Chmod(mode os.FileMode) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return os.ErrClosed
	}
	if h.fs.readOnly {
		return fmt.Errorf("%w: chmod %s", ErrReadOnly, h.path)
	}
	h.node.mu.Lock()
	h.node.mode = int(mode.Perm())
	h.node.mu.Unlock()
	return nil
}

// Chtimes changes the recorded modification time of the open file. It acts on
// the node the handle was opened for, matching Chmod across a rename.
func (h *Handle) Chtimes(_, mtime time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return os.ErrClosed
	}
	if h.fs.readOnly {
		return fmt.Errorf("%w: chtimes %s", ErrReadOnly, h.path)
	}
	h.node.mu.Lock()
	h.node.mtime = mtime
	h.node.mu.Unlock()
	return nil
}

// Sync flushes the spool file. A virtual file that was never written has
// nothing to flush.
func (h *Handle) Sync() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return os.ErrClosed
	}
	if h.file == nil {
		return nil
	}
	if err := h.file.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", h.path, err)
	}
	return nil
}

// Close releases the handle. Writing to a closed handle fails; the file stays
// in the overlay until it is removed or a snapshot is taken.
func (h *Handle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	if h.file != nil {
		if err := h.file.Close(); err != nil {
			return fmt.Errorf("close %s: %w", h.path, err)
		}
		h.file = nil
	}
	return nil
}

// ensureSpoolFile opens the spool file, creating it when a newly created or
// truncated file has not been written yet.
func (h *Handle) ensureSpoolFile(path string) (*os.File, error) {
	if h.file != nil {
		return h.file, nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open spool file for %s: %w", h.path, err)
	}
	h.file = file
	return file, nil
}

// emitRead reports one read with what it cost.
func (h *Handle) emitRead(op Op, offset int64, n int, stat ReadStat, d time.Duration, err error) {
	h.fs.emit(Event{
		Op:           op,
		Path:         h.path,
		Offset:       offset,
		Length:       int64(n),
		BytesFetched: stat.BytesFromStore,
		Blocks:       stat.Blocks,
		CacheHit:     stat.CacheHit,
		Duration:     d,
		Err:          err,
	})
}

// currentOffset returns the offset a Read starts at.
func (h *Handle) currentOffset() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.off
}

// advance moves the offset after a Read.
func (h *Handle) advance(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.off += int64(n)
}

// isClosed reports whether the handle was closed.
func (h *Handle) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// context returns the context the handle was opened with.
func (h *Handle) context() context.Context {
	if h.ctx == nil {
		return context.Background()
	}
	return h.ctx
}
