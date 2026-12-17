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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		DirectMount: true,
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
			_ = adapter.Unmount()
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
	} else {
		t.Logf("mmap of a DIRECT_IO file failed as intended: %v", mapErr)
	}
	mapping.Close()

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

	// Unmount leaves no entry behind.
	if err := adapter.Unmount(); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	unmounted = true
	deadline := time.Now().Add(5 * time.Second)
	for {
		if line := mountLineFor(t, mountpoint); line == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still mounted after unmount: %s", mountLineFor(t, mountpoint))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := os.Remove(mountpoint); err != nil {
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
