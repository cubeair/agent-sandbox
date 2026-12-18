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
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// ErrUnsupported reports an operation or platform this adapter does not
// implement. Mounting on darwin is the main case until the transport is chosen.
var ErrUnsupported = errors.New("fuseadapter: unsupported")

// Config controls one mount.
type Config struct {
	// Provider serves the workspace. Required.
	Provider Provider

	// Mountpoint is the directory the kernel mounts on. Required.
	Mountpoint string

	// SpoolDir is the directory core materializes files into. statfs reports
	// that filesystem's free space, because it bounds what the mount can store.
	SpoolDir string

	// UID and GID are reported for every entry. A snapshot records no ownership.
	UID uint32
	GID uint32

	// Cache timeouts. Zero values fall back to the defaults below.
	EntryTimeout    time.Duration
	AttrTimeout     time.Duration
	NegativeTimeout time.Duration

	// DirectIOThreshold makes opens of files at least this large bypass the page
	// cache, which makes mmap fail loudly instead of reading a partially
	// materialized file. Zero uses the default; a negative value disables the
	// size rule.
	DirectIOThreshold int64

	// ForceDirectIO bypasses the page cache for every open.
	ForceDirectIO bool

	// ReadOnly marks the mount read-only in the options passed to the kernel.
	ReadOnly bool

	// AllowOther lets other users access the mount.
	AllowOther bool

	// MaxWrite and MaxReadAhead bound one kernel request. Zero uses the defaults.
	MaxWrite      int
	MaxReadAhead  int
	MaxBackground int

	// DirectMount mounts through /dev/fuse directly instead of the setuid
	// fusermount helper. It needs CAP_SYS_ADMIN, which a user namespace gives to
	// its mapped root. Minimal images often ship no fusermount at all, so the
	// Linux transport falls back to a direct mount when the helper is missing.
	DirectMount bool

	// Debug turns on go-fuse request logging.
	Debug bool
}

// Default timeouts and sizes. The cache timeouts are short enough that another
// process sees a rename quickly; the kernel invalidates the entries of the
// process that made the change immediately.
const (
	DefaultEntryTimeout    = time.Second
	DefaultAttrTimeout     = time.Second
	DefaultNegativeTimeout = 200 * time.Millisecond
	DefaultDirectIOBytes   = int64(1 << 20)
	DefaultMaxWrite        = 128 << 10
	DefaultMaxReadAhead    = 128 << 10
)

func (c Config) withDefaults() Config {
	if c.EntryTimeout == 0 {
		c.EntryTimeout = DefaultEntryTimeout
	}
	if c.AttrTimeout == 0 {
		c.AttrTimeout = DefaultAttrTimeout
	}
	if c.NegativeTimeout == 0 {
		c.NegativeTimeout = DefaultNegativeTimeout
	}
	if c.DirectIOThreshold == 0 {
		c.DirectIOThreshold = DefaultDirectIOBytes
	}
	if c.MaxWrite == 0 {
		c.MaxWrite = DefaultMaxWrite
	}
	if c.MaxReadAhead == 0 {
		c.MaxReadAhead = DefaultMaxReadAhead
	}
	if c.MaxBackground == 0 {
		c.MaxBackground = 32
	}
	return c
}

// Server is a mount that a transport started.
type Server interface {
	// Unmount detaches the mount. It is safe to call more than once.
	Unmount() error
	// Wait blocks until the mount ends.
	Wait()
}

// state is shared by every node and file of one mount.
type state struct {
	cfg      Config
	provider Provider
	sem      *wops.Ops
	inodes   *inodeTable
	root     *Node

	// appendMu serializes O_APPEND writes for the whole mount. A per-handle lock
	// would let two handles read the same size and overwrite each other.
	appendMu sync.Mutex

	// attrs remembers the last attribute of each inode. An inode whose path was
	// unlinked no longer resolves, but fstat on an open handle must still answer.
	attrMu sync.Mutex
	attrs  map[uint64]vfs.Attr
}

// remember records the attributes of an inode for getattr on an orphaned path.
func (s *state) remember(ino uint64, attr vfs.Attr) {
	s.attrMu.Lock()
	s.attrs[ino] = attr
	s.attrMu.Unlock()
}

// recall returns the last attributes seen for an inode.
func (s *state) recall(ino uint64) (vfs.Attr, bool) {
	s.attrMu.Lock()
	defer s.attrMu.Unlock()
	attr, ok := s.attrs[ino]
	return attr, ok
}

// fillEntry writes attributes and cache timeouts into a lookup result.
func (s *state) fillEntry(out *fuse.EntryOut, attr vfs.Attr, ino uint64) {
	s.remember(ino, attr)
	fillAttr(&out.Attr, attr, ino, s.cfg.UID, s.cfg.GID)
	out.SetEntryTimeout(s.cfg.EntryTimeout)
	out.SetAttrTimeout(s.cfg.AttrTimeout)
}

// Adapter owns one mounted workspace.
type Adapter struct {
	state  *state
	server Server

	once    sync.Once
	unmount error
}

// New builds an adapter without mounting it. Tests use it with a mock provider
// to exercise the node and file methods directly.
func New(cfg Config) (*Adapter, error) {
	if cfg.Provider == nil {
		return nil, fmt.Errorf("%w: a provider is required", ErrUnsupported)
	}
	cfg = cfg.withDefaults()
	s := &state{
		cfg:      cfg,
		provider: cfg.Provider,
		sem: wops.New(cfg.Provider, wops.Config{
			ReadOnly: cfg.ReadOnly,
			SpoolDir: cfg.SpoolDir,
			// FUSE has no darwin transport, but keeping the fold switch tied to
			// the platform matches what the NFS transport does on macOS.
			CaseFold: runtime.GOOS == "darwin",
		}),
		inodes: newInodeTable(),
		attrs:  make(map[uint64]vfs.Attr),
	}
	root := &Node{state: s, ino: rootIno}
	s.root = root
	return &Adapter{state: s}, nil
}

// Mount starts serving the workspace on cfg.Mountpoint.
//
// It needs /dev/fuse and the privileges to mount, so it cannot run in an
// unprivileged sandbox. Everything except the mount call itself is testable
// without either.
func (a *Adapter) Mount(_ context.Context) error {
	if a.server != nil {
		return fmt.Errorf("%w: already mounted", ErrUnsupported)
	}
	if a.state.cfg.Mountpoint == "" {
		return fmt.Errorf("%w: a mountpoint is required", ErrUnsupported)
	}
	server, err := mountPlatform(a.state.cfg, a.state.root)
	if err != nil {
		return err
	}
	a.server = server
	return nil
}

// Unmount detaches the mount. Repeated calls return the first result.
func (a *Adapter) Unmount() error {
	a.once.Do(func() {
		if a.server == nil {
			return
		}
		a.unmount = a.server.Unmount()
	})
	return a.unmount
}

// Server returns the running mount, or nil before Mount.
func (a *Adapter) Server() Server {
	return a.server
}

// Root returns the root node. Tests call node methods on it directly.
func (a *Adapter) Root() *Node {
	return a.state.root
}

// InodeCount reports how many paths currently hold an inode number.
func (a *Adapter) InodeCount() int {
	return a.state.inodes.size()
}

// Reload would swap the mounted snapshot. It is not implemented yet: a swap has
// to invalidate every cached attribute and entry, which is a separate change.
func (a *Adapter) Reload(_ context.Context, snapshotID string) error {
	return fmt.Errorf("%w: reloading to snapshot %q", ErrUnsupported, snapshotID)
}
