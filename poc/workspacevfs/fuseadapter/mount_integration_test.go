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

//go:build linux && wsvfsfuse

package fuseadapter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// TestMountIntegration mounts a real snapshot workspace through /dev/fuse and
// checks it with ordinary system calls.
//
// It needs a user namespace that maps the caller to root, plus a fuse device,
// and it is skipped otherwise. Run it through testdata/mount-integration.sh: the
// test binary is started inside `unshare -Urm`, and the mount is only visible in
// that namespace.
func TestMountIntegration(t *testing.T) {
	if os.Getenv("WSVFS_IN_USERNS") != "1" {
		fmt.Fprintln(os.Stderr, "TestMountIntegration skipped: it needs /dev/fuse and a user namespace; run testdata/mount-integration.sh")
		t.Skip("run testdata/mount-integration.sh, which starts this test inside unshare -Urm")
	}

	ctx := context.Background()
	work := t.TempDir()
	source := filepath.Join(work, "source")
	spool := filepath.Join(work, "spool")
	mountpoint := filepath.Join(work, "mnt")
	for _, dir := range []string{source, spool, mountpoint, filepath.Join(source, "nested")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// A file larger than two default chunks (1 MiB each), so reads have to span
	// chunk boundaries at offsets the kernel chooses.
	big := make([]byte, 3<<20+512<<10)
	for i := range big {
		big[i] = byte(i % 251)
	}
	small := []byte("hello from the mount\n")
	writeFile(t, filepath.Join(source, "small.txt"), small)
	writeFile(t, filepath.Join(source, "nested", "big.bin"), big)
	writeFile(t, filepath.Join(source, "empty.txt"), nil)
	if err := os.Symlink("small.txt", filepath.Join(source, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	snapshots := store.NewMemorySnapshots()
	objects := store.NewMemory()
	built, err := vfs.Build(ctx, snapshots, objects, source, vfs.BuildOptions{Source: "mount-integration"})
	if err != nil {
		t.Fatalf("build snapshot: %v", err)
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: objects, MemoryBytes: 64 << 20})
	if err != nil {
		t.Fatalf("open cache: %v", err)
	}
	volume, err := vfs.Open(ctx, vfs.Options{
		Snapshots: snapshots,
		Objects:   cache,
		ID:        built.ID,
		SpoolDir:  spool,
	})
	if err != nil {
		t.Fatalf("open volume: %v", err)
	}
	defer volume.Close()

	adapter, err := New(Config{
		Provider:    NewCoreProvider(volume, spool),
		Mountpoint:  mountpoint,
		SpoolDir:    spool,
		DirectMount: os.Getenv("WSVFS_MOUNT_VIA_HELPER") != "1",
	})
	if err != nil {
		t.Fatalf("new adapter: %v", err)
	}
	if err := adapter.Mount(ctx); err != nil {
		t.Fatalf("mount: %v", err)
	}
	unmounted := false
	t.Cleanup(func() {
		if !unmounted {
			if err := adapter.Unmount(); err != nil {
				t.Logf("cleanup unmount: %v", err)
			}
			if err := removeMountpoint(mountpoint); err != nil {
				t.Logf("cleanup remove mountpoint: %v", err)
			}
		}
	})

	mountLine := mountLineFor(t, mountpoint)
	if !strings.Contains(mountLine, "fuse") {
		t.Fatalf("mount line does not name fuse: %q", mountLine)
	}
	t.Logf("/proc/mounts: %s", mountLine)

	// Readdir and lookup.
	names := readDirNames(t, mountpoint)
	for _, want := range []string{"empty.txt", "link", "nested", "small.txt"} {
		if !names[want] {
			t.Fatalf("readdir root = %v, missing %q", names, want)
		}
	}
	info, err := os.Stat(filepath.Join(mountpoint, "nested", "big.bin"))
	if err != nil {
		t.Fatalf("stat big.bin: %v", err)
	}
	if info.Size() != int64(len(big)) {
		t.Fatalf("stat big.bin size = %d, want %d", info.Size(), len(big))
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("stat big.bin mode = %v", info.Mode())
	}
	if _, err := os.Stat(filepath.Join(mountpoint, "missing")); !os.IsNotExist(err) {
		t.Fatalf("stat missing = %v, want ENOENT", err)
	}
	target, err := os.Readlink(filepath.Join(mountpoint, "link"))
	if err != nil || target != "small.txt" {
		t.Fatalf("readlink = %q, %v", target, err)
	}
	t.Logf("readdir root entries=%d, big.bin size=%d mode=%v, readlink=%q", len(names), info.Size(), info.Mode(), target)

	// read matches the source byte for byte, across chunks.
	got, err := os.ReadFile(filepath.Join(mountpoint, "nested", "big.bin"))
	if err != nil {
		t.Fatalf("read big.bin: %v", err)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("big.bin differs from the source: got %d bytes", len(got))
	}
	if content := readAll(t, filepath.Join(mountpoint, "empty.txt")); len(content) != 0 {
		t.Fatalf("empty.txt read %d bytes", len(content))
	}
	t.Logf("read big.bin: %d bytes match the source exactly; empty.txt is 0 bytes", len(got))

	// Reads at an offset that crosses a chunk boundary, and past the end.
	file, err := os.Open(filepath.Join(mountpoint, "nested", "big.bin"))
	if err != nil {
		t.Fatalf("open big.bin: %v", err)
	}
	window := make([]byte, 256<<10)
	off := int64(1<<20 - 128<<10)
	windowN, err := file.ReadAt(window, off)
	if err != nil && err != io.EOF {
		t.Fatalf("read at %d: %v", off, err)
	}
	if windowN != len(window) {
		t.Fatalf("window read at %d returned %d bytes, want %d", off, windowN, len(window))
	}
	if !bytes.Equal(window[:windowN], big[off:off+int64(windowN)]) {
		t.Fatalf("read at %d returned wrong bytes", off)
	}
	if n, err := file.ReadAt(window, int64(len(big))); n != 0 || (err != nil && err != io.EOF) {
		t.Fatalf("read at EOF = %d, %v", n, err)
	}
	if n, err := file.ReadAt(window, int64(len(big))+4096); n != 0 || (err != nil && err != io.EOF) {
		t.Fatalf("read past EOF = %d, %v", n, err)
	}
	t.Logf("window read at %d: %d bytes; reads at and past EOF returned 0 bytes with io.EOF", off, windowN)
	file.Close()

	// mmap must fail for a file the adapter opened with DIRECT_IO, rather than
	// returning bytes from a partially materialized file.
	mapping, err := os.Open(filepath.Join(mountpoint, "nested", "big.bin"))
	if err != nil {
		t.Fatalf("open for mmap: %v", err)
	}
	if _, mapErr := unix.Mmap(int(mapping.Fd()), 0, 4096, unix.PROT_READ, unix.MAP_SHARED); mapErr == nil {
		t.Fatal("mmap of a DIRECT_IO file succeeded")
	} else if !errors.Is(mapErr, syscall.ENODEV) {
		t.Fatalf("mmap of a DIRECT_IO file = %v, want ENODEV", mapErr)
	} else {
		t.Logf("mmap of a DIRECT_IO file failed as intended: %v", mapErr)
	}
	mapping.Close()
	// fallocate is not implemented; the call has to fail rather than silently do
	// nothing. It needs a writable descriptor to get past the kernel's own check.
	fallocateFile, err := os.OpenFile(filepath.Join(mountpoint, "nested", "big.bin"), os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open for fallocate: %v", err)
	}
	if err := unix.Fallocate(int(fallocateFile.Fd()), 0, 0, 4096); err == nil {
		t.Fatal("fallocate succeeded")
	} else if !errors.Is(err, syscall.ENOTSUP) {
		t.Fatalf("fallocate = %v, want ENOTSUP", err)
	} else {
		t.Logf("fallocate failed as intended: %v", err)
	}
	fallocateFile.Close()

	// copy_file_range is not implemented by the adapter either. This kernel still
	// copies the bytes through its own read/write fallback, so the call succeeds;
	// what must hold is that no route returns wrong or missing data.
	copySource, err := os.Open(filepath.Join(mountpoint, "nested", "big.bin"))
	if err != nil {
		t.Fatalf("open for copy_file_range: %v", err)
	}
	copyPath := filepath.Join(work, "copy.bin")
	copyTarget, err := os.OpenFile(copyPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("create copy target: %v", err)
	}
	copied, err := copyFileRangeAll(copySource, copyTarget, int64(len(big)))
	if err != nil {
		t.Fatalf("copy_file_range out of the mount: %v", err)
	}
	if copied != int64(len(big)) {
		t.Fatalf("copy_file_range copied %d bytes, want %d", copied, len(big))
	}
	copySource.Close()
	copyTarget.Close()
	if content := readAll(t, copyPath); !bytes.Equal(content, big) {
		t.Fatalf("copy_file_range produced %d bytes that differ from the source", len(content))
	}
	t.Logf("copy_file_range copied %d bytes with matching content (the kernel copied without daemon support)", copied)

	// statfs reports the spool filesystem's free space.
	var mountStat, spoolStat unix.Statfs_t
	if err := unix.Statfs(mountpoint, &mountStat); err != nil {
		t.Fatalf("statfs mount: %v", err)
	}
	if err := unix.Statfs(spool, &spoolStat); err != nil {
		t.Fatalf("statfs spool: %v", err)
	}
	t.Logf("statfs: mount bavail=%d bfree=%d blocks=%d bsize=%d; spool bavail=%d bfree=%d blocks=%d",
		mountStat.Bavail, mountStat.Bfree, mountStat.Blocks, mountStat.Bsize,
		spoolStat.Bavail, spoolStat.Bfree, spoolStat.Blocks)
	if mountStat.Bsize != spoolStat.Bsize {
		t.Fatalf("statfs bsize = %d, want %d", mountStat.Bsize, spoolStat.Bsize)
	}
	if delta := int64(mountStat.Bavail) - int64(spoolStat.Bavail); delta > 1024 || delta < -1024 {
		t.Fatalf("statfs bavail = %d, spool has %d", mountStat.Bavail, spoolStat.Bavail)
	}
	if delta := int64(mountStat.Bfree) - int64(spoolStat.Bfree); delta > 1024 || delta < -1024 {
		t.Fatalf("statfs bfree = %d, spool has %d", mountStat.Bfree, spoolStat.Bfree)
	}
	if mountStat.Blocks <= spoolStat.Blocks {
		t.Fatalf("statfs blocks = %d does not include the snapshot's logical size (spool %d)",
			mountStat.Blocks, spoolStat.Blocks)
	}

	// Write, fsync, read back through a fresh open.
	written := filepath.Join(mountpoint, "written.txt")
	payload := bytes.Repeat([]byte("w"), 300<<10)
	writeFileSync(t, written, payload)
	if content := readAll(t, written); !bytes.Equal(content, payload) {
		t.Fatalf("written file read back %d bytes", len(content))
	}
	t.Logf("wrote+fsynced %d bytes and read them back through a fresh open", len(payload))

	// Rename keeps content and removes the old name.
	moved := filepath.Join(mountpoint, "nested", "moved.txt")
	if err := os.Rename(written, moved); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(written); !os.IsNotExist(err) {
		t.Fatalf("old name after rename = %v", err)
	}
	if content := readAll(t, moved); !bytes.Equal(content, payload) {
		t.Fatalf("renamed file read back %d bytes", len(content))
	}

	// Truncate through the mounted file.
	if err := os.Truncate(moved, 10); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if content := readAll(t, moved); len(content) != 10 {
		t.Fatalf("truncated file has %d bytes", len(content))
	}

	// mkdir, rmdir, unlink.
	newDir := filepath.Join(mountpoint, "newdir")
	if err := os.Mkdir(newDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Remove(newDir); err != nil {
		t.Fatalf("rmdir: %v", err)
	}
	if err := os.Remove(moved); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	t.Logf("rename, truncate to 10 bytes, mkdir/rmdir, and unlink all behaved")
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Fatalf("unlinked file = %v", err)
	}
	if err := os.Remove(mountpoint); err == nil {
		t.Fatal("removing a non-empty directory succeeded")
	}

	// Concurrent reads of distinct ranges through one handle.
	file, err = os.Open(filepath.Join(mountpoint, "nested", "big.bin"))
	if err != nil {
		t.Fatalf("reopen big.bin: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			buf := make([]byte, 64<<10)
			for round := range 50 {
				at := int64((reader*4099 + round*7919) % (len(big) - len(buf)))
				n, err := file.ReadAt(buf, at)
				if err != nil && err != io.EOF {
					errs <- fmt.Errorf("reader %d at %d: %w", reader, at, err)
					return
				}
				if n != len(buf) {
					errs <- fmt.Errorf("reader %d read %d bytes at %d, want %d", reader, n, at, len(buf))
					return
				}
				if !bytes.Equal(buf[:n], big[at:at+int64(n)]) {
					errs <- fmt.Errorf("reader %d read wrong bytes at %d", reader, at)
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
	file.Close()

	// fstat on an unlinked but open file keeps working: the inode no longer
	// resolves, so the adapter answers from the attributes it last saw.
	orphan := filepath.Join(mountpoint, "orphan.txt")
	writeFileSync(t, orphan, []byte("orphan-data"))
	orphanFile, err := os.OpenFile(orphan, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open orphan: %v", err)
	}
	if err := os.Remove(orphan); err != nil {
		t.Fatalf("unlink open file: %v", err)
	}
	if info, err := orphanFile.Stat(); err != nil || info.Size() != int64(len("orphan-data")) {
		t.Fatalf("fstat after unlink = %+v, %v", info, err)
	}
	if _, err := orphanFile.WriteAt([]byte("Z"), int64(len("orphan-data"))); err != nil {
		t.Fatalf("write through an unlinked handle: %v", err)
	}
	// The write lands even though the path is gone. The kernel caches attributes
	// for AttrTimeout (one second), so wait for it to ask the adapter again; the
	// adapter answers from the open handle, which still sees the write.
	tail := make([]byte, 1)
	if n, err := orphanFile.ReadAt(tail, int64(len("orphan-data"))); err != nil || n != 1 || tail[0] != 'Z' {
		t.Fatalf("read back through an unlinked handle = %q, %v", tail, err)
	}
	wantOrphanSize := int64(len("orphan-data") + 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := orphanFile.Stat()
		if err != nil {
			t.Fatalf("fstat after writing an unlinked handle: %v", err)
		}
		if info.Size() == wantOrphanSize {
			t.Logf("fstat on an unlinked open file returned %d bytes after the attribute timeout", info.Size())
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fstat on an unlinked open file still reports %d bytes, want %d", info.Size(), wantOrphanSize)
		}
		time.Sleep(50 * time.Millisecond)
	}
	orphanFile.Close()

	// A read-only mount refuses mutations in the adapter and in the kernel.
	readOnlyMount := filepath.Join(work, "mnt-ro")
	if err := os.Mkdir(readOnlyMount, 0o755); err != nil {
		t.Fatalf("mkdir read-only mountpoint: %v", err)
	}
	roAdapter, err := New(Config{
		Provider:    NewCoreProvider(volume, spool),
		Mountpoint:  readOnlyMount,
		SpoolDir:    spool,
		DirectMount: true,
		ReadOnly:    true,
	})
	if err != nil {
		t.Fatalf("new read-only adapter: %v", err)
	}
	if err := roAdapter.Mount(ctx); err != nil {
		t.Fatalf("mount read-only: %v", err)
	}
	roLine := mountLineFor(t, readOnlyMount)
	if !strings.Contains(roLine, "fuse") {
		t.Fatalf("read-only mount line = %q", roLine)
	}
	// Parse the option field instead of searching it as a string: the read-write
	// mount carries group_id=0, which contains "ro" as a substring.
	rwOptions := mountOptions(t, mountpoint)
	t.Logf("read-write mount options: %v", rwOptions)
	if !slices.Contains(rwOptions, "rw") || slices.Contains(rwOptions, "ro") {
		t.Fatalf("read-write mount options = %v", rwOptions)
	}
	if options := mountOptions(t, readOnlyMount); !slices.Contains(options, "ro") {
		t.Fatalf("read-only mount options = %v, want an exact ro option", options)
	}
	if err := os.WriteFile(filepath.Join(readOnlyMount, "nope.txt"), []byte("x"), 0o644); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("write on a read-only mount = %v, want EROFS", err)
	}
	if err := os.Mkdir(filepath.Join(readOnlyMount, "nope"), 0o755); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("mkdir on a read-only mount = %v, want EROFS", err)
	}
	if content := readAll(t, filepath.Join(readOnlyMount, "small.txt")); !bytes.Equal(content, small) {
		t.Fatalf("read on a read-only mount returned %q", content)
	}
	if err := roAdapter.Unmount(); err != nil {
		t.Fatalf("unmount read-only: %v", err)
	}
	waitUnmounted(t, readOnlyMount)
	if err := removeMountpoint(readOnlyMount); err != nil {
		t.Fatalf("remove read-only mountpoint: %v", err)
	}
	t.Logf("read-only mount rejected writes and mkdir with EROFS and served reads")

	// Unmount leaves no entry behind.
	if err := adapter.Unmount(); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	unmounted = true
	waitUnmounted(t, mountpoint)
	if err := removeMountpoint(mountpoint); err != nil {
		t.Fatalf("remove mountpoint after unmount: %v", err)
	}
	t.Logf("concurrent reads: 8 goroutines x 50 rounds verified; unmount left no /proc/mounts entry")
	// The source tree is untouched.
	if content := readAll(t, filepath.Join(source, "nested", "big.bin")); !bytes.Equal(content, big) {
		t.Fatal("source file changed")
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeFileSync(t *testing.T, path string, data []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	if _, err := file.Write(data); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := file.Sync(); err != nil {
		t.Fatalf("fsync %s: %v", path, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func readDirNames(t *testing.T, dir string) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	return names
}

// removeMountpoint retries because the kernel releases a mount's references
// asynchronously after unmount.
func removeMountpoint(path string) error {
	var err error
	for range 50 {
		if err = os.Remove(path); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

// mountOptions returns the comma-separated option field of the /proc/mounts
// line for path, or nil when it is not mounted.
func mountOptions(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		t.Fatalf("read /proc/mounts: %v", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[1] == path {
			return strings.Split(fields[3], ",")
		}
	}
	return nil
}

// copyFileRangeAll copies size bytes with copy_file_range, which may return
// less than the full length for one call.
func copyFileRangeAll(src, dst *os.File, size int64) (int64, error) {
	var done int64
	for done < size {
		// The offsets are separate variables and the kernel may write progress
		// back into them, so the returned count, not the pointer values, is what
		// the loop accumulates.
		in, out := done, done
		n, err := unix.CopyFileRange(int(src.Fd()), &in, int(dst.Fd()), &out, int(size-done), 0)
		done += int64(n)
		if err != nil {
			return done, err
		}
		if n == 0 {
			return done, io.ErrUnexpectedEOF
		}
	}
	return done, nil
}

// waitUnmounted waits until path is gone from /proc/mounts.
func waitUnmounted(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if mountLineFor(t, path) == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still mounted after unmount: %s", mountLineFor(t, path))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// mountLineFor returns the /proc/mounts line for path, or "" when it is not
// mounted.
func mountLineFor(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		t.Fatalf("read /proc/mounts: %v", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[1] == path {
			return strings.Join(fields[:3], " ")
		}
	}
	return ""
}
