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
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"

	"github.com/hanwen/go-fuse/v2/fuse"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

func newTestOps(t *testing.T) (*ops, *fakeProvider) {
	t.Helper()
	provider := newFakeProvider()
	adapter, err := New(Config{Provider: provider, SpoolDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &ops{state: adapter.state}, provider
}

func TestLookupMapsPaths(t *testing.T) {
	o, _ := newTestOps(t)
	ctx := context.Background()

	attr, e := o.lookup(ctx, "", "a.txt")
	if e != 0 {
		t.Fatalf("lookup root a.txt = %v", e)
	}
	if attr.Kind != vfs.KindFile || attr.Size != int64(len("hello world")) {
		t.Fatalf("a.txt attr = %+v", attr)
	}
	attr, e = o.lookup(ctx, "dir", "b.txt")
	if e != 0 || attr.Size != int64(len("nested")) {
		t.Fatalf("lookup dir/b.txt = %+v, %v", attr, e)
	}
	if _, e = o.lookup(ctx, "", "missing"); e != syscall.ENOENT {
		t.Fatalf("lookup missing = %v, want ENOENT", e)
	}
	for _, name := range []string{"", ".", "..", "a/b"} {
		if _, e := o.lookup(ctx, "dir", name); e != syscall.EINVAL {
			t.Fatalf("lookup invalid name %q = %v, want EINVAL", name, e)
		}
	}
}

func TestOpenRejectsDirectories(t *testing.T) {
	o, _ := newTestOps(t)
	if _, _, e := o.open(context.Background(), "dir", uint32(os.O_RDONLY), 0); e != syscall.EISDIR {
		t.Fatalf("open directory = %v, want EISDIR", e)
	}
}

func TestOpenStripsAppendAndSetsDirectIO(t *testing.T) {
	o, provider := newTestOps(t)
	handle, plan, e := o.open(context.Background(), "a.txt", uint32(os.O_WRONLY|os.O_APPEND), 0o644)
	if e != 0 {
		t.Fatalf("open: %v", e)
	}
	defer handle.Close()
	if !plan.append || !plan.writable {
		t.Fatalf("plan = %+v", plan)
	}
	if provider.lastOpenFlag&os.O_APPEND != 0 {
		t.Fatalf("core saw O_APPEND: %#x", provider.lastOpenFlag)
	}
	if plan.fuseFlags&fuse.FOPEN_DIRECT_IO == 0 {
		t.Fatalf("write handle without DIRECT_IO: %#x", plan.fuseFlags)
	}
}

func TestCreateAndMkdir(t *testing.T) {
	o, provider := newTestOps(t)
	ctx := context.Background()

	handle, attr, plan, e := o.create(ctx, "", "new.txt", uint32(os.O_WRONLY|os.O_CREATE|os.O_EXCL), 0o640)
	if e != 0 {
		t.Fatalf("create: %v", e)
	}
	if attr.Size != 0 || attr.Kind != vfs.KindFile {
		t.Fatalf("created attr = %+v", attr)
	}
	if plan.fuseFlags&fuse.FOPEN_DIRECT_IO == 0 {
		t.Fatalf("created handle flags = %#x", plan.fuseFlags)
	}
	handle.Close()
	if _, ok := provider.entry("new.txt"); !ok {
		t.Fatal("created file is not in the workspace")
	}

	if _, _, _, e := o.create(ctx, "", "new.txt", uint32(os.O_WRONLY|os.O_CREATE|os.O_EXCL), 0o640); e != syscall.EEXIST {
		t.Fatalf("create with O_EXCL over an existing file = %v, want EEXIST", e)
	}

	attr, e = o.mkdir(ctx, "", "sub", 0o700)
	if e != 0 || attr.Kind != vfs.KindDir || attr.Mode != 0o700 {
		t.Fatalf("mkdir = %+v, %v", attr, e)
	}
	if _, e := o.mkdir(ctx, "", "sub", 0o700); e != syscall.EEXIST {
		t.Fatalf("mkdir over an existing directory = %v, want EEXIST", e)
	}
	if _, e := o.mkdir(ctx, "", "..", 0o700); e != syscall.EINVAL {
		t.Fatalf("mkdir .. = %v, want EINVAL", e)
	}
}

func TestRemoveSemantics(t *testing.T) {
	o, _ := newTestOps(t)
	ctx := context.Background()
	if e := o.remove(ctx, "", "dir"); e != syscall.ENOTEMPTY {
		t.Fatalf("remove non-empty directory = %v, want ENOTEMPTY", e)
	}
	if e := o.remove(ctx, "", "missing"); e != syscall.ENOENT {
		t.Fatalf("remove missing = %v, want ENOENT", e)
	}
	if e := o.remove(ctx, "", "a.txt"); e != 0 {
		t.Fatalf("remove file = %v", e)
	}
}

// renameNoReplace is RENAME_NOREPLACE on Linux. The value is spelled out so the
// test compiles on every platform the adapter builds for.
const renameNoReplace = 0x1

func TestRenameKeepsInodeNumbers(t *testing.T) {
	o, provider := newTestOps(t)
	ctx := context.Background()
	inoBefore := o.state.inodes.ino("a.txt")

	if e := o.rename(ctx, "", "a.txt", "dir", "moved.txt", 0); e != 0 {
		t.Fatalf("rename = %v", e)
	}
	if _, ok := provider.entry("dir/moved.txt"); !ok {
		t.Fatal("rename did not move the file")
	}
	if got := o.state.inodes.ino("dir/moved.txt"); got != inoBefore {
		t.Fatalf("inode changed across rename: %d -> %d", inoBefore, got)
	}
	if e := o.rename(ctx, "", "a.txt", "dir", "moved.txt", renameNoReplace); e != syscall.EINVAL {
		t.Fatalf("rename with flags = %v, want EINVAL", e)
	}
	if e := o.rename(ctx, "", "..", "", "x", 0); e != syscall.EINVAL {
		t.Fatalf("rename with an invalid source = %v, want EINVAL", e)
	}
}

func TestReadlinkAndTruncate(t *testing.T) {
	o, provider := newTestOps(t)
	ctx := context.Background()

	target, e := o.readlink(ctx, "link")
	if e != 0 || string(target) != "a.txt" {
		t.Fatalf("readlink = %q, %v", target, e)
	}
	if _, e := o.readlink(ctx, "a.txt"); e != syscall.EINVAL {
		t.Fatalf("readlink of a file = %v, want EINVAL", e)
	}
	if e := o.truncate(ctx, "a.txt", 5); e != 0 {
		t.Fatalf("truncate = %v", e)
	}
	if entry, _ := provider.entry("a.txt"); len(entry.data) != 5 {
		t.Fatalf("truncate left %d bytes", len(entry.data))
	}
	if e := o.truncate(ctx, "dir", 0); e != syscall.EISDIR {
		t.Fatalf("truncate a directory = %v, want EISDIR", e)
	}
}

func TestSymlinkChmodAndHardLink(t *testing.T) {
	o, provider := newTestOps(t)
	ctx := context.Background()

	attr, e := o.symlink(ctx, "", "new-link", "a.txt")
	if e != 0 {
		t.Fatalf("symlink = %v", e)
	}
	if attr.Kind != vfs.KindSymlink || attr.LinkTarget != "a.txt" {
		t.Fatalf("symlink attr = %+v", attr)
	}
	if target, e := o.readlink(ctx, "new-link"); e != 0 || string(target) != "a.txt" {
		t.Fatalf("readlink new link = %q, %v", target, e)
	}
	if _, e := o.symlink(ctx, "", "new-link", "dir"); e != syscall.EEXIST {
		t.Fatalf("symlink over an existing entry = %v, want EEXIST", e)
	}

	if e := o.chmod(ctx, "a.txt", 0o600); e != 0 {
		t.Fatalf("chmod = %v", e)
	}
	if entry, _ := provider.entry("a.txt"); entry.mode != 0o600 {
		t.Fatalf("mode = %o, want 600", entry.mode)
	}

	if _, e := o.link(ctx, "", "hard", "a.txt"); e != syscall.EOPNOTSUPP {
		t.Fatalf("link = %v, want EOPNOTSUPP", e)
	}
}

func TestChmodReadOnlyAtOpsLayer(t *testing.T) {
	provider := newFakeProvider()
	adapter, err := New(Config{Provider: provider, ReadOnly: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	o := &ops{state: adapter.state}
	ctx := context.Background()
	if e := o.chmod(ctx, "a.txt", 0o600); e != syscall.EROFS {
		t.Fatalf("chmod on a read-only mount = %v, want EROFS", e)
	}
	if _, e := o.symlink(ctx, "", "l", "a.txt"); e == 0 {
		t.Fatal("symlink succeeded on a read-only mount")
	}
	if e := o.unlink(ctx, "", "a.txt"); e != syscall.EROFS {
		t.Fatalf("unlink on a read-only mount = %v, want EROFS", e)
	}
	if _, e := o.link(ctx, "", "hard", "a.txt"); e != syscall.EROFS {
		t.Fatalf("link on a read-only mount = %v, want EROFS", e)
	}
}

// TestUnlinkAndRmdirCheckTheKind checks the errno a POSIX caller expects: core's
// Remove deletes either kind, so the transport has to refuse the call the
// syscall does not name.
func TestUnlinkAndRmdirCheckTheKind(t *testing.T) {
	o, _ := newTestOps(t)
	ctx := context.Background()

	if e := o.unlink(ctx, "", "dir"); e != syscall.EISDIR {
		t.Fatalf("unlink a directory = %v, want EISDIR", e)
	}
	if e := o.rmdir(ctx, "", "a.txt"); e != syscall.ENOTDIR {
		t.Fatalf("rmdir a file = %v, want ENOTDIR", e)
	}
	if e := o.rmdir(ctx, "", "link"); e != syscall.ENOTDIR {
		t.Fatalf("rmdir a symlink = %v, want ENOTDIR", e)
	}
	if e := o.rmdir(ctx, "", "dir"); e != syscall.ENOTEMPTY {
		t.Fatalf("rmdir a non-empty directory = %v, want ENOTEMPTY", e)
	}
	if _, e := o.mkdir(ctx, "", "empty", 0o755); e != 0 {
		t.Fatalf("mkdir = %v", e)
	}
	if e := o.rmdir(ctx, "", "empty"); e != 0 {
		t.Fatalf("rmdir an empty directory = %v", e)
	}
	if e := o.unlink(ctx, "", "a.txt"); e != 0 {
		t.Fatalf("unlink a file = %v", e)
	}
	if e := o.unlink(ctx, "", "link"); e != 0 {
		t.Fatalf("unlink a symlink = %v", e)
	}
}

func TestStatfsReportsSpoolSpace(t *testing.T) {
	provider := newFakeProvider()
	// A snapshot far larger than the disk makes the assertion meaningful.
	provider.total = 1 << 50
	spool := t.TempDir()
	adapter, err := New(Config{Provider: provider, SpoolDir: spool, Mountpoint: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	o := &ops{state: adapter.state}

	var raw unix.Statfs_t
	if err := unix.Statfs(spool, &raw); err != nil {
		t.Fatalf("unix.Statfs: %v", err)
	}
	realSpace := wops.StatFS{Blocks: raw.Blocks, Bfree: raw.Bfree, Bavail: raw.Bavail, Bsize: uint32(raw.Bsize)}
	var out fuse.StatfsOut
	if e := o.statfs(&out); e != 0 {
		t.Fatalf("statfs = %v", e)
	}
	if out.Bavail != realSpace.Bavail || out.Bfree != realSpace.Bfree {
		t.Fatalf("statfs free = %d/%d, want %d/%d", out.Bfree, out.Bavail, realSpace.Bfree, realSpace.Bavail)
	}
	if out.Bsize != realSpace.Bsize {
		t.Fatalf("statfs bsize = %d, want %d", out.Bsize, realSpace.Bsize)
	}
	// The snapshot's logical size is added to the block count, but it must never
	// show up as free space.
	virtual := uint64(provider.total) / uint64(out.Bsize)
	if out.Blocks != realSpace.Blocks+virtual {
		t.Fatalf("statfs blocks = %d, want %d (real %d + virtual %d)", out.Blocks, realSpace.Blocks+virtual, realSpace.Blocks, virtual)
	}
	if out.Bavail >= uint64(provider.total)/uint64(out.Bsize) {
		t.Fatalf("statfs reports the snapshot as writable space: bavail=%d", out.Bavail)
	}
}

func TestNodeUnsupportedOperations(t *testing.T) {
	provider := newFakeProvider()
	adapter, err := New(Config{Provider: provider})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	node := &Node{state: adapter.state}
	ctx := context.Background()
	var out fuse.EntryOut
	// Symlink and Link are supported through the semantics layer and need a
	// mounted bridge to resolve n.path(), so both are covered by
	// TestSymlinkChmodAndHardLink at the ops layer.
	if _, e := node.Mknod(ctx, "name", 0o600, 0, &out); e != syscall.ENOTSUP {
		t.Fatalf("Mknod = %v", e)
	}
	if _, e := node.Getxattr(ctx, "user.x", nil); e != syscall.ENOTSUP {
		t.Fatalf("Getxattr = %v", e)
	}
	if e := node.Setxattr(ctx, "user.x", nil, 0); e != syscall.ENOTSUP {
		t.Fatalf("Setxattr = %v", e)
	}
	if _, e := node.Listxattr(ctx, nil); e != syscall.ENOTSUP {
		t.Fatalf("Listxattr = %v", e)
	}
	if e := node.Access(ctx, 0); e != 0 {
		t.Fatalf("Access = %v", e)
	}
}

func TestLookupKeepsSymlinksUnresolved(t *testing.T) {
	o, provider := newTestOps(t)
	ctx := context.Background()
	attr, e := o.lookup(ctx, "", "link")
	if e != 0 {
		t.Fatalf("lookup link = %v", e)
	}
	if attr.Kind != vfs.KindSymlink || attr.LinkTarget != "a.txt" {
		t.Fatalf("lookup link = %+v, want the unresolved symlink", attr)
	}
	// The mock resolves links through Stat, so the assertion above fails if the
	// adapter goes back to Stat for lookups.
	resolved, err := provider.Stat(ctx, "link")
	if err != nil || resolved.Kind != vfs.KindFile {
		t.Fatalf("provider Stat did not resolve the link: %+v, %v", resolved, err)
	}
}

func TestReadOnlyMountRejectsMutations(t *testing.T) {
	provider := newFakeProvider()
	adapter, err := New(Config{Provider: provider, ReadOnly: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	o := &ops{state: adapter.state}
	ctx := context.Background()

	if _, _, e := o.open(ctx, "a.txt", uint32(os.O_WRONLY), 0); e != syscall.EROFS {
		t.Fatalf("open for write on a read-only mount = %v, want EROFS", e)
	}
	if _, _, _, e := o.create(ctx, "", "new.txt", uint32(os.O_WRONLY|os.O_CREATE), 0o644); e != syscall.EROFS {
		t.Fatalf("create = %v, want EROFS", e)
	}
	if _, e := o.mkdir(ctx, "", "sub", 0o755); e != syscall.EROFS {
		t.Fatalf("mkdir = %v, want EROFS", e)
	}
	if e := o.remove(ctx, "", "a.txt"); e != syscall.EROFS {
		t.Fatalf("remove = %v, want EROFS", e)
	}
	if e := o.rename(ctx, "", "a.txt", "", "b.txt", 0); e != syscall.EROFS {
		t.Fatalf("rename = %v, want EROFS", e)
	}
	if e := o.truncate(ctx, "a.txt", 0); e != syscall.EROFS {
		t.Fatalf("truncate = %v, want EROFS", e)
	}

	// Reads still work.
	handle, _, e := o.open(ctx, "a.txt", uint32(os.O_RDONLY), 0)
	if e != 0 {
		t.Fatalf("read-only open = %v", e)
	}
	defer handle.Close()
	buf := make([]byte, 5)
	if n, err := handle.ReadAt(buf, 0); err != nil || n != 5 || string(buf) != "hello" {
		t.Fatalf("read through a read-only handle = %q, %v", buf[:n], err)
	}
}
