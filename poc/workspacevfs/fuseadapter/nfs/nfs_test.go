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

package nfsmount

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	billy "github.com/go-git/go-billy/v5"
	gonfs "github.com/willscott/go-nfs"
	nfsclient "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter"
	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// bigSize is three and a half chunks: the read tests need offsets inside the
// first chunk, exactly on a boundary, and past the last one.
const bigSize = 3<<20 + 512<<10

// counters records what the server asked the store for. The metadata tests
// assert that a directory listing never reads content.
type counters struct {
	readAt  atomic.Int64
	readDir atomic.Int64
	stat    atomic.Int64
	opens   atomic.Int64
}

type countingProvider struct {
	wops.Provider
	c *counters
}

func (p *countingProvider) Stat(ctx context.Context, path string) (vfs.Attr, error) {
	p.c.stat.Add(1)
	return p.Provider.Stat(ctx, path)
}

func (p *countingProvider) Lstat(ctx context.Context, path string) (vfs.Attr, error) {
	p.c.stat.Add(1)
	return p.Provider.Lstat(ctx, path)
}

func (p *countingProvider) ReadDir(ctx context.Context, path string) ([]vfs.DirEntry, error) {
	p.c.readDir.Add(1)
	return p.Provider.ReadDir(ctx, path)
}

func (p *countingProvider) Open(ctx context.Context, path string, flag int, perm os.FileMode) (wops.Handle, error) {
	p.c.opens.Add(1)
	handle, err := p.Provider.Open(ctx, path, flag, perm)
	if err != nil {
		return nil, err
	}
	return &countingHandle{Handle: handle, c: p.c}, nil
}

type countingHandle struct {
	wops.Handle
	c *counters
}

func (h *countingHandle) ReadAt(p []byte, off int64) (int, error) {
	h.c.readAt.Add(1)
	return h.Handle.ReadAt(p, off)
}

// testEnv is one server, one snapshot, and one connected client.
type testEnv struct {
	t        *testing.T
	target   *nfsclient.Target
	mounter  *nfsclient.Mount
	server   *Server
	volume   *vfs.FS
	spool    string
	source   string
	counters *counters
}

// newTestEnv builds a snapshot, serves it over loopback, and mounts it with the
// protocol client. Nothing here needs root, a kernel mount, or /dev/fuse.
func newTestEnv(t *testing.T, readOnly bool) *testEnv {
	t.Helper()
	ctx := context.Background()
	work := t.TempDir()
	source := filepath.Join(work, "source")
	spool := filepath.Join(work, "spool")
	for _, dir := range []string{
		source,
		filepath.Join(source, "dir", "sub"),
		spool,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	big := make([]byte, bigSize)
	for i := range big {
		big[i] = byte(i % 251)
	}
	writeFile(t, filepath.Join(source, "hello.txt"), []byte("hello world\n"))
	writeFile(t, filepath.Join(source, "big.bin"), big)
	writeFile(t, filepath.Join(source, "dir", "nested.txt"), []byte("nested\n"))
	writeFile(t, filepath.Join(source, "dir", "empty.txt"), nil)
	writeFile(t, filepath.Join(source, "dir", "sub", "deep.txt"), []byte("deep\n"))
	if err := os.Symlink("hello.txt", filepath.Join(source, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	snapshots := store.NewMemorySnapshots()
	objects := store.NewMemory()
	built, err := vfs.Build(ctx, snapshots, objects, source, vfs.BuildOptions{Source: "nfs-protocol-test"})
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
		Writes:    objects,
		ID:        built.ID,
		SpoolDir:  spool,
		ReadOnly:  readOnly,
	})
	if err != nil {
		t.Fatalf("open volume: %v", err)
	}

	counts := &counters{}
	provider := &countingProvider{Provider: fuseadapter.NewCoreProvider(volume, spool), c: counts}
	server, err := Serve(ctx, Config{
		Provider:           provider,
		SpoolDir:           spool,
		ReadOnly:           readOnly,
		UID:                1000,
		GID:                1000,
		HandleLimit:        1024,
		ConcurrentHandlers: 4,
	})
	if err != nil {
		volume.Close()
		t.Fatalf("serve: %v", err)
	}

	client, err := nfsclient.DialServiceAtPort("127.0.0.1", server.Port())
	if err != nil {
		_ = server.Shutdown(context.Background())
		volume.Close()
		t.Fatalf("dial: %v", err)
	}
	// The mnt and nfs programs share one listener, so the mount client talks to
	// the same port and never needs a portmapper.
	mounter := &nfsclient.Mount{Client: client}
	target, err := mounter.Mount("/", rpc.AuthNull)
	if err != nil {
		_ = server.Shutdown(context.Background())
		volume.Close()
		t.Fatalf("mount: %v", err)
	}

	env := &testEnv{
		t:        t,
		target:   target,
		mounter:  mounter,
		server:   server,
		volume:   volume,
		spool:    spool,
		source:   source,
		counters: counts,
	}
	t.Cleanup(func() {
		_ = mounter.Unmount()
		_ = server.Shutdown(context.Background())
		_ = volume.Close()
	})
	return env
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// nfsStatus turns a client error back into the wire status so a test can name
// the number the design specifies.
func nfsStatus(err error) uint32 {
	switch {
	case err == nil:
		return nfsclient.NFS3Ok
	case errors.Is(err, os.ErrNotExist):
		return nfsclient.NFS3ErrNoEnt
	case errors.Is(err, os.ErrExist):
		return nfsclient.NFS3ErrExist
	case errors.Is(err, os.ErrPermission):
		return nfsclient.NFS3ErrPerm
	}
	if typed, ok := errors.AsType[*nfsclient.Error](err); ok {
		return typed.ErrorNum
	}
	return ^uint32(0)
}

// rawCall sends one RPC the client library has no helper for and returns the
// NFS status that starts the reply body.
func rawCall(t *testing.T, target *nfsclient.Target, call any) uint32 {
	t.Helper()
	res, err := target.Call(call)
	if err != nil {
		t.Fatalf("rpc call: %v", err)
	}
	status, err := xdr.ReadUint32(res)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	return status
}

func header(proc uint32) rpc.Header {
	return rpc.Header{
		Rpcvers: 2,
		Prog:    nfsclient.Nfs3Prog,
		Vers:    nfsclient.Nfs3Vers,
		Proc:    proc,
		Cred:    rpc.AuthNull,
		Verf:    rpc.AuthNull,
	}
}

func (e *testEnv) dirHandle(t *testing.T, dir string) []byte {
	t.Helper()
	_, fh, err := e.target.Lookup(dir)
	if err != nil {
		t.Fatalf("lookup %s: %v", dir, err)
	}
	return fh
}

// TestMountAndLookup covers assertions 1 and 2 of the protocol list: the mount
// succeeds and a lookup reports the right metadata or NFS3ERR_NOENT.
func TestMountAndLookup(t *testing.T) {
	env := newTestEnv(t, false)

	if _, err := env.target.FSInfo(); err != nil {
		t.Fatalf("FSINFO after mount: %v", err)
	}

	info, fh, err := env.target.Lookup("hello.txt")
	if err != nil {
		t.Fatalf("lookup hello.txt: %v", err)
	}
	if len(fh) == 0 {
		t.Fatal("lookup returned an empty file handle")
	}
	if info.Size() != int64(len("hello world\n")) {
		t.Fatalf("size = %d, want %d", info.Size(), len("hello world\n"))
	}
	if info.IsDir() {
		t.Fatal("hello.txt reported as a directory")
	}
	source, err := os.Stat(filepath.Join(env.source, "hello.txt"))
	if err != nil {
		t.Fatalf("stat source: %v", err)
	}
	if info.Mode().Perm() != source.Mode().Perm() {
		t.Fatalf("mode = %o, want %o", info.Mode().Perm(), source.Mode().Perm())
	}

	if _, _, err := env.target.Lookup("missing.txt"); nfsStatus(err) != nfsclient.NFS3ErrNoEnt {
		t.Fatalf("lookup missing: status = %d, want NOENT", nfsStatus(err))
	}
}

// TestGetattrMatchesSnapshot covers assertion 3: mode, size, and mtime come
// from the snapshot tree, not from a host path.
func TestGetattrMatchesSnapshot(t *testing.T) {
	env := newTestEnv(t, false)

	attr, err := env.target.Getattr("dir/nested.txt")
	if err != nil {
		t.Fatalf("getattr: %v", err)
	}
	source, err := os.Stat(filepath.Join(env.source, "dir", "nested.txt"))
	if err != nil {
		t.Fatalf("stat source: %v", err)
	}
	if got, want := attr.Mode().Perm(), source.Mode().Perm(); got != want {
		t.Fatalf("mode = %o, want %o", got, want)
	}
	if got, want := attr.Size(), source.Size(); got != want {
		t.Fatalf("size = %d, want %d", got, want)
	}
	if got, want := attr.Mtime.Seconds, uint32(source.ModTime().Unix()); got != want {
		t.Fatalf("mtime = %d, want %d", got, want)
	}
	if attr.UID != 1000 || attr.GID != 1000 {
		t.Fatalf("owner = %d:%d, want 1000:1000", attr.UID, attr.GID)
	}
}

// TestReaddirPlusIsMetadataOnly covers assertion 4: listing a directory must
// not read a single byte of content.
func TestReaddirPlusIsMetadataOnly(t *testing.T) {
	env := newTestEnv(t, false)

	env.counters.readAt.Store(0)
	entries, err := env.target.ReadDirPlus("dir")
	if err != nil {
		t.Fatalf("readdirplus: %v", err)
	}
	if len(entries) != 3 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("entries = %v, want nested.txt, empty.txt, sub", names)
	}
	if got := env.counters.readAt.Load(); got != 0 {
		t.Fatalf("listing read content %d times, want 0", got)
	}
}

// TestReadBoundaries covers assertion 5: reads at 0, on a chunk boundary, past
// the last chunk, and across two chunks return exactly the file's bytes.
func TestReadBoundaries(t *testing.T) {
	env := newTestEnv(t, false)

	file, err := env.target.Open("big.bin")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() {
		if cerr := file.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	}()

	want := make([]byte, bigSize)
	for i := range want {
		want[i] = byte(i % 251)
	}
	cases := []struct {
		name string
		off  int64
		n    int
	}{
		{"start", 0, 4096},
		{"chunk-boundary", 1 << 20, 4096},
		{"cross-chunk", (1 << 20) - 1024, 2048},
		{"tail", bigSize - 512, 512},
		{"past-eof", bigSize + 4096, 512},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, tc.n)
			n, err := file.ReadAt(buf, tc.off)
			if tc.off >= bigSize {
				if n != 0 || !errors.Is(err, io.EOF) {
					t.Fatalf("read past EOF = %d, %v; want 0, EOF", n, err)
				}
				return
			}
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("read: %v", err)
			}
			if !bytes.Equal(buf[:n], want[tc.off:tc.off+int64(n)]) {
				t.Fatalf("bytes at %d do not match the snapshot", tc.off)
			}
		})
	}
}

// TestWriteAtOffsets covers assertion 6: three writes at different offsets
// land in the right place, and the repeated opens do not copy the file into
// the spool more than once.
func TestWriteAtOffsets(t *testing.T) {
	env := newTestEnv(t, false)

	file, err := env.target.OpenFile("dir/nested.txt", 0o644)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	writes := []struct {
		off  int64
		data string
	}{
		{0, "AAAA"},
		{100, "BB"},
		{5, "C"},
	}
	for _, w := range writes {
		if _, err := file.Seek(w.off, io.SeekStart); err != nil {
			t.Fatalf("seek %d: %v", w.off, err)
		}
		if n, err := file.Write([]byte(w.data)); err != nil || n != len(w.data) {
			t.Fatalf("write at %d = %d, %v", w.off, n, err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close (COMMIT): %v", err)
	}

	read, err := env.target.Open("dir/nested.txt")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer read.Close()
	buf := make([]byte, 102)
	if _, err := read.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("read back: %v", err)
	}
	// The first write covers 0..3 and the third covers 5, so byte 4 keeps the
	// original file's byte.
	if !bytes.Equal(buf[:4], []byte("AAAA")) {
		t.Fatalf("bytes 0..4 = %q", buf[:4])
	}
	if buf[5] != 'C' {
		t.Fatalf("byte 5 = %q, want C", buf[5])
	}
	if !bytes.Equal(buf[100:102], []byte("BB")) {
		t.Fatalf("bytes 100..102 = %q", buf[100:102])
	}
	if got := countSpoolFiles(t, env.spool); got != 1 {
		t.Fatalf("spool holds %d files after one file was written, want 1", got)
	}
}

func countSpoolFiles(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read spool: %v", err)
	}
	n := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			n++
		}
	}
	return n
}

// TestCreateModes covers assertion 7. UNCHECKED create truncates an existing
// file, which is what the client library sends. GUARDED answers EXIST. The
// library refuses EXCLUSIVE outright, which is recorded rather than hidden.
func TestCreateModes(t *testing.T) {
	env := newTestEnv(t, false)
	dirFH := env.dirHandle(t, "dir")

	// UNCHECKED: the client library's Create.
	if _, err := env.target.Create("dir/created.txt", 0o644); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := env.target.Create("dir/created.txt", 0o644); err != nil {
		t.Fatalf("create existing: %v", err)
	}
	attr, err := env.target.Getattr("dir/created.txt")
	if err != nil {
		t.Fatalf("getattr: %v", err)
	}
	if attr.Size() != 0 {
		t.Fatalf("unchecked create left %d bytes, want a truncated file", attr.Size())
	}

	// GUARDED: NFS3ERR_EXIST when the name is taken.
	guarded := uint32(1)
	status := rawCall(t, env.target, &struct {
		rpc.Header
		Where nfsclient.Diropargs3
		How   uint32
		Attr  nfsclient.Sattr3
	}{
		Header: header(nfsclient.NFSProc3Create),
		Where:  nfsclient.Diropargs3{FH: dirFH, Filename: "created.txt"},
		How:    guarded,
	})
	if status != nfsclient.NFS3ErrExist {
		t.Fatalf("guarded create status = %d, want EXIST", status)
	}

	// EXCLUSIVE is translated to GUARDED by the transport: a new name
	// succeeds, and a taken name reports EXIST like O_CREAT|O_EXCL.
	type exclusiveArgs struct {
		rpc.Header
		Where    nfsclient.Diropargs3
		How      uint32
		Verifier uint64
	}
	exclusive := func(name string) uint32 {
		t.Helper()
		res, err := env.target.Call(&exclusiveArgs{
			Header:   header(nfsclient.NFSProc3Create),
			Where:    nfsclient.Diropargs3{FH: dirFH, Filename: name},
			How:      2,
			Verifier: 0x1122334455667788,
		})
		if err != nil {
			t.Fatalf("exclusive create %s: %v", name, err)
		}
		status, err := xdr.ReadUint32(res)
		if err != nil {
			t.Fatalf("exclusive create status: %v", err)
		}
		return status
	}
	if status := exclusive("exclusive.txt"); status != nfsclient.NFS3Ok {
		t.Fatalf("exclusive create new file: status = %d, want OK", status)
	}
	if _, _, err := env.target.Lookup("dir/exclusive.txt"); err != nil {
		t.Fatalf("lookup exclusive file: %v", err)
	}
	if status := exclusive("exclusive.txt"); status != nfsclient.NFS3ErrExist {
		t.Fatalf("exclusive create existing file: status = %d, want EXIST", status)
	}
}

// TestRemoveCovers assertion 8: REMOVE of a directory is ISDIR, RMDIR of a
// non-empty directory is NOTEMPTY, and an empty directory is removed.
func TestRemove(t *testing.T) {
	env := newTestEnv(t, false)

	if err := env.target.Remove("dir"); nfsStatus(err) != nfsclient.NFS3ErrIsDir {
		t.Fatalf("remove directory: status = %d, want ISDIR", nfsStatus(err))
	}
	if err := env.target.RmDir("dir"); nfsStatus(err) != nfsclient.NFS3ErrNotEmpty {
		t.Fatalf("rmdir non-empty: status = %d, want NOTEMPTY", nfsStatus(err))
	}
	if _, err := env.target.Mkdir("empty-dir", 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := env.target.RmDir("empty-dir"); err != nil {
		t.Fatalf("rmdir empty: %v", err)
	}
	if err := env.target.Remove("hello.txt"); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	if _, _, err := env.target.Lookup("hello.txt"); nfsStatus(err) != nfsclient.NFS3ErrNoEnt {
		t.Fatalf("removed file still resolves: %v", err)
	}
}

// TestRenameReplacesTarget covers assertion 9: rename over an existing target
// replaces it, as POSIX rename does.
func TestRenameReplacesTarget(t *testing.T) {
	env := newTestEnv(t, false)

	if _, err := env.target.Create("a.txt", 0o644); err != nil {
		t.Fatalf("create a.txt: %v", err)
	}
	if err := writeAll(env.target, "a.txt", []byte("from a")); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if _, err := env.target.Create("b.txt", 0o644); err != nil {
		t.Fatalf("create b.txt: %v", err)
	}
	if err := writeAll(env.target, "b.txt", []byte("from b")); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}

	if err := env.target.Rename("a.txt", "b.txt"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, _, err := env.target.Lookup("a.txt"); nfsStatus(err) != nfsclient.NFS3ErrNoEnt {
		t.Fatalf("source still resolves: %v", err)
	}
	got, err := readAll(env.target, "b.txt")
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "from a" {
		t.Fatalf("target content = %q, want the source's content", got)
	}
}

func writeAll(target *nfsclient.Target, path string, data []byte) error {
	file, err := target.OpenFile(path, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func readAll(target *nfsclient.Target, path string) ([]byte, error) {
	file, err := target.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := file.ReadAt(buf, int64(len(out)))
		out = append(out, buf[:n]...)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
	}
}

// TestCaseFoldLookupAndCreate pins the two halves of case folding. A lookup
// finds an existing entry under a different spelling, while a create may name
// a final component that does not exist yet and must not be folded.
func TestCaseFoldLookupAndCreate(t *testing.T) {
	base := newTestEnv(t, false)
	ctx := context.Background()
	server, err := Serve(ctx, Config{
		Provider:           fuseadapter.NewCoreProvider(base.volume, base.spool),
		SpoolDir:           base.spool,
		CaseFold:           true,
		UID:                1000,
		GID:                1000,
		HandleLimit:        1024,
		ConcurrentHandlers: 4,
	})
	if err != nil {
		t.Fatalf("serve case-fold: %v", err)
	}
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	client, err := nfsclient.DialServiceAtPort("127.0.0.1", server.Port())
	if err != nil {
		t.Fatalf("dial case-fold: %v", err)
	}
	mounter := &nfsclient.Mount{Client: client}
	target, err := mounter.Mount("/", rpc.AuthNull)
	if err != nil {
		t.Fatalf("mount case-fold: %v", err)
	}
	t.Cleanup(func() { _ = mounter.Unmount() })

	got, err := readAll(target, "HELLO.TXT")
	if err != nil {
		t.Fatalf("case-fold lookup: %v", err)
	}
	if string(got) != "hello world\n" {
		t.Fatalf("case-fold lookup content = %q", got)
	}
	if err := writeAll(target, "created.txt", []byte("created\n")); err != nil {
		t.Fatalf("case-fold create: %v", err)
	}
	got, err = readAll(target, "CREATED.TXT")
	if err != nil {
		t.Fatalf("read created file: %v", err)
	}
	if string(got) != "created\n" {
		t.Fatalf("created file content = %q", got)
	}
}

// TestSetattr covers assertion 10: size truncates, mode and times are stored
// and observable, and owner is refused with PERM.
func TestSetattr(t *testing.T) {
	env := newTestEnv(t, false)

	if err := env.target.Setattr("dir/nested.txt", nfsclient.Sattr3{
		Size: nfsclient.SetSize{SetIt: true, Size: 2},
	}); err != nil {
		t.Fatalf("setattr size: %v", err)
	}
	attr, err := env.target.Getattr("dir/nested.txt")
	if err != nil {
		t.Fatalf("getattr after truncate: %v", err)
	}
	if attr.Size() != 2 {
		t.Fatalf("size = %d, want 2", attr.Size())
	}

	if err := env.target.Setattr("dir/nested.txt", nfsclient.Sattr3{
		Mode: nfsclient.SetMode{SetIt: true, Mode: 0o600},
	}); err != nil {
		t.Fatalf("setattr mode: %v", err)
	}
	attr, err = env.target.Getattr("dir/nested.txt")
	if err != nil {
		t.Fatalf("getattr after chmod: %v", err)
	}
	if got := attr.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %o, want 600", got)
	}

	if err := env.target.Setattr("dir/nested.txt", nfsclient.Sattr3{
		UID: nfsclient.SetUID{SetIt: true, UID: 1234},
	}); nfsStatus(err) != nfsclient.NFS3ErrPerm {
		t.Fatalf("setattr owner: status = %d, want PERM", nfsStatus(err))
	}
	if err := env.target.Setattr("dir/nested.txt", nfsclient.Sattr3{
		Mtime: nfsclient.SetTime{SetIt: 2, Time: nfsclient.NFS3Time{Seconds: 1700000000}},
	}); err != nil {
		t.Fatalf("setattr mtime: %v", err)
	}
	attr, err = env.target.Getattr("dir/nested.txt")
	if err != nil {
		t.Fatalf("getattr after setattr mtime: %v", err)
	}
	if got := attr.Mtime.Seconds; got != 1700000000 {
		t.Fatalf("mtime = %d, want 1700000000", got)
	}

	// macOS follows CREATE EXCLUSIVE with mode plus timestamps; both parts
	// must land now that the overlay stores a real modification time.
	if err := env.target.Setattr("dir/nested.txt", nfsclient.Sattr3{
		Mode:  nfsclient.SetMode{SetIt: true, Mode: 0o640},
		Mtime: nfsclient.SetTime{SetIt: 2, Time: nfsclient.NFS3Time{Seconds: 1700000123}},
	}); err != nil {
		t.Fatalf("setattr mode+time: %v", err)
	}
	attr, err = env.target.Getattr("dir/nested.txt")
	if err != nil {
		t.Fatalf("getattr after combined setattr: %v", err)
	}
	if got := attr.Mode().Perm(); got != 0o640 {
		t.Fatalf("mode after combined setattr = %o, want 640", got)
	}
	if got := attr.Mtime.Seconds; got != 1700000123 {
		t.Fatalf("mtime after combined setattr = %d, want 1700000123", got)
	}
}

// TestExclusiveCreateCompatibility pins the wire rewrite that lets
// O_CREAT|O_EXCL tools such as git work despite go-nfs v0.1.0 refusing
// CREATE EXCLUSIVE.
func TestExclusiveCreateCompatibility(t *testing.T) {
	env := newTestEnv(t, false)
	dirFH := env.dirHandle(t, "dir")

	type createExclusiveArgs struct {
		rpc.Header
		Where nfsclient.Diropargs3
		How   uint32
		Verf  uint64
	}
	create := func(name string) uint32 {
		t.Helper()
		res, err := env.target.Call(&createExclusiveArgs{
			Header: header(8),
			Where:  nfsclient.Diropargs3{FH: dirFH, Filename: name},
			How:    2,
			Verf:   0x1122334455667788,
		})
		if err != nil {
			t.Fatalf("exclusive create %s: %v", name, err)
		}
		status, err := xdr.ReadUint32(res)
		if err != nil {
			t.Fatalf("read exclusive create status: %v", err)
		}
		return status
	}

	if status := create("exclusive.txt"); status != nfsclient.NFS3Ok {
		t.Fatalf("exclusive create new file: status = %d, want OK", status)
	}
	if _, _, err := env.target.Lookup("dir/exclusive.txt"); err != nil {
		t.Fatalf("lookup created file: %v", err)
	}
	if status := create("exclusive.txt"); status != nfsclient.NFS3ErrExist {
		t.Fatalf("exclusive create existing file: status = %d, want EXIST", status)
	}
	if status := create("nested.txt"); status != nfsclient.NFS3ErrExist {
		t.Fatalf("exclusive create snapshot file: status = %d, want EXIST", status)
	}
}

// TestRefusalReplyShape pins the LINK3resfail/MKNOD3resfail bodies so macOS
// decodes them as EACCES instead of "RPC struct is bad".
func TestRefusalReplyShape(t *testing.T) {
	env := newTestEnv(t, false)
	dirFH := env.dirHandle(t, "dir")

	linkRes, err := env.target.Call(&struct {
		rpc.Header
		Where nfsclient.Diropargs3
	}{
		Header: header(15),
		Where:  nfsclient.Diropargs3{FH: dirFH, Filename: "hardlink.txt"},
	})
	if err != nil {
		t.Fatalf("link call: %v", err)
	}
	if status, err := xdr.ReadUint32(linkRes); err != nil || status != nfsclient.NFS3ErrAcces {
		t.Fatalf("link status = %d, err = %v, want ACCES", status, err)
	}
	// LINK3resfail = status + post_op_attr file_attributes + wcc_data.
	for i := range 3 {
		word, err := xdr.ReadUint32(linkRes)
		if err != nil || word != 0 {
			t.Fatalf("LINK3resfail field %d = %d, err = %v, want 0", i, word, err)
		}
	}

	mknodRes, err := env.target.Call(&struct {
		rpc.Header
		Where nfsclient.Diropargs3
		Type  uint32
		Attr  nfsclient.Sattr3
	}{
		Header: header(11),
		Where:  nfsclient.Diropargs3{FH: dirFH, Filename: "fifo"},
		Type:   7,
	})
	if err != nil {
		t.Fatalf("mknod call: %v", err)
	}
	if status, err := xdr.ReadUint32(mknodRes); err != nil || status != nfsclient.NFS3ErrAcces {
		t.Fatalf("mknod status = %d, err = %v, want ACCES", status, err)
	}
	for i := range 2 {
		word, err := xdr.ReadUint32(mknodRes)
		if err != nil || word != 0 {
			t.Fatalf("MKNOD3resfail field %d = %d, err = %v, want 0", i, word, err)
		}
	}
}

// TestCommitIsAcceptedButNotDurable covers assertion 11. COMMIT answers OK;
// the help text is where the missing durability guarantee is stated.
func TestCommitIsAccepted(t *testing.T) {
	env := newTestEnv(t, false)

	file, err := env.target.OpenFile("commit.txt", 0o644)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := file.Write([]byte("data")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close/COMMIT: %v", err)
	}
	got, err := readAll(env.target, "commit.txt")
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "data" {
		t.Fatalf("content = %q, want data", got)
	}
}

// TestUnsupportedOperations covers assertion 12, with one correction: go-nfs
// answers ACCES (not NOTSUPP) for MKNOD and LINK when the Change value is not
// a UnixChange. The test pins the status a client actually receives.
func TestUnsupportedOperations(t *testing.T) {
	env := newTestEnv(t, false)
	dirFH := env.dirHandle(t, "dir")

	linkStatus := rawCall(t, env.target, &struct {
		rpc.Header
		Where  nfsclient.Diropargs3
		Attr   nfsclient.Sattr3
		Target []byte
	}{
		Header: header(15 /* LINK: the client library defines no constant */),
		Where:  nfsclient.Diropargs3{FH: dirFH, Filename: "hardlink.txt"},
		Target: []byte("nested.txt"),
	})
	if linkStatus != nfsclient.NFS3ErrAcces {
		t.Fatalf("link status = %d, want ACCES (upstream maps the missing UnixChange to it)", linkStatus)
	}

	mknodStatus := rawCall(t, env.target, &struct {
		rpc.Header
		Where nfsclient.Diropargs3
		Type  uint32
		Attr  nfsclient.Sattr3
	}{
		Header: header(11 /* MKNOD: the client library defines no constant */),
		Where:  nfsclient.Diropargs3{FH: dirFH, Filename: "fifo"},
		Type:   7, // NF3FIFO
	})
	if mknodStatus != nfsclient.NFS3ErrAcces {
		t.Fatalf("mknod status = %d, want ACCES", mknodStatus)
	}

	// The refusal comes from the type, not from a method that returns an
	// error: implementing UnixChange would register both procedures.
	change := newChange(context.Background(), wops.New(nil, wops.Config{}))
	if _, ok := any(change).(gonfs.UnixChange); ok {
		t.Fatal("Change implements UnixChange, which registers mknod and link")
	}
}

// TestSymlinkRoundTrip records that creating a symlink works, which is newer
// than the design document's "not supported" row: core learned Symlink.
func TestSymlinkRoundTrip(t *testing.T) {
	env := newTestEnv(t, false)

	if err := env.target.Symlink("hello.txt", "made-link"); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	file, err := env.target.Open("made-link")
	if err != nil {
		t.Fatalf("open link: %v", err)
	}
	target, err := file.Readlink()
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	_ = file.Close()
	if target != "hello.txt" {
		t.Fatalf("readlink = %q, want hello.txt", target)
	}
	attr, err := env.target.Getattr("made-link")
	if err != nil {
		t.Fatalf("getattr link: %v", err)
	}
	if attr.Type != 5 { // NF3LNK
		t.Fatalf("type = %d, want NF3LNK", attr.Type)
	}
}

// TestReadOnlyExport pins the read-only behavior: writes and metadata changes
// fail with ROFS, and nothing reaches the spool.
func TestReadOnlyExport(t *testing.T) {
	env := newTestEnv(t, true)

	if _, err := env.target.Create("nope.txt", 0o644); err == nil {
		t.Fatal("create on a read-only export succeeded")
	}
	file, err := env.target.Open("hello.txt")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := file.Write([]byte("x")); err == nil {
		t.Fatal("write on a read-only export succeeded")
	}
	_ = file.Close()

	if err := env.target.Setattr("hello.txt", nfsclient.Sattr3{
		Mode: nfsclient.SetMode{SetIt: true, Mode: 0o600},
	}); nfsStatus(err) != nfsclient.NFS3ErrROFS {
		t.Fatalf("chmod on read-only export: status = %d, want ROFS", nfsStatus(err))
	}
	if err := env.target.Setattr("hello.txt", nfsclient.Sattr3{
		Mtime: nfsclient.SetTime{SetIt: 2, Time: nfsclient.NFS3Time{Seconds: 1700000000}},
	}); nfsStatus(err) != nfsclient.NFS3ErrROFS {
		t.Fatalf("touch on read-only export: status = %d, want ROFS", nfsStatus(err))
	}
	if got := countSpoolFiles(t, env.spool); got != 0 {
		t.Fatalf("read-only export materialized %d files", got)
	}
}

// TestConcurrentWrites drives eight writers at different offsets of one file.
// The server opens the file per request, so no cursor is shared.
func TestConcurrentWrites(t *testing.T) {
	env := newTestEnv(t, false)

	const writers = 8
	const chunk = 4096
	if _, err := env.target.Create("concurrent.bin", 0o644); err != nil {
		t.Fatalf("create: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			data := bytes.Repeat([]byte{byte('a' + i)}, chunk)
			file, err := env.target.OpenFile("concurrent.bin", 0o644)
			if err != nil {
				errs <- err
				return
			}
			if _, err := file.Seek(int64(i*chunk), io.SeekStart); err != nil {
				_ = file.Close()
				errs <- err
				return
			}
			if _, err := file.Write(data); err != nil {
				_ = file.Close()
				errs <- err
				return
			}
			errs <- file.Close()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent write: %v", err)
		}
	}

	got, err := readAll(env.target, "concurrent.bin")
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(got) != writers*chunk {
		t.Fatalf("size = %d, want %d", len(got), writers*chunk)
	}
	for i := range writers {
		want := bytes.Repeat([]byte{byte('a' + i)}, chunk)
		if !bytes.Equal(got[i*chunk:(i+1)*chunk], want) {
			t.Fatalf("writer %d's range was overwritten", i)
		}
	}
}

// TestStatusMapping pins the table that the two transports share.
func TestStatusMapping(t *testing.T) {
	cases := []struct {
		err  error
		want gonfs.NFSStatus
	}{
		{fmt.Errorf("%w: x", vfs.ErrNotFound), gonfs.NFSStatusNoEnt},
		{fmt.Errorf("%w: x", vfs.ErrIsDir), gonfs.NFSStatusIsDir},
		{fmt.Errorf("%w: x", vfs.ErrNotDir), gonfs.NFSStatusNotDir},
		{fmt.Errorf("%w: x", vfs.ErrNotEmpty), gonfs.NFSStatusNotEmpty},
		{fmt.Errorf("%w: x", vfs.ErrReadOnly), gonfs.NFSStatusROFS},
		{fmt.Errorf("%w: x", vfs.ErrExists), gonfs.NFSStatusExist},
		{fmt.Errorf("%w: x", vfs.ErrUnsupported), gonfs.NFSStatusNotSupp},
		{fmt.Errorf("%w: x", vfs.ErrInvalid), gonfs.NFSStatusInval},
		{fmt.Errorf("%w: x", vfs.ErrPathEscapes), gonfs.NFSStatusPerm},
	}
	for _, tc := range cases {
		if got := statusFor(tc.err); got != tc.want {
			t.Errorf("statusFor(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

// TestInoTableFollowsRename checks the file id contract: a rename keeps the id
// and a replaced target loses it.
func TestInoTableFollowsRename(t *testing.T) {
	table := newInoTable()
	ino := table.ino("dir/file.txt")
	table.ino("dir/other.txt")
	table.rename("dir/file.txt", "dir/moved.txt")
	if got := table.ino("dir/moved.txt"); got != ino {
		t.Fatalf("after rename id = %d, want %d", got, ino)
	}
	table.rename("dir/other.txt", "dir/moved.txt")
	if got := table.ino("dir/moved.txt"); got == ino {
		t.Fatal("replacing a target kept the source id")
	}
}

// TestCapabilities pins what the server advertises.
func TestCapabilities(t *testing.T) {
	sem := wops.New(nil, wops.Config{})
	writable := newFileSystem(context.Background(), sem, 0, 0)
	if got := writable.Capabilities(); got&billy.WriteCapability == 0 {
		t.Fatalf("writable capabilities = %b, want Write", got)
	}
	sem = wops.New(nil, wops.Config{ReadOnly: true})
	readonly := newFileSystem(context.Background(), sem, 0, 0)
	if got := readonly.Capabilities(); got&billy.WriteCapability != 0 {
		t.Fatalf("read-only capabilities = %b, want no Write", got)
	}
}

// TestServeRefusesUnknownMountPath pins the export boundary.
func TestServeRefusesUnknownMountPath(t *testing.T) {
	env := newTestEnv(t, false)
	if _, err := env.mounter.Mount("/somewhere", rpc.AuthNull); err == nil {
		t.Fatal("mounting a path other than / succeeded")
	}
}
