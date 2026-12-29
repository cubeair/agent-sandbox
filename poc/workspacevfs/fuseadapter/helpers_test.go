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
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

func TestErrnoMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"nil", nil, 0},
		{"not found", vfs.ErrNotFound, syscall.ENOENT},
		{"not dir", vfs.ErrNotDir, syscall.ENOTDIR},
		{"is dir", vfs.ErrIsDir, syscall.EISDIR},
		{"not empty", vfs.ErrNotEmpty, syscall.ENOTEMPTY},
		{"escapes", vfs.ErrPathEscapes, syscall.EPERM},
		{"symlink loop", vfs.ErrSymlinkLoop, syscall.ELOOP},
		{"read only", vfs.ErrReadOnly, syscall.EROFS},
		{"exists", vfs.ErrExists, syscall.EEXIST},
		{"chunk missing", vfs.ErrChunkMissing, syscall.EIO},
		{"chunk corrupt", vfs.ErrChunkCorrupt, syscall.EIO},
		{"corrupt manifest", vfs.ErrCorruptManifest, syscall.EIO},
		{"case collision", vfs.ErrCaseCollision, syscall.EINVAL},
		{"unsupported", vfs.ErrUnsupported, syscall.EOPNOTSUPP},
		{"permission", os.ErrPermission, syscall.EACCES},
		{"context canceled", context.Canceled, syscall.EINTR},
		{"deadline", context.DeadlineExceeded, syscall.ETIMEDOUT},
		{"unknown", errors.New("boom"), syscall.EIO},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errno(tc.err); got != tc.want {
				t.Fatalf("errno(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	// Wrapped errors map like their cause.
	if got := errno(fmt.Errorf("stat x: %w", vfs.ErrNotFound)); got != syscall.ENOENT {
		t.Fatalf("wrapped not found = %v", got)
	}
}

func TestPlanOpen(t *testing.T) {
	cfg := Config{DirectIOThreshold: 1024}
	small := vfs.Attr{Kind: vfs.KindFile, Size: 10}
	large := vfs.Attr{Kind: vfs.KindFile, Size: 2048}

	cases := []struct {
		name      string
		flags     int
		attr      vfs.Attr
		wantFlags uint32
	}{
		{
			name:      "read only small file keeps the cache",
			flags:     os.O_RDONLY,
			attr:      small,
			wantFlags: fuse.FOPEN_KEEP_CACHE,
		},
		{
			name:      "read only large file bypasses the cache",
			flags:     os.O_RDONLY,
			attr:      large,
			wantFlags: fuse.FOPEN_DIRECT_IO,
		},
		{
			name:      "write handle bypasses the cache",
			flags:     os.O_RDWR,
			attr:      small,
			wantFlags: fuse.FOPEN_DIRECT_IO,
		},
		{
			name:      "append is stripped from the core flag",
			flags:     os.O_WRONLY | os.O_APPEND,
			attr:      small,
			wantFlags: fuse.FOPEN_DIRECT_IO,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := planOpen(uint32(tc.flags), 0o644, tc.attr, cfg)
			if plan.fuseFlags != tc.wantFlags {
				t.Fatalf("fuseFlags = %#x, want %#x", plan.fuseFlags, tc.wantFlags)
			}
			if plan.append != (tc.flags&os.O_APPEND != 0) {
				t.Fatalf("append = %v", plan.append)
			}
			if plan.coreFlag&syscall.O_APPEND != 0 {
				t.Fatalf("core flag kept O_APPEND: %#x", plan.coreFlag)
			}
			if tc.flags&os.O_WRONLY != 0 && !plan.writable {
				t.Fatal("write handle not marked writable")
			}
		})
	}
	if got := (Config{}).withDefaults().DirectIOThreshold; got != DefaultDirectIOBytes {
		t.Fatalf("default DirectIOThreshold = %d", got)
	}
	if got := (Config{}).withDefaults().NegativeTimeout; got != DefaultNegativeTimeout {
		t.Fatalf("default NegativeTimeout = %v", got)
	}
}

func TestFillAttr(t *testing.T) {
	when := time.Unix(1700000000, 123456789)
	file := vfs.Attr{Kind: vfs.KindFile, Mode: 0o640, Size: 5000, ModTime: when}
	var out fuse.Attr
	fillAttr(&out, file, 42, 7, 8)
	if out.Ino != 42 || out.Size != 5000 || out.Blocks != 10 || out.Blksize != blockSize {
		t.Fatalf("file attr = %+v", out)
	}
	if out.Mode != wops.ModeFile|0o640 {
		t.Fatalf("mode = %#o", out.Mode)
	}
	if out.Nlink != 1 {
		t.Fatalf("nlink = %d", out.Nlink)
	}
	if out.Owner.Uid != 7 || out.Owner.Gid != 8 {
		t.Fatalf("owner = %+v", out.Owner)
	}
	if out.Mtime != uint64(when.Unix()) || out.Mtimensec != uint32(when.Nanosecond()) {
		t.Fatalf("mtime = %d.%d", out.Mtime, out.Mtimensec)
	}

	dir := vfs.Attr{Kind: vfs.KindDir, Mode: 0o755, ModTime: when}
	fillAttr(&out, dir, 43, 7, 8)
	if out.Mode != wops.ModeDir|0o755 || out.Nlink != 2 || out.Size != 0 {
		t.Fatalf("dir attr = %+v", out)
	}

	link := vfs.Attr{Kind: vfs.KindSymlink, Mode: 0o777, ModTime: when}
	fillAttr(&out, link, 44, 7, 8)
	if out.Mode != wops.ModeLink|0o777 {
		t.Fatalf("symlink mode = %#o", out.Mode)
	}
}

func TestInodeTable(t *testing.T) {
	table := newInodeTable()
	first := table.ino("dir/a.txt")
	if again := table.ino("dir/a.txt"); again != first {
		t.Fatalf("same path got %d then %d", first, again)
	}
	other := table.ino("dir/b.txt")
	if other == first {
		t.Fatalf("two paths share inode %d", first)
	}
	if got := table.size(); got != 2 {
		t.Fatalf("size = %d", got)
	}

	table.rename("dir", "moved")
	if got := table.ino("moved/a.txt"); got != first {
		t.Fatalf("rename changed inode %d -> %d", first, got)
	}
	if got := table.ino("moved/b.txt"); got != other {
		t.Fatalf("rename changed inode of b.txt: %d", got)
	}
	if _, ok := table.byPath["dir/a.txt"]; ok {
		t.Fatal("old path kept its inode")
	}

	// A new file at a reused path gets a fresh number.
	table.forget("moved")
	if got := table.ino("moved/a.txt"); got == first {
		t.Fatalf("recycled inode number %d after unlink", got)
	}
	if got := table.size(); got != 1 {
		t.Fatalf("size after forget = %d, want 1", got)
	}
}
