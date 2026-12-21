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
	"bytes"
	"context"
	"fmt"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

func openTestFile(t *testing.T, provider *fakeProvider, path string, flag int) *File {
	t.Helper()
	adapter, err := New(Config{Provider: provider})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	handle, plan, e := (&ops{state: adapter.state}).open(context.Background(), path, uint32(flag), 0o644)
	if e != 0 {
		t.Fatalf("open %s = %v", path, e)
	}
	return &File{state: adapter.state, handle: handle, ino: adapter.state.inodes.ino(path), append: plan.append, writable: plan.writable}
}

func TestFileReadUsesRequestOffset(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", 0)
	defer func() { _ = file.Release(context.Background()) }()

	dest := make([]byte, 16)
	result, e := file.Read(context.Background(), dest, 6)
	if e != 0 {
		t.Fatalf("read = %v", e)
	}
	got, status := result.Bytes(nil)
	if status != fuse.OK {
		t.Fatalf("status = %v", status)
	}
	// "hello world" from offset 6 is "world": a short read at EOF is a success.
	if string(got) != "world" {
		t.Fatalf("read from 6 = %q, want %q", got, "world")
	}
}

func TestFileReadPastEndReturnsNoData(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", 0)
	defer func() { _ = file.Release(context.Background()) }()

	result, e := file.Read(context.Background(), make([]byte, 8), 64)
	if e != 0 {
		t.Fatalf("read past end = %v", e)
	}
	if got, _ := result.Bytes(nil); len(got) != 0 {
		t.Fatalf("read past end returned %q", got)
	}
}

func TestFileWriteAtRequestOffset(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", os.O_RDWR)
	defer func() { _ = file.Release(context.Background()) }()

	n, e := file.Write(context.Background(), []byte("XYZ"), 6)
	if e != 0 || n != 3 {
		t.Fatalf("write = %d, %v", n, e)
	}
	entry, _ := provider.entry("a.txt")
	if string(entry.data) != "hello XYZld" {
		t.Fatalf("content = %q", entry.data)
	}
}

func TestFileAppendWritesAtCurrentSize(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", os.O_RDWR|os.O_APPEND)
	defer func() { _ = file.Release(context.Background()) }()

	if _, e := file.Write(context.Background(), []byte("!"), 0); e != 0 {
		t.Fatalf("append write = %v", e)
	}
	if _, e := file.Write(context.Background(), []byte("?"), 2); e != 0 {
		t.Fatalf("second append write = %v", e)
	}
	entry, _ := provider.entry("a.txt")
	if string(entry.data) != "hello world!?" {
		t.Fatalf("append content = %q", entry.data)
	}
}

func TestFileFsync(t *testing.T) {
	provider := newFakeProvider()
	reader := openTestFile(t, provider, "a.txt", 0)
	if e := reader.Fsync(context.Background(), 0); e != 0 {
		t.Fatalf("read-only fsync = %v", e)
	}
	if _, syncs := provider.counts(); syncs != 0 {
		t.Fatalf("read-only fsync synced %d times", syncs)
	}
	_ = reader.Release(context.Background())

	writer := openTestFile(t, provider, "a.txt", os.O_RDWR)
	defer func() { _ = writer.Release(context.Background()) }()
	if e := writer.Fsync(context.Background(), 0); e != 0 {
		t.Fatalf("fsync = %v", e)
	}
	if _, syncs := provider.counts(); syncs != 1 {
		t.Fatalf("fsync synced %d times, want 1", syncs)
	}
}

func TestFileReleaseIsIdempotent(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", 0)
	if e := file.Release(context.Background()); e != 0 {
		t.Fatalf("release = %v", e)
	}
	if e := file.Release(context.Background()); e != 0 {
		t.Fatalf("second release = %v", e)
	}
	if closes, _ := provider.counts(); closes != 1 {
		t.Fatalf("handle closed %d times, want 1", closes)
	}
}

func TestFileSetattrTruncates(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", os.O_RDWR)
	defer func() { _ = file.Release(context.Background()) }()

	in := &fuse.SetAttrIn{}
	in.Valid = fuse.FATTR_SIZE
	in.Size = 5
	var out fuse.AttrOut
	if e := file.Setattr(context.Background(), in, &out); e != 0 {
		t.Fatalf("setattr size = %v", e)
	}
	if out.Size != 5 {
		t.Fatalf("attr size after truncate = %d", out.Size)
	}
	entry, _ := provider.entry("a.txt")
	if string(entry.data) != "hello" {
		t.Fatalf("content after truncate = %q", entry.data)
	}

	other := &fuse.SetAttrIn{}
	other.Valid = fuse.FATTR_MODE
	other.Mode = 0o600
	if e := file.Setattr(context.Background(), other, &out); e != 0 {
		t.Fatalf("setattr mode = %v", e)
	}
	if entry, _ := provider.entry("a.txt"); entry.mode != 0o600 {
		t.Fatalf("mode after fchmod = %o, want 600", entry.mode)
	}
	// Ownership is still not stored.
	owner := &fuse.SetAttrIn{}
	owner.Valid = fuse.FATTR_UID
	if e := file.Setattr(context.Background(), owner, &out); e != syscall.ENOTSUP {
		t.Fatalf("setattr uid = %v, want ENOTSUP", e)
	}

	// utimes updates the single recorded timestamp through the open handle.
	times := &fuse.SetAttrIn{}
	times.Valid = fuse.FATTR_ATIME | fuse.FATTR_MTIME
	times.Atime = 1700000000
	times.Mtime = 1700000123
	if e := file.Setattr(context.Background(), times, &out); e != 0 {
		t.Fatalf("setattr times = %v", e)
	}
	if got := out.Mtime; got != 1700000123 {
		t.Fatalf("mtime after futimens = %d, want 1700000123", got)
	}
	if entry, _ := provider.entry("a.txt"); entry.mtime.Unix() != 1700000123 {
		t.Fatalf("stored mtime = %d, want 1700000123", entry.mtime.Unix())
	}
	// atime has no independent representation.
	atimeOnly := &fuse.SetAttrIn{}
	atimeOnly.Valid = fuse.FATTR_ATIME
	atimeOnly.Atime = 1700000000
	if e := file.Setattr(context.Background(), atimeOnly, &out); e != syscall.ENOTSUP {
		t.Fatalf("setattr atime only = %v, want ENOTSUP", e)
	}
}

func TestNodeSetattrStoresMode(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", os.O_RDONLY)
	defer func() { _ = file.Release(context.Background()) }()
	node := &Node{state: file.state}

	in := &fuse.SetAttrIn{}
	in.Valid = fuse.FATTR_MODE
	in.Mode = 0o600
	var out fuse.AttrOut
	if e := node.Setattr(context.Background(), file, in, &out); e != 0 {
		t.Fatalf("chmod through the node = %v", e)
	}
	if entry, _ := provider.entry("a.txt"); entry.mode != 0o600 {
		t.Fatalf("mode after chmod = %o, want 600", entry.mode)
	}
	times := &fuse.SetAttrIn{}
	times.Valid = fuse.FATTR_MTIME
	times.Mtime = 1700000000
	if e := node.Setattr(context.Background(), file, times, &out); e != 0 {
		t.Fatalf("utimes through the node = %v", e)
	}
	if entry, _ := provider.entry("a.txt"); entry.mtime.Unix() != 1700000000 {
		t.Fatalf("mtime after utimes = %d, want 1700000000", entry.mtime.Unix())
	}
	atimeOnly := &fuse.SetAttrIn{}
	atimeOnly.Valid = fuse.FATTR_ATIME
	atimeOnly.Atime = 1700000000
	if e := node.Setattr(context.Background(), file, atimeOnly, &out); e != syscall.ENOTSUP {
		t.Fatalf("atime-only utimes through the node = %v, want ENOTSUP", e)
	}
}

func TestNodeSetattrTruncateThroughHandle(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", os.O_RDWR)
	defer func() { _ = file.Release(context.Background()) }()
	node := &Node{state: file.state}

	// This is the request the kernel sends for O_TRUNC and for ftruncate: the
	// size, the handle, and its own bookkeeping bits. Treating the bookkeeping
	// as an unsupported attribute made truncate fail with EOPNOTSUPP.
	in := &fuse.SetAttrIn{}
	in.Valid = fuse.FATTR_SIZE | fuse.FATTR_FH | fuse.FATTR_CTIME | fuse.FATTR_KILL_SUIDGID
	in.Size = 5
	var out fuse.AttrOut
	if e := node.Setattr(context.Background(), file, in, &out); e != 0 {
		t.Fatalf("setattr size with kernel bits = %v, want success", e)
	}
	if out.Size != 5 {
		t.Fatalf("size after truncate = %d, want 5", out.Size)
	}
	if entry, _ := provider.entry("a.txt"); string(entry.data) != "hello" {
		t.Fatalf("content after truncate = %q, want hello", entry.data)
	}
	// The transport has no cursor: a read still starts at the offset the
	// request names, and the truncate did not change that.
	result, e := file.Read(context.Background(), make([]byte, 4), 1)
	if e != 0 {
		t.Fatalf("read after truncate = %v", e)
	}
	got, status := result.Bytes(nil)
	if status != fuse.OK || string(got) != "ello" {
		t.Fatalf("read at 1 = %q (%v), want ello", got, status)
	}
}

func TestTruncatePathErrnos(t *testing.T) {
	provider := newFakeProvider()
	ctx := context.Background()
	adapter, err := New(Config{Provider: provider})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	o := &ops{state: adapter.state}
	if e := o.truncate(ctx, "missing.txt", 1); e != syscall.ENOENT {
		t.Fatalf("truncate missing = %v, want ENOENT", e)
	}
	if e := o.truncate(ctx, "dir", 1); e != syscall.EISDIR {
		t.Fatalf("truncate directory = %v, want EISDIR", e)
	}

	readOnly, err := New(Config{Provider: provider, ReadOnly: true})
	if err != nil {
		t.Fatalf("New read-only: %v", err)
	}
	if e := (&ops{state: readOnly.state}).truncate(ctx, "a.txt", 1); e != syscall.EROFS {
		t.Fatalf("truncate read-only = %v, want EROFS", e)
	}
}

func TestFileGetattrUsesHandle(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", 0)
	defer func() { _ = file.Release(context.Background()) }()
	var out fuse.AttrOut
	if e := file.Getattr(context.Background(), &out); e != 0 {
		t.Fatalf("fstat = %v", e)
	}
	if out.Size != uint64(len("hello world")) || out.Ino == 0 {
		t.Fatalf("fstat attr = %+v", out)
	}
}

func TestFilePassthroughDeclined(t *testing.T) {
	provider := newFakeProvider()
	file := openTestFile(t, provider, "a.txt", 0)
	defer func() { _ = file.Release(context.Background()) }()
	if fd, ok := file.PassthroughFd(); ok || fd != 0 {
		t.Fatalf("PassthroughFd = %d, %v; want it declined", fd, ok)
	}
}

// TestOrphanedHandleKeepsItsOwnInode covers the attribute refresh of a file that
// was unlinked while it was open. Refreshing through the path would allocate a
// second number for a name that no longer exists and leave the inode the kernel
// still holds with its pre-write size for the rest of the mount.
func TestOrphanedHandleKeepsItsOwnInode(t *testing.T) {
	provider := newFakeProvider()
	adapter, err := New(Config{Provider: provider})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	handle, plan, e := (&ops{state: adapter.state}).open(context.Background(), "a.txt", uint32(os.O_RDWR), 0)
	if e != 0 {
		t.Fatalf("open = %v", e)
	}
	ino := adapter.state.inodes.ino("a.txt")
	file := &File{state: adapter.state, handle: handle, ino: ino, writable: plan.writable}
	defer func() { _ = file.Release(context.Background()) }()

	if e := (&ops{state: adapter.state}).remove(context.Background(), "", "a.txt"); e != 0 {
		t.Fatalf("unlink = %v", e)
	}
	if _, e := file.Write(context.Background(), []byte("!"), 11); e != 0 {
		t.Fatalf("write through an unlinked handle = %v", e)
	}
	if attr, ok := adapter.state.recall(ino); !ok || attr.Size != 12 {
		t.Fatalf("inode %d attributes = %+v (remembered %v), want size 12", ino, attr, ok)
	}
	if got := adapter.InodeCount(); got != 0 {
		t.Fatalf("the write left %d inode-table entries for an unlinked path", got)
	}

	node := &Node{state: adapter.state, ino: ino}
	var out fuse.AttrOut
	if e := node.Getattr(context.Background(), file, &out); e != 0 {
		t.Fatalf("fstat through the unlinked handle = %v", e)
	}
	if out.Size != 12 {
		t.Fatalf("fstat size after writing through an unlinked handle = %d, want 12", out.Size)
	}
}

// TestFileConcurrentReads drives one handle from many goroutines at different
// offsets. FUSE sends an offset with every request, so the adapter must never
// keep a shared cursor.
func TestFileConcurrentReads(t *testing.T) {
	provider := newFakeProvider()
	content := make([]byte, 64<<10)
	for i := range content {
		content[i] = byte(i % 251)
	}
	provider.entries["big.bin"] = &fakeEntry{kind: vfs.KindFile, mode: 0o644, data: content}
	file := openTestFile(t, provider, "big.bin", 0)
	defer func() { _ = file.Release(context.Background()) }()

	const readers = 8
	const rounds = 200
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for i := range readers {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			buf := make([]byte, 512)
			for round := range rounds {
				off := int64((reader*7919 + round*104729) % (len(content) - 512))
				result, e := file.Read(context.Background(), buf, off)
				if e != 0 {
					errs <- fmt.Errorf("reader %d read at %d: %v", reader, off, e)
					return
				}
				got, _ := result.Bytes(nil)
				if !bytes.Equal(got, content[off:off+int64(len(got))]) {
					errs <- fmt.Errorf("reader %d read wrong bytes at %d", reader, off)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestWriteOnReadOnlyMountIsRefused(t *testing.T) {
	provider := newFakeProvider()
	adapter, err := New(Config{Provider: provider, ReadOnly: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	handle, err := provider.Open(context.Background(), "a.txt", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("mock open: %v", err)
	}
	file := &File{state: adapter.state, handle: handle, writable: true}
	if _, e := file.Write(context.Background(), []byte("x"), 0); e != syscall.EROFS {
		t.Fatalf("write on a read-only mount = %v, want EROFS", e)
	}
	in := &fuse.SetAttrIn{}
	in.Valid = fuse.FATTR_SIZE
	in.Size = 1
	var out fuse.AttrOut
	if e := file.Setattr(context.Background(), in, &out); e != syscall.EROFS {
		t.Fatalf("truncate on a read-only mount = %v, want EROFS", e)
	}
	touch := &fuse.SetAttrIn{}
	touch.Valid = fuse.FATTR_MTIME
	touch.Mtime = 1700000000
	if e := file.Setattr(context.Background(), touch, &out); e != syscall.EROFS {
		t.Fatalf("utimes on a read-only mount = %v, want EROFS", e)
	}
}

// TestAppendIsSerializedAcrossHandles checks that two O_APPEND handles of one
// mount cannot both read the same size and overwrite each other. A per-handle
// lock passes with one handle and loses writes with two.
func TestAppendIsSerializedAcrossHandles(t *testing.T) {
	provider := newFakeProvider()
	provider.writeDelay = 2 * time.Millisecond
	adapter, err := New(Config{Provider: provider})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	openAppend := func() *File {
		handle, plan, e := (&ops{state: adapter.state}).open(context.Background(), "a.txt", uint32(os.O_RDWR|os.O_APPEND), 0)
		if e != 0 {
			t.Fatalf("open: %v", e)
		}
		return &File{state: adapter.state, handle: handle, ino: adapter.state.inodes.ino("a.txt"), append: plan.append, writable: true}
	}
	first, second := openAppend(), openAppend()
	defer func() { _ = first.Release(context.Background()) }()
	defer func() { _ = second.Release(context.Background()) }()

	const writes = 2
	payload := []byte("0123456789abcdef")
	var wg sync.WaitGroup
	for _, file := range []*File{first, second} {
		wg.Add(1)
		go func(f *File) {
			defer wg.Done()
			for range writes {
				if _, e := f.Write(context.Background(), payload, 0); e != 0 {
					t.Errorf("append write = %v", e)
					return
				}
			}
		}(file)
	}
	wg.Wait()

	entry, _ := provider.entry("a.txt")
	want := len("hello world") + 2*writes*len(payload)
	if len(entry.data) != want {
		t.Fatalf("append result is %d bytes, want %d (lost writes)", len(entry.data), want)
	}
}
