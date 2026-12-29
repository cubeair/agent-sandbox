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
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// Options configures a virtual file system over one snapshot.
type Options struct {
	// Snapshots loads snapshot headers. Required.
	Snapshots store.SnapshotStore

	// Objects serves tree, file, and chunk objects through its cache. Required.
	Objects *store.Cache

	// Writes is where Snapshot puts new objects. It is optional: a read-only
	// volume never needs it, and Snapshot reports a clear error without it.
	Writes store.Store

	// ID selects the snapshot to open. Required.
	ID format.Digest

	// SpoolDir receives files that are created or written. When empty the FS
	// creates a temporary directory and removes it on Close. A caller that
	// wants to inspect written data passes a directory it owns.
	SpoolDir string

	// ReadOnly rejects every mutating operation.
	ReadOnly bool

	// SnapshotSkip drops entries from snapshots this volume writes. It receives
	// the entry path relative to the volume root with '/' separators and whether
	// the entry is a directory; returning true omits the entry, and for a
	// directory its whole subtree. Reads are unaffected: a skipped entry stays
	// visible in the mounted tree. Nil keeps every entry.
	SnapshotSkip func(rel string, isDir bool) bool

	// Observer receives one event per operation. It must not block.
	Observer Observer

	// TreePrefetch bounds a metadata-only prefetch queue. When a directory is
	// decoded, the digests of its child directories are offered to the queue and
	// a single background worker fetches those tree objects into the cache.
	// Zero disables the queue, which keeps the lazy tree exactly as it was.
	//
	// The queue never fetches file or chunk objects, drops work when it is full,
	// and ignores errors: it only moves metadata latency off the first lookup of
	// a directory, it does not change what an operation returns.
	TreePrefetch int

	// BundleTree loads directory metadata in bundles instead of one tree
	// object at a time. It changes how metadata is fetched, never what a read
	// returns. Off by default.
	BundleTree bool

	// BundleBytes caps one directory bundle. Zero means DefaultBundleBytes.
	BundleBytes int64

	// Now supplies timestamps. Tests set it to make snapshots deterministic.
	Now func() time.Time
}

// FS is a snapshot served as a writable virtual file tree.
//
// Stat, ReadDir, and Open read metadata only. Content is fetched chunk by
// chunk when a read asks for it. Writes copy the file into the spool first and
// leave every other file virtual.
type FS struct {
	snaps    store.SnapshotStore
	objects  *store.Cache
	writes   store.Store
	snapshot *format.Snapshot
	id       format.Digest
	layout   format.Layout
	root     *node

	mu          sync.RWMutex
	spool       string
	spoolPrefix string

	ownSpool bool
	readOnly bool
	observer Observer
	now      func() time.Time
	seq      atomic.Uint64
	// snapshotSkip filters entries out of snapshots this volume writes (see Options.SnapshotSkip).
	snapshotSkip func(rel string, isDir bool) bool

	retainedMu sync.Mutex
	retained   map[format.Digest]struct{}
	closed     atomic.Bool

	// dirLoads counts how many directory objects Open has decoded. It is the
	// counter the performance work is measured with: a lazy tree loads only the
	// directories a session visits, and a regression shows up here first.
	dirLoads atomic.Int64

	prefetch        chan format.Digest
	prefetchCancel  context.CancelFunc
	prefetchWG      sync.WaitGroup
	prefetchPending atomic.Int64

	bundleBatches atomic.Int64
	bundleObjects atomic.Int64
	bundleBytes   atomic.Int64
}

// DirLoads reports how many tree objects this volume has decoded so far.
func (f *FS) DirLoads() int64 { return f.dirLoads.Load() }

// Open loads the root directory object of a snapshot. Other directories are
// fetched when an operation first looks inside them, and no file content is
// touched.
func Open(ctx context.Context, opts Options) (*FS, error) {
	if opts.Snapshots == nil {
		return nil, errors.New("vfs: snapshots store is required")
	}
	if opts.Objects == nil {
		return nil, errors.New("vfs: object cache is required")
	}
	if opts.ID == "" {
		return nil, errors.New("vfs: snapshot ID is required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	snapshot, err := opts.Snapshots.LoadSnapshot(ctx, opts.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: snapshot %s", ErrNotFound, opts.ID)
		}
		return nil, fmt.Errorf("%w: %w", ErrCorruptManifest, err)
	}
	if err := opts.Objects.AddPacks(ctx, snapshot.Packs); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptManifest, err)
	}
	layout := snapshot.Layout()
	if err := layout.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptManifest, err)
	}
	fs := &FS{
		snaps:        opts.Snapshots,
		objects:      opts.Objects,
		writes:       opts.Writes,
		snapshot:     snapshot,
		id:           opts.ID,
		layout:       layout,
		readOnly:     opts.ReadOnly,
		observer:     opts.Observer,
		now:          opts.Now,
		retained:     make(map[format.Digest]struct{}),
		snapshotSkip: opts.SnapshotSkip,
	}
	var root *node
	if opts.BundleTree {
		root, err = fs.loadTreeBundled(ctx, snapshot.Root, opts.BundleBytes)
		if err != nil {
			return nil, err
		}
		fs.root = root
		// The bundled loader decodes every directory up front; report the same
		// count the lazy path would accumulate as it visits them.
		fs.dirLoads.Store(fs.bundleObjects.Load())
	} else {
		// The root is the only directory Open decodes. Every other directory is
		// fetched the first time something looks inside it, so opening a snapshot
		// with thousands of directories costs one tree object, not thousands.
		root = &node{kind: KindDir, treeDigest: snapshot.Root, mode: 0o755, mtime: opts.Now()}
		fs.root = root
		if err := fs.loadDir(ctx, root); err != nil {
			return nil, err
		}
	}
	if !opts.ReadOnly {
		spool := opts.SpoolDir
		if spool == "" {
			dir, err := os.MkdirTemp("", "wsvfs-spool-*")
			if err != nil {
				return nil, fmt.Errorf("create spool directory: %w", err)
			}
			spool = dir
			fs.ownSpool = true
		} else if err := os.MkdirAll(spool, 0o755); err != nil {
			return nil, fmt.Errorf("create spool directory %s: %w", spool, err)
		}
		fs.spool = spool
		fs.spoolPrefix = newSpoolPrefix()
	}
	if opts.TreePrefetch > 0 {
		prefetchCtx, cancel := context.WithCancel(context.Background())
		fs.prefetch = make(chan format.Digest, opts.TreePrefetch)
		fs.prefetchCancel = cancel
		fs.prefetchWG.Add(1)
		go fs.prefetchLoop(prefetchCtx)
	}
	return fs, nil
}

// prefetchLoop warms the object cache with child tree objects. It runs one
// request at a time so it stays behind foreground reads, and it discards every
// error: a prefetch failure must never surface to an operation.
func (f *FS) prefetchLoop(ctx context.Context) {
	defer f.prefetchWG.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case digest := <-f.prefetch:
			if !f.closed.Load() {
				// loadMeta reads one tree object; it never opens a file or a
				// chunk. The return value is dropped on purpose.
				_, _ = f.loadMeta(ctx, digest, "tree")
			}
			f.prefetchPending.Add(-1)
		}
	}
}

// offerPrefetch queues the child directories of a decoded tree. A full queue
// drops the offer instead of blocking the operation that decoded the parent.
func (f *FS) offerPrefetch(children map[string]*node) {
	if f.prefetch == nil {
		return
	}
	for _, child := range children {
		if child.kind != KindDir || child.treeDigest == "" {
			continue
		}
		select {
		case f.prefetch <- child.treeDigest:
			f.prefetchPending.Add(1)
		default:
			return
		}
	}
}

// spoolFile returns the spool path of the node with the given sequence number.
//
// The per-volume prefix matters because sequence numbers restart at one in every
// process: two volumes that share a spool directory would otherwise write
// different content to the same file name and read each other's bytes back.
func (f *FS) spoolFile(seq uint64) string {
	return filepath.Join(f.spool, fmt.Sprintf("%s-f-%d", f.spoolPrefix, seq))
}

// newSpoolPrefix returns a name prefix that is unique to this volume.
func newSpoolPrefix() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

// createSpoolFile materializes an empty spool file, so a node that is marked
// spooled always has a file behind it. A created or truncated virtual file has
// no content to hydrate, and Snapshot reads the spool rather than the chunks.
func createSpoolFile(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("create spool file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("create spool file: %w", err)
	}
	return nil
}

// loadDir fetches one directory's entries if they are not loaded yet. The
// caller must not hold f.mu: decoding an object can do IO, and holding the
// volume lock across it would stall every other reader.
func (f *FS) loadDir(ctx context.Context, dir *node) error {
	if dir.dirLoaded.Load() {
		return nil
	}
	dir.dirLoadMu.Lock()
	defer dir.dirLoadMu.Unlock()
	if dir.dirLoaded.Load() {
		return nil
	}
	f.mu.RLock()
	treeDigest := dir.treeDigest
	f.mu.RUnlock()
	children, err := f.decodeDir(ctx, dir, treeDigest)
	if err != nil {
		return err
	}
	f.mu.Lock()
	if dir.dirLoaded.Load() {
		f.mu.Unlock()
		return nil
	}
	dir.children = children
	dir.dirLoaded.Store(true)
	f.mu.Unlock()
	f.offerPrefetch(children)
	return nil
}

// loadDirLocked loads one directory for a caller that already holds f.mu for
// writing. It does not take the per-directory mutex: a concurrent loadDir may
// hold that mutex while waiting for f.mu, so waiting here would deadlock.
func (f *FS) loadDirLocked(ctx context.Context, dir *node) error {
	if dir.dirLoaded.Load() {
		return nil
	}
	children, err := f.decodeDir(ctx, dir, dir.treeDigest)
	if err != nil {
		return err
	}
	dir.children = children
	dir.dirLoaded.Store(true)
	// The caller holds f.mu, but the queue never blocks: a full queue drops the
	// offer, so holding the lock here cannot stall a reader.
	f.offerPrefetch(children)
	return nil
}

// maxDirReloadAttempts bounds how often lockLoadedDirs resolves a path again
// because a concurrent rename replaced it. Reaching the bound means renames are
// changing the path faster than one structural operation can finish, and the
// operation reports ErrUnstable instead of spinning.
const maxDirReloadAttempts = 16

// lockLoadedDirs resolves each path to a directory, loads its entries, and
// returns the nodes with f.mu held for writing. The caller must unlock f.mu.
//
// The load runs outside the volume lock, so decoding a tree object does not
// stall other operations. A rename can move a directory onto one of the paths
// between the load and the lock, so the helper resolves every path again under
// the lock and repeats until the loaded nodes are the ones the tree holds. The
// retry only happens when a structural write races with a rename. A cancelled
// context stops the loop, and so does maxDirReloadAttempts.
func (f *FS) lockLoadedDirs(ctx context.Context, rels ...string) ([]*node, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dirs := make([]*node, len(rels))
		for i, rel := range rels {
			dir, err := f.resolve(ctx, rel)
			if err != nil {
				return nil, err
			}
			if dir.kind != KindDir {
				return nil, fmt.Errorf("%w: %s is a %s", ErrNotDir, rel, kindName(dir.kind))
			}
			if err := f.loadDir(ctx, dir); err != nil {
				return nil, err
			}
			dirs[i] = dir
		}
		f.mu.Lock()
		if err := ctx.Err(); err != nil {
			f.mu.Unlock()
			return nil, err
		}
		stable := true
		for i, rel := range rels {
			current, err := f.resolveLoadedLocked(rel)
			if err != nil || current != dirs[i] {
				stable = false
				break
			}
		}
		if stable {
			return dirs, nil
		}
		f.mu.Unlock()
		if attempt+1 >= maxDirReloadAttempts {
			return nil, fmt.Errorf("%w: %s changed while resolving, after %d attempts", ErrUnstable, strings.Join(rels, ", "), maxDirReloadAttempts)
		}
	}
}

// decodeDir reads one tree object and builds the child nodes it lists. An empty
// digest means a directory that was created in the overlay and has no entries.
func (f *FS) decodeDir(ctx context.Context, dir *node, digest format.Digest) (map[string]*node, error) {
	if digest == "" {
		return make(map[string]*node), nil
	}
	data, err := f.loadMeta(ctx, digest, "tree")
	if err != nil {
		return nil, err
	}
	tree, err := format.DecodeTree(data)
	if err != nil {
		return nil, fmt.Errorf("%w: tree %s: %w", ErrCorruptManifest, digest, err)
	}
	f.dirLoads.Add(1)
	children := make(map[string]*node, len(tree.Entries))
	for _, entry := range tree.Entries {
		child := &node{
			kind:   kindFromFormat(entry.Type),
			mode:   int(entry.Mode),
			mtime:  time.Unix(0, entry.ModTimeNs),
			target: entry.Target,
			size:   entry.Size,
			name:   entry.Name,
			parent: dir,
			seq:    f.seq.Add(1),
		}
		if child.kind == KindDir {
			child.treeDigest = entry.Digest
		} else {
			child.digest = entry.Digest
		}
		children[entry.Name] = child
	}
	return children, nil
}

// loadAllDirs decodes every directory below the root. Snapshot walks the whole
// tree, so it pays this cost once instead of on each lookup.
func (f *FS) loadAllDirs(ctx context.Context) error {
	return f.loadSubtree(ctx, f.root)
}

// loadSubtree loads dir and recursively every directory below it.
func (f *FS) loadSubtree(ctx context.Context, dir *node) error {
	if err := f.loadDir(ctx, dir); err != nil {
		return err
	}
	f.mu.RLock()
	subdirs := make([]*node, 0, len(dir.children))
	for _, child := range dir.children {
		if child.kind == KindDir {
			subdirs = append(subdirs, child)
		}
	}
	f.mu.RUnlock()
	for _, sub := range subdirs {
		if err := f.loadSubtree(ctx, sub); err != nil {
			return err
		}
	}
	return nil
}

// loadMeta reads one metadata object, mapping a missing or corrupt object to a
// manifest error: a snapshot whose metadata is incomplete is not usable and
// must not degrade into a partially visible tree.
func (f *FS) loadMeta(ctx context.Context, digest format.Digest, what string) ([]byte, error) {
	data, _, err := f.objects.Get(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("%w: %s %s: %w", ErrCorruptManifest, what, digest, err)
	}
	return data, nil
}

// kindFromFormat maps a format entry type to a Kind. Decoding validated the
// type already, so an unknown value cannot reach this point.
func kindFromFormat(kind string) Kind {
	switch kind {
	case format.TypeDir:
		return KindDir
	case format.TypeSymlink:
		return KindSymlink
	default:
		return KindFile
	}
}

// SnapshotID returns the ID of the snapshot this FS serves.
func (f *FS) SnapshotID() string { return string(f.id) }

// TotalBytes returns the logical size of every regular file in the snapshot.
func (f *FS) TotalBytes() int64 { return f.snapshot.Stats.Bytes }

// Layout returns the chunking rules of the snapshot.
func (f *FS) Layout() format.Layout { return f.layout }

// Lookup returns the size and content digest of a file without touching its
// content. The access policy uses it to check that a cached prediction still
// describes the file in this snapshot.
func (f *FS) Lookup(p string) (int64, format.Digest, bool) {
	rel, err := Normalize(p)
	if err != nil {
		return 0, "", false
	}
	n, err := f.resolve(context.Background(), rel)
	if err != nil || n.kind != KindFile {
		return 0, "", false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.spooled {
		// A file that exists only in the overlay has no stable digest until the
		// snapshot is written; callers treat an empty digest as "unknown".
		return n.size, "", true
	}
	return n.size, n.digest, true
}

// Stat returns the metadata of p.
func (f *FS) Stat(ctx context.Context, p string) (Attr, error) {
	start := time.Now()
	attr, err := f.stat(ctx, p)
	f.emit(Event{Op: OpStat, Path: p, Duration: time.Since(start), Err: err})
	return attr, err
}

func (f *FS) stat(ctx context.Context, p string) (Attr, error) {
	rel, err := Normalize(p)
	if err != nil {
		return Attr{}, err
	}
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return Attr{}, err
	}
	return n.attr(), nil
}

// Lstat returns the metadata of p without following a symlink in its final
// component. Stat resolves every link; a mount needs the unresolved form so the
// kernel can read the target and continue resolution itself.
func (f *FS) Lstat(ctx context.Context, p string) (Attr, error) {
	start := time.Now()
	attr, err := f.lstat(ctx, p)
	f.emit(Event{Op: OpStat, Path: p, Duration: time.Since(start), Err: err})
	return attr, err
}

func (f *FS) lstat(ctx context.Context, p string) (Attr, error) {
	rel, err := Normalize(p)
	if err != nil {
		return Attr{}, err
	}
	if rel == "" {
		return f.root.attr(), nil
	}
	parent, err := f.resolve(ctx, parentPath(rel))
	if err != nil {
		return Attr{}, err
	}
	if parent.kind != KindDir {
		return Attr{}, fmt.Errorf("%w: %s is a %s", ErrNotDir, parentPath(rel), kindName(parent.kind))
	}
	if err := f.loadDir(ctx, parent); err != nil {
		return Attr{}, err
	}
	name := basePath(rel)
	f.mu.RLock()
	child, ok := parent.children[name]
	removed := ok && child.removed
	f.mu.RUnlock()
	if !ok || removed {
		return Attr{}, fmt.Errorf("%w: %s", ErrNotFound, rel)
	}
	return child.attr(), nil
}

// ReadDir lists the entries of a directory, sorted by name. It does not fetch
// content.
func (f *FS) ReadDir(ctx context.Context, p string) ([]DirEntry, error) {
	start := time.Now()
	entries, err := f.readDir(ctx, p)
	f.emit(Event{Op: OpList, Path: p, Duration: time.Since(start), Err: err})
	return entries, err
}

func (f *FS) readDir(ctx context.Context, p string) ([]DirEntry, error) {
	rel, err := Normalize(p)
	if err != nil {
		return nil, err
	}
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return nil, err
	}
	if n.kind != KindDir {
		return nil, fmt.Errorf("%w: %s is a %s", ErrNotDir, p, kindName(n.kind))
	}
	if err := f.loadDir(ctx, n); err != nil {
		return nil, err
	}
	// The map key is the entry's name, and it is the only stable one: a
	// concurrent Rename rewrites node.name under the write lock. Snapshot the
	// pairs here so the result is built from the locked view alone.
	type listed struct {
		name  string
		child *node
	}
	f.mu.RLock()
	entries := make([]listed, 0, len(n.children))
	for name, child := range n.children {
		if child.removed {
			continue
		}
		entries = append(entries, listed{name: name, child: child})
	}
	f.mu.RUnlock()

	slices.SortFunc(entries, func(a, b listed) int { return cmp.Compare(a.name, b.name) })
	out := make([]DirEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, DirEntry{Name: entry.name, Attr: entry.child.attr()})
	}
	return out, nil
}

// Mkdir creates one directory. The parent must exist; like mkdir(2) this does
// not create intermediate directories.
func (f *FS) Mkdir(ctx context.Context, p string, mode os.FileMode) error {
	start := time.Now()
	err := f.mkdir(ctx, p, mode)
	f.emit(Event{Op: OpMkdir, Path: p, Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) mkdir(ctx context.Context, p string, mode os.FileMode) error {
	if f.readOnly {
		return fmt.Errorf("%w: mkdir %s", ErrReadOnly, p)
	}
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: cannot create the root", ErrExists)
	}
	parentRel := parentPath(rel)
	name := basePath(rel)
	if err := format.ValidateName(name); err != nil {
		return err
	}
	dirs, err := f.lockLoadedDirs(ctx, parentRel)
	if err != nil {
		return err
	}
	defer f.mu.Unlock()
	parent := dirs[0]
	if _, ok := parent.children[name]; ok {
		return fmt.Errorf("%w: %s", ErrExists, rel)
	}
	created := &node{
		kind:     KindDir,
		mode:     int(mode.Perm()),
		mtime:    f.now(),
		name:     name,
		parent:   parent,
		children: make(map[string]*node),
		seq:      f.seq.Add(1),
	}
	created.dirLoaded.Store(true)
	parent.children[name] = created
	return nil
}

// Symlink creates a symbolic link at p whose target is stored verbatim. The
// link is an overlay entry: it lives in the writable spool and reaches the next
// snapshot as a symlink entry, so a restore recreates a link rather than a copy.
func (f *FS) Symlink(ctx context.Context, p, target string) error {
	start := time.Now()
	err := f.symlink(ctx, p, target)
	f.emit(Event{Op: OpSymlink, Path: p, Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) symlink(ctx context.Context, p, target string) error {
	if f.readOnly {
		return fmt.Errorf("%w: symlink %s", ErrReadOnly, p)
	}
	if target == "" {
		return fmt.Errorf("%w: symlink %s has an empty target", ErrUnsupported, p)
	}
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: cannot replace the root with a symlink", ErrExists)
	}
	parentRel := parentPath(rel)
	name := basePath(rel)
	if err := format.ValidateName(name); err != nil {
		return err
	}
	dirs, err := f.lockLoadedDirs(ctx, parentRel)
	if err != nil {
		return err
	}
	defer f.mu.Unlock()
	parent := dirs[0]
	if _, ok := parent.children[name]; ok {
		return fmt.Errorf("%w: %s", ErrExists, rel)
	}
	created := &node{
		kind:   KindSymlink,
		mode:   0o777,
		mtime:  f.now(),
		name:   name,
		parent: parent,
		target: target,
		seq:    f.seq.Add(1),
	}
	parent.children[name] = created
	return nil
}

// Readlink returns the target stored for a symlink. It does not follow the
// link.
func (f *FS) Readlink(ctx context.Context, p string) (string, error) {
	attr, err := f.lstat(ctx, p)
	if err != nil {
		return "", err
	}
	if attr.Kind != KindSymlink {
		return "", fmt.Errorf("%w: %s is a %s", ErrInvalid, p, kindName(attr.Kind))
	}
	return attr.LinkTarget, nil
}

// Chmod changes the permission bits of p. The mode is recorded on the overlay
// node and written into the next snapshot, so a restore and a reopen both see
// it. Like chmod(2) it follows a symlink in the final component.
func (f *FS) Chmod(ctx context.Context, p string, mode os.FileMode) error {
	start := time.Now()
	err := f.chmod(ctx, p, mode)
	f.emit(Event{Op: OpChmod, Path: p, Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) chmod(ctx context.Context, p string, mode os.FileMode) error {
	if f.readOnly {
		return fmt.Errorf("%w: chmod %s", ErrReadOnly, p)
	}
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.mode = int(mode.Perm())
	n.mu.Unlock()
	return nil
}

// Chtimes changes the recorded modification time of p. Snapshots store one
// timestamp per entry, which the NFS transport reports for atime, mtime, and
// ctime, so atime is accepted for POSIX callers but not tracked separately.
// Like chmod(2) it follows a symlink in the final component.
func (f *FS) Chtimes(ctx context.Context, p string, _, mtime time.Time) error {
	start := time.Now()
	err := f.chtimes(ctx, p, mtime)
	f.emit(Event{Op: OpChtimes, Path: p, Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) chtimes(ctx context.Context, p string, mtime time.Time) error {
	if f.readOnly {
		return fmt.Errorf("%w: chtimes %s", ErrReadOnly, p)
	}
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.mtime = mtime
	n.mu.Unlock()
	return nil
}

// Link creates a second name for a file's content. Snapshots have no inode
// identity, so the link is materialized as an independent copy: the usual
// atomic-write pattern (link temp to final, unlink temp) behaves correctly,
// while later writes to either name do not alias each other.
func (f *FS) Link(ctx context.Context, existing, p string) error {
	start := time.Now()
	err := f.link(ctx, existing, p)
	f.emit(Event{Op: OpLink, Path: p, Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) link(ctx context.Context, existing, p string) error {
	if f.readOnly {
		return fmt.Errorf("%w: link %s", ErrReadOnly, p)
	}
	targetRel, err := Normalize(p)
	if err != nil {
		return err
	}
	if targetRel == "" {
		return fmt.Errorf("%w: cannot replace the root with a link", ErrExists)
	}
	parentRel := parentPath(targetRel)
	name := basePath(targetRel)
	if err := format.ValidateName(name); err != nil {
		return err
	}
	src, err := f.Open(ctx, existing, os.O_RDONLY, 0o644)
	if err != nil {
		return err
	}
	defer src.Close()
	attr, err := src.Stat()
	if err != nil {
		return err
	}
	if attr.Kind != KindFile {
		return fmt.Errorf("%w: hard link source %s is a %s", ErrUnsupported, existing, kindName(attr.Kind))
	}
	seq := f.seq.Add(1)
	spoolPath := f.spoolFile(seq)
	if err := createSpoolFile(spoolPath); err != nil {
		return err
	}
	dst, err := os.OpenFile(spoolPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open spool file: %w", err)
	}
	buf := make([]byte, 1<<20)
	var off int64
	for off < attr.Size {
		want := min(int64(len(buf)), attr.Size-off)
		nread, rerr := src.ReadAt(buf[:want], off)
		if nread > 0 {
			if _, werr := dst.WriteAt(buf[:nread], off); werr != nil {
				_ = dst.Close()
				return fmt.Errorf("write spool file: %w", werr)
			}
			off += int64(nread)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && off >= attr.Size {
				break
			}
			_ = dst.Close()
			return rerr
		}
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("close spool file: %w", err)
	}

	dirs, err := f.lockLoadedDirs(ctx, parentRel)
	if err != nil {
		return err
	}
	defer f.mu.Unlock()
	parent := dirs[0]
	if _, ok := parent.children[name]; ok {
		return fmt.Errorf("%w: %s", ErrExists, targetRel)
	}
	parent.children[name] = &node{
		kind:      KindFile,
		mode:      int(os.FileMode(attr.Mode).Perm()),
		mtime:     attr.ModTime,
		size:      attr.Size,
		name:      name,
		parent:    parent,
		spooled:   true,
		spoolPath: spoolPath,
		seq:       seq,
	}
	return nil
}

// Remove deletes a file, symlink, or empty directory.
func (f *FS) Remove(ctx context.Context, p string) error {
	start := time.Now()
	err := f.remove(ctx, p)
	f.emit(Event{Op: OpRemove, Path: p, Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) remove(ctx context.Context, p string) error {
	if f.readOnly {
		return fmt.Errorf("%w: remove %s", ErrReadOnly, p)
	}
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: cannot remove the root", ErrUnsupported)
	}
	parentRel := parentPath(rel)
	dirs, err := f.lockLoadedDirs(ctx, parentRel)
	if err != nil {
		return err
	}
	defer f.mu.Unlock()
	parent := dirs[0]
	name := basePath(rel)
	child, ok := parent.children[name]
	if !ok || child.removed {
		return fmt.Errorf("%w: %s", ErrNotFound, rel)
	}
	if child.kind == KindDir {
		// An unloaded directory is not an empty one: the check has to look at
		// the entries the tree object lists. This is the one decode left under
		// the lock. Moving it out would mean releasing the lock in the middle of
		// the removal and resolving parent and child again, and it only happens
		// when the directory being removed was never listed.
		if err := f.loadDirLocked(ctx, child); err != nil {
			return err
		}
		if len(child.children) > 0 {
			return fmt.Errorf("%w: %s", ErrNotEmpty, rel)
		}
	}
	delete(parent.children, name)
	child.removed = true
	return nil
}

// Rename moves one entry, replacing the destination when it exists.
//
// An open handle keeps working across a rename: it points at the node, not at
// the path, which is the inode behaviour a POSIX caller expects.
func (f *FS) Rename(ctx context.Context, from, to string) error {
	start := time.Now()
	err := f.rename(ctx, from, to)
	f.emit(Event{Op: OpRename, Path: from, Length: int64(len(to)), Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) rename(ctx context.Context, from, to string) error {
	if f.readOnly {
		return fmt.Errorf("%w: rename %s to %s", ErrReadOnly, from, to)
	}
	sourceRel, err := Normalize(from)
	if err != nil {
		return err
	}
	targetRel, err := Normalize(to)
	if err != nil {
		return err
	}
	if sourceRel == "" || targetRel == "" {
		return fmt.Errorf("%w: cannot rename the root", ErrUnsupported)
	}
	if sourceRel == targetRel {
		return nil
	}
	if err := format.ValidateName(basePath(targetRel)); err != nil {
		return err
	}
	if isDescendant(sourceRel, targetRel) {
		return fmt.Errorf("%w: cannot move %s into itself", ErrUnsupported, sourceRel)
	}
	sourceParentRel := parentPath(sourceRel)
	targetParentRel := parentPath(targetRel)
	dirs, err := f.lockLoadedDirs(ctx, sourceParentRel, targetParentRel)
	if err != nil {
		return err
	}
	defer f.mu.Unlock()
	sourceParent := dirs[0]
	targetParent := dirs[1]
	source, ok := sourceParent.children[basePath(sourceRel)]
	if !ok || source.removed {
		return fmt.Errorf("%w: %s", ErrNotFound, sourceRel)
	}
	targetName := basePath(targetRel)
	if existing, ok := targetParent.children[targetName]; ok {
		// rename(2) reports EISDIR for any source that is not a directory, no
		// matter whether the destination directory is empty.
		if source.kind != KindDir && existing.kind == KindDir {
			return fmt.Errorf("%w: cannot replace directory %s with a file", ErrIsDir, targetRel)
		}
		if source.kind == KindDir && existing.kind != KindDir {
			return fmt.Errorf("%w: %s is a %s", ErrNotDir, targetRel, kindName(existing.kind))
		}
		if existing.kind == KindDir {
			// See remove: this decode stays under the lock because the rename
			// transaction cannot be split without revalidating both parents.
			if err := f.loadDirLocked(ctx, existing); err != nil {
				return err
			}
			if len(existing.children) > 0 {
				return fmt.Errorf("%w: %s", ErrNotEmpty, targetRel)
			}
		}
		delete(targetParent.children, targetName)
		existing.removed = true
	}
	delete(sourceParent.children, source.name)
	source.name = targetName
	source.parent = targetParent
	targetParent.children[targetName] = source
	// A directory's mtime is how a client notices that its entries changed.
	// NFSv3 has no server-side attribute timeout, so a stale mtime here makes a
	// mounted client keep the old directory entry until its own cache expires.
	touchDir(sourceParent)
	if targetParent != sourceParent {
		touchDir(targetParent)
	}
	return nil
}

// isDescendant reports whether child is inside dir.
func isDescendant(dir, child string) bool {
	return strings.HasPrefix(child, dir+"/")
}

// touchDir records that a directory's entries changed. Callers hold the volume
// write lock, which guards structure; the time itself is guarded by the node.
func touchDir(dir *node) {
	dir.mu.Lock()
	dir.mtime = time.Now()
	dir.mu.Unlock()
}

// Truncate changes the size of a file. Growing a file fills the new range with
// zero bytes, which is what truncate(2) does.
func (f *FS) Truncate(ctx context.Context, p string, size int64) error {
	start := time.Now()
	err := f.truncate(ctx, p, size)
	f.emit(Event{Op: OpTruncate, Path: p, Length: size, Duration: time.Since(start), Err: err})
	return err
}

func (f *FS) truncate(ctx context.Context, p string, size int64) error {
	if f.readOnly {
		return fmt.Errorf("%w: truncate %s", ErrReadOnly, p)
	}
	rel, err := Normalize(p)
	if err != nil {
		return err
	}
	n, err := f.resolve(ctx, rel)
	if err != nil {
		return err
	}
	if err := f.truncateNode(ctx, n, size); err != nil {
		return err
	}
	return nil
}

// truncateNode changes the size of a file node. It addresses the node rather
// than a path so an open handle keeps working after a rename.
func (f *FS) truncateNode(ctx context.Context, n *node, size int64) error {
	if f.readOnly {
		return ErrReadOnly
	}
	if size < 0 {
		return fmt.Errorf("%w: negative size %d", ErrUnsupported, size)
	}
	if n.kind == KindDir {
		return ErrIsDir
	}
	if n.kind == KindSymlink {
		return fmt.Errorf("%w: truncating a symlink", ErrUnsupported)
	}
	if err := f.prepareWrite(ctx, n); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	file, err := os.OpenFile(n.spoolPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open spool file: %w", err)
	}
	defer file.Close()
	if err := file.Truncate(size); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}
	n.size = size
	n.contentGen++
	n.snapDigest = ""
	n.snapChunks = nil
	n.mtime = f.now()
	if n.cow {
		n.written = clipRanges(n.written, size)
		// A shrink discards base bytes past the new end; a later grow must see
		// zeros there, not the old base content.
		if size < n.cowBaseSize {
			n.cowBaseSize = size
		}
	}
	return nil
}

// CacheStats returns the cache counters. The benchmark reports them as is.
func (f *FS) CacheStats() store.CacheStats { return f.objects.Stats() }

// Close releases the spool directory this FS created. Files the caller wrote
// survive only if the caller supplied the spool directory; a temporary spool is
// removed, and a snapshot must be taken before Close.
func (f *FS) Close() error {
	if f.closed.Swap(true) {
		return nil
	}
	if f.prefetchCancel != nil {
		f.prefetchCancel()
		f.prefetchWG.Wait()
	}
	if f.ownSpool && f.spool != "" {
		if err := os.RemoveAll(f.spool); err != nil {
			return fmt.Errorf("remove spool directory: %w", err)
		}
	}
	return nil
}

// emit sends an event to the observer, if any.
func (f *FS) emit(ev Event) {
	if f.observer != nil {
		f.observer.Observe(ev)
	}
}

// resolve walks a normalized path and loads each directory it needs on the way.
// It never holds f.mu across a load, so fetching a tree object cannot stall
// other readers.
//
// Symlinks resolve inside the virtual tree. An absolute target or one that
// climbs above the root is refused instead of followed: the workspace is the
// boundary, and a link pointing outside it is a fact about the snapshot, not a
// permission.
func (f *FS) resolve(ctx context.Context, p string) (*node, error) {
	segments := splitPath(p)
	current := f.root
	resolved := make([]string, 0, len(segments))
	hops := 0
	for i := 0; i < len(segments); i++ {
		if current.kind != KindDir {
			return nil, fmt.Errorf("%w: %s is a %s", ErrNotDir, strings.Join(resolved, "/"), kindName(current.kind))
		}
		if err := f.loadDir(ctx, current); err != nil {
			return nil, err
		}
		segment := segments[i]
		f.mu.RLock()
		child, ok := current.children[segment]
		if ok && child.removed {
			ok = false
		}
		f.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, joinPath(strings.Join(resolved, "/"), segment))
		}
		if child.kind == KindSymlink {
			hops++
			if hops > MaxSymlinkHops {
				return nil, fmt.Errorf("%w: %s", ErrSymlinkLoop, p)
			}
			if path.IsAbs(child.target) {
				return nil, fmt.Errorf("%w: %s points at %q", ErrPathEscapes, joinPath(strings.Join(resolved, "/"), segment), child.target)
			}
			joined := path.Join(strings.Join(resolved, "/"), child.target)
			if rest := strings.Join(segments[i+1:], "/"); rest != "" {
				joined = path.Join(joined, rest)
			}
			cleaned := path.Clean(joined)
			if cleaned == "." {
				cleaned = ""
			}
			if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
				return nil, fmt.Errorf("%w: %s resolves to %q", ErrPathEscapes, p, cleaned)
			}
			segments = splitPath(cleaned)
			resolved = resolved[:0]
			current = f.root
			i = -1
			continue
		}
		current = child
		resolved = append(resolved, segment)
	}
	return current, nil
}

// resolveLoadedLocked resolves a normalized path without loading anything. The
// caller holds f.mu, and every directory on the path must already be loaded;
// lockLoadedDirs arranges that for structural operations.
func (f *FS) resolveLoadedLocked(p string) (*node, error) {
	segments := splitPath(p)
	current := f.root
	resolved := make([]string, 0, len(segments))
	hops := 0
	for i := 0; i < len(segments); i++ {
		if current.kind != KindDir {
			return nil, fmt.Errorf("%w: %s is a %s", ErrNotDir, strings.Join(resolved, "/"), kindName(current.kind))
		}
		segment := segments[i]
		child, ok := current.children[segment]
		if !ok || child.removed {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, joinPath(strings.Join(resolved, "/"), segment))
		}
		if child.kind == KindSymlink {
			hops++
			if hops > MaxSymlinkHops {
				return nil, fmt.Errorf("%w: %s", ErrSymlinkLoop, p)
			}
			if path.IsAbs(child.target) {
				return nil, fmt.Errorf("%w: %s points at %q", ErrPathEscapes, joinPath(strings.Join(resolved, "/"), segment), child.target)
			}
			joined := path.Join(strings.Join(resolved, "/"), child.target)
			if rest := strings.Join(segments[i+1:], "/"); rest != "" {
				joined = path.Join(joined, rest)
			}
			cleaned := path.Clean(joined)
			if cleaned == "." {
				cleaned = ""
			}
			if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
				return nil, fmt.Errorf("%w: %s resolves to %q", ErrPathEscapes, p, cleaned)
			}
			segments = splitPath(cleaned)
			resolved = resolved[:0]
			current = f.root
			i = -1
			continue
		}
		current = child
		resolved = append(resolved, segment)
	}
	return current, nil
}
