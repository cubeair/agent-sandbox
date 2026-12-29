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
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// ErrNoSpool reports that no spool directory was configured, so there is no
// writable filesystem whose free space statfs could report.
var ErrNoSpool = errors.New("ops: no spool directory configured")

// Provider is the part of the workspace VFS the transports need. It exists so
// the semantics can be tested without a store, a snapshot, or a kernel mount.
type Provider interface {
	Stat(ctx context.Context, path string) (vfs.Attr, error)
	// Lstat reports a path without following a symlink in its last component.
	// A transport resolves links itself (or not at all), so lookups must not
	// resolve them here.
	Lstat(ctx context.Context, path string) (vfs.Attr, error)
	ReadDir(ctx context.Context, path string) ([]vfs.DirEntry, error)
	Open(ctx context.Context, path string, flag int, perm os.FileMode) (Handle, error)
	Mkdir(ctx context.Context, path string, mode os.FileMode) error
	Symlink(ctx context.Context, path, target string) error
	Chmod(ctx context.Context, path string, mode os.FileMode) error
	Chtimes(ctx context.Context, path string, atime, mtime time.Time) error
	Link(ctx context.Context, existing, path string) error
	Remove(ctx context.Context, path string) error
	Rename(ctx context.Context, from, to string) error
	Truncate(ctx context.Context, path string, size int64) error

	// TotalBytes is the logical size of the snapshot, used to size statfs.
	TotalBytes() int64
	// SnapshotID identifies the mounted snapshot.
	SnapshotID() string
}

// Handle is the part of a core file handle the transports use. Both take an
// explicit offset: a protocol request carries its own, and a shared cursor
// would race between concurrent requests.
type Handle interface {
	ReadAt(p []byte, off int64) (int, error)
	WriteAt(p []byte, off int64) (int, error)
	Truncate(size int64) error
	// Chmod changes the mode of the file the handle was opened for. A path
	// lookup would miss a file that was renamed after the open, which is what
	// fchmod on an open descriptor is for.
	Chmod(mode os.FileMode) error
	// Chtimes changes the modification time of the open file; atime shares the
	// snapshot's single timestamp.
	Chtimes(atime, mtime time.Time) error
	Sync() error
	Close() error
	Stat() (vfs.Attr, error)
	Path() string
}

// Config controls the shared semantics.
type Config struct {
	// ReadOnly rejects every mutation at this layer, so a transport cannot
	// forget the check.
	ReadOnly bool

	// CaseFold resolves a lookup whose exact spelling is missing by matching
	// one entry case-insensitively. It is meant for a darwin client on a
	// case-insensitive volume and is off elsewhere: folding by default would
	// turn a Linux ENOENT into a surprising success.
	CaseFold bool

	// SpoolDir is the directory core materializes files into. StatFS reports
	// that filesystem's free space; empty makes StatFS fail closed.
	SpoolDir string
}

// Ops is the shared semantic layer. It is safe for concurrent use because the
// provider is (core takes its own locks) and Ops holds no mutable state.
type Ops struct {
	provider Provider
	cfg      Config

	foldMu sync.Mutex
}

// New builds the shared layer.
func New(provider Provider, cfg Config) *Ops {
	return &Ops{provider: provider, cfg: cfg}
}

// Config returns the configuration this layer was built with.
func (o *Ops) Config() Config { return o.cfg }

// Resolve normalizes a protocol path and, when case folding is on, replaces
// each component with the spelling that exists.
func (o *Ops) Resolve(ctx context.Context, p string) (string, error) {
	rel, err := Resolve(p)
	if err != nil || !o.cfg.CaseFold || rel == "" {
		return rel, err
	}
	if _, err := o.provider.Lstat(ctx, rel); err == nil {
		return rel, nil
	}
	return o.fold(ctx, rel)
}

// ResolveParent folds only the existing parent components and leaves the final
// entry name unchanged. Create, mkdir, symlink, and rename targets name an
// entry that does not exist yet, so folding the final component would turn a
// valid creation into ENOENT.
func (o *Ops) ResolveParent(ctx context.Context, p string) (string, error) {
	rel, err := Resolve(p)
	if err != nil || !o.cfg.CaseFold || rel == "" {
		return rel, err
	}
	parent, base := Parent(rel), Base(rel)
	if parent == "" {
		return base, nil
	}
	resolvedParent, err := o.Resolve(ctx, parent)
	if err != nil {
		return "", err
	}
	return Join(resolvedParent, base), nil
}

func (o *Ops) resolveWrite(ctx context.Context, p string) (string, error) {
	rel, err := o.Resolve(ctx, p)
	if err == nil || !errors.Is(err, vfs.ErrNotFound) {
		return rel, err
	}
	return o.ResolveParent(ctx, p)
}

func (o *Ops) fold(ctx context.Context, rel string) (string, error) {
	// Fold one component at a time so "Docs/readme.md" finds "docs/README.md"
	// without listing directories the path does not name.
	o.foldMu.Lock()
	defer o.foldMu.Unlock()
	current := ""
	for part := range strings.SplitSeq(rel, "/") {
		entries, err := o.provider.ReadDir(ctx, current)
		if err != nil {
			return "", err
		}
		match := ""
		for _, entry := range entries {
			if !strings.EqualFold(entry.Name, part) {
				continue
			}
			if match != "" && match != entry.Name {
				return "", fmt.Errorf("%w: %s matches more than one entry below %q", vfs.ErrCaseCollision, part, current)
			}
			match = entry.Name
		}
		if match == "" {
			return "", fmt.Errorf("%w: %s", vfs.ErrNotFound, rel)
		}
		current = Join(current, match)
	}
	return current, nil
}

// Stat reports one path without following a symlink in its last component.
func (o *Ops) Stat(ctx context.Context, p string) (Attr, error) {
	rel, err := o.Resolve(ctx, p)
	if err != nil {
		return Attr{}, err
	}
	return o.provider.Lstat(ctx, rel)
}

// Lstat is Stat: core never follows the last component on this call.
func (o *Ops) Lstat(ctx context.Context, p string) (Attr, error) {
	return o.Stat(ctx, p)
}

// Lookup resolves one name below a directory.
func (o *Ops) Lookup(ctx context.Context, dir, name string) (Attr, error) {
	if err := ValidName(name); err != nil {
		return Attr{}, err
	}
	return o.Stat(ctx, Join(dir, name))
}

// ReadDir lists a directory.
func (o *Ops) ReadDir(ctx context.Context, p string) ([]vfs.DirEntry, error) {
	rel, err := o.Resolve(ctx, p)
	if err != nil {
		return nil, err
	}
	return o.provider.ReadDir(ctx, rel)
}

// Open opens an existing path.
func (o *Ops) Open(ctx context.Context, p string, flag int, perm os.FileMode) (Handle, Attr, error) {
	rel, err := o.Resolve(ctx, p)
	if err != nil {
		return nil, Attr{}, err
	}
	attr, err := o.provider.Lstat(ctx, rel)
	if err != nil {
		return nil, Attr{}, err
	}
	if attr.Kind == vfs.KindDir {
		return nil, Attr{}, fmt.Errorf("%w: %s", vfs.ErrIsDir, rel)
	}
	if o.writable(flag) && o.cfg.ReadOnly {
		return nil, Attr{}, fmt.Errorf("%w: open %s for writing", vfs.ErrReadOnly, rel)
	}
	handle, err := o.provider.Open(ctx, rel, flag, perm)
	if err != nil {
		return nil, Attr{}, err
	}
	return handle, attr, nil
}

// Create creates a file below dir and opens it.
func (o *Ops) Create(ctx context.Context, dir, name string, flag int, perm os.FileMode) (Handle, Attr, error) {
	if o.cfg.ReadOnly {
		return nil, Attr{}, fmt.Errorf("%w: create %s", vfs.ErrReadOnly, Join(dir, name))
	}
	if err := ValidName(name); err != nil {
		return nil, Attr{}, err
	}
	rel, err := o.resolveWrite(ctx, Join(dir, name))
	if err != nil {
		return nil, Attr{}, err
	}
	handle, err := o.provider.Open(ctx, rel, flag, perm)
	if err != nil {
		return nil, Attr{}, err
	}
	attr, err := handle.Stat()
	if err != nil {
		handle.Close()
		return nil, Attr{}, err
	}
	return handle, attr, nil
}

// Mkdir creates one directory; the parent must exist. The protocol's MkdirAll
// is split here on purpose: core has no recursive create, and silently making
// intermediate directories would accept paths the client never proved.
func (o *Ops) Mkdir(ctx context.Context, dir, name string, mode os.FileMode) (Attr, error) {
	if o.cfg.ReadOnly {
		return Attr{}, fmt.Errorf("%w: mkdir %s", vfs.ErrReadOnly, Join(dir, name))
	}
	if err := ValidName(name); err != nil {
		return Attr{}, err
	}
	rel, err := o.resolveWrite(ctx, Join(dir, name))
	if err != nil {
		return Attr{}, err
	}
	if err := o.provider.Mkdir(ctx, rel, mode); err != nil {
		return Attr{}, err
	}
	return o.provider.Lstat(ctx, rel)
}

// Symlink creates a link whose target is stored verbatim.
func (o *Ops) Symlink(ctx context.Context, dir, name, target string) (Attr, error) {
	if o.cfg.ReadOnly {
		return Attr{}, fmt.Errorf("%w: symlink %s", vfs.ErrReadOnly, Join(dir, name))
	}
	if err := ValidName(name); err != nil {
		return Attr{}, err
	}
	rel, err := o.resolveWrite(ctx, Join(dir, name))
	if err != nil {
		return Attr{}, err
	}
	if err := o.provider.Symlink(ctx, rel, target); err != nil {
		return Attr{}, err
	}
	return o.provider.Lstat(ctx, rel)
}

// Chmod changes permission bits. A transport that cannot express chmod leaves
// this unimplemented; both of ours can.
func (o *Ops) Chmod(ctx context.Context, p string, mode os.FileMode) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: chmod %s", vfs.ErrReadOnly, p)
	}
	rel, err := o.Resolve(ctx, p)
	if err != nil {
		return err
	}
	return o.provider.Chmod(ctx, rel, mode)
}

// Chtimes changes the recorded modification time. The transports that cannot
// express it simply do not call this method.
func (o *Ops) Chtimes(ctx context.Context, p string, atime, mtime time.Time) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: chtimes %s", vfs.ErrReadOnly, p)
	}
	rel, err := o.Resolve(ctx, p)
	if err != nil {
		return err
	}
	return o.provider.Chtimes(ctx, rel, atime, mtime)
}

// Link creates a second name for a file's content. The provider materializes
// it as an independent copy because snapshots have no hard-link identity.
func (o *Ops) Link(ctx context.Context, dir, name, existing string) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: link %s", vfs.ErrReadOnly, Join(dir, name))
	}
	if err := ValidName(name); err != nil {
		return err
	}
	rel, err := o.resolveWrite(ctx, Join(dir, name))
	if err != nil {
		return err
	}
	existingRel, err := o.Resolve(ctx, existing)
	if err != nil {
		return err
	}
	return o.provider.Link(ctx, existingRel, rel)
}

// Remove deletes a file, symlink, or empty directory.
func (o *Ops) Remove(ctx context.Context, dir, name string) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: remove %s", vfs.ErrReadOnly, Join(dir, name))
	}
	if err := ValidName(name); err != nil {
		return err
	}
	return o.RemovePath(ctx, Join(dir, name))
}

// RemovePath deletes one normalized path.
func (o *Ops) RemovePath(ctx context.Context, p string) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: remove %s", vfs.ErrReadOnly, p)
	}
	rel, err := o.Resolve(ctx, p)
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("%w: cannot remove the root", vfs.ErrUnsupported)
	}
	return o.provider.Remove(ctx, rel)
}

// Unlink deletes a file or symlink. POSIX unlink does not remove a directory,
// so a directory is refused instead of being deleted.
func (o *Ops) Unlink(ctx context.Context, dir, name string) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: unlink %s", vfs.ErrReadOnly, Join(dir, name))
	}
	if err := ValidName(name); err != nil {
		return err
	}
	if err := o.requireKind(ctx, Join(dir, name), false); err != nil {
		return err
	}
	return o.RemovePath(ctx, Join(dir, name))
}

// Rmdir deletes an empty directory. A file or symlink is refused: rmdir is the
// call that removes a directory, not the call that removes an entry.
func (o *Ops) Rmdir(ctx context.Context, dir, name string) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: rmdir %s", vfs.ErrReadOnly, Join(dir, name))
	}
	if err := ValidName(name); err != nil {
		return err
	}
	if err := o.requireKind(ctx, Join(dir, name), true); err != nil {
		return err
	}
	return o.RemovePath(ctx, Join(dir, name))
}

// requireKind checks that p is, or is not, a directory before a removal. Core's
// Remove accepts either, so the transport has to pick the answer the POSIX call
// named.
func (o *Ops) requireKind(ctx context.Context, p string, wantDir bool) error {
	attr, err := o.Stat(ctx, p)
	if err != nil {
		return err
	}
	switch {
	case wantDir && attr.Kind != vfs.KindDir:
		return fmt.Errorf("%w: rmdir %s is a %s", vfs.ErrNotDir, p, attr.Kind)
	case !wantDir && attr.Kind == vfs.KindDir:
		return fmt.Errorf("%w: unlink %s", vfs.ErrIsDir, p)
	}
	return nil
}

// Rename moves one entry within one snapshot. Core replaces an existing target
// under its own write lock, which is the POSIX behavior the transports must
// expose.
func (o *Ops) Rename(ctx context.Context, fromDir, name, toDir, newName string) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: rename %s", vfs.ErrReadOnly, Join(fromDir, name))
	}
	if err := ValidName(name); err != nil {
		return err
	}
	if err := ValidName(newName); err != nil {
		return err
	}
	return o.RenamePath(ctx, Join(fromDir, name), Join(toDir, newName))
}

// RenamePath renames two normalized paths.
func (o *Ops) RenamePath(ctx context.Context, from, to string) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: rename %s", vfs.ErrReadOnly, from)
	}
	fromRel, err := o.Resolve(ctx, from)
	if err != nil {
		return err
	}
	toRel, err := o.resolveWrite(ctx, to)
	if err != nil {
		return err
	}
	return o.provider.Rename(ctx, fromRel, toRel)
}

// Truncate sets the size of a file.
func (o *Ops) Truncate(ctx context.Context, p string, size int64) error {
	if o.cfg.ReadOnly {
		return fmt.Errorf("%w: truncate %s", vfs.ErrReadOnly, p)
	}
	rel, err := o.Resolve(ctx, p)
	if err != nil {
		return err
	}
	return o.provider.Truncate(ctx, rel, size)
}

// ReadLink returns a stored link target without following it.
func (o *Ops) ReadLink(ctx context.Context, p string) (string, error) {
	attr, err := o.Lstat(ctx, p)
	if err != nil {
		return "", err
	}
	if attr.Kind != vfs.KindSymlink {
		return "", fmt.Errorf("%w: %s is not a symlink", vfs.ErrInvalid, p)
	}
	return attr.LinkTarget, nil
}

// TotalBytes is the logical size of the mounted snapshot.
func (o *Ops) TotalBytes() int64 { return o.provider.TotalBytes() }

// SnapshotID identifies the mounted snapshot.
func (o *Ops) SnapshotID() string { return o.provider.SnapshotID() }

// writable reports whether a POSIX open flag asks for write access.
func (o *Ops) writable(flag int) bool {
	access := flag & (os.O_WRONLY | os.O_RDWR)
	return access != 0
}
