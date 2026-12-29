# workspace VFS: OS mount adapter

This module mounts a workspace snapshot so ordinary processes see the whole tree
through normal system calls while only the bytes they touch are materialized.
It sits on top of `poc/workspacevfs/vfs` and changes nothing in the root module.

```text
fuseadapter/            platform-independent: ops, node, file, inode, attr, errno
  ops/                  shared path, error, attribute, and statfs rules
  nfs/                  NFSv3 transport over loopback, for macOS
  transport_linux.go    go-fuse v2.12.1 over /dev/fuse
  transport_darwin.go   FUSE is not available; use the nfs package
  transport_other.go    no transport
  cmd/ws-vfs-nfs/       serves one snapshot over NFS and prints the mount command
  cmd/ws-vfs-fuse/      mounts a snapshot over Linux FUSE and runs a workload inside it
```

## Status

| Platform | State |
| --- | --- |
| Linux | FUSE transport implemented and exercised with a real mount inside a user namespace. It needs `/dev/fuse` plus mount privileges, so it still does not run in an unprivileged container or CI. |
| macOS | NFSv3 loopback transport implemented; a real macOS mount passed `nfs/MACOS-CHECKLIST.md` on 2026-12-21 (see `nfs/MACOS-REPORT.md`). The FUSE transport still returns `ErrUnsupported`. |
| Other | Builds; mounting is unsupported. |

Unit tests run the node, file, and ops layers against a mock provider and need
neither `/dev/fuse` nor privileges. The NFS tests start a server on a loopback
port and speak the protocol with `go-nfs-client`, so they also need no root and
no kernel mount. The integration test mounts a real snapshot
and checks it with system calls; it was last run in this repository's sandbox,
inside `unshare -Urm`, where there is no `fusermount` and the adapter mounts
`/dev/fuse` directly. The script runs the test twice: once with `DirectMount`,
and once through the helper path, where the missing helper makes the adapter
fall back. It has **not** been run on an ordinary host mount, with a working
`fusermount`, or with multiple users, and it says nothing about macOS.

## NFS transport

`nfs/` serves the same `ops` layer over NFSv3 on `127.0.0.1`, one listener for
both the mount and NFS programs. It exists because macOS refuses FUSE without a
kernel extension. Read `nfs/mountcmd.go` for the generated mount command and the
reason for every option; the one behavior to know before trusting it is that
COMMIT is a no-op, so a successful `fsync` on the client does not mean the data
is durable.

`cmd/ws-vfs-nfs` runs it:

```console
cd poc/workspacevfs/fuseadapter
CGO_ENABLED=0 go run ./cmd/ws-vfs-nfs --store /path/to/store --snapshot <id>
```

It prints the port and the exact `mount` command for macOS and for a privileged
Linux host.

`cmd/ws-vfs-fuse` is the sandbox-side Linux runtime used by the k3d integration
proof. It mounts a snapshot at `--mountpoint`, optionally runs a command inside
that mount, unmounts on exit, and with `--snapshot-on-exit` saves the overlay as
a new snapshot and writes its ID to `--snapshot-id-file`:

```console
CGO_ENABLED=0 go build -o ws-vfs-fuse ./cmd/ws-vfs-fuse
./ws-vfs-fuse --store /path/to/store --snapshot <id> --spool /tmp/spool \
  --mountpoint /workspace --direct-mount --snapshot-on-exit \
  --snapshot-id-file /tmp/new-snapshot.id -- /bin/sh -c 'ls /workspace'
```

## Build and test

This is a nested module, so the root `go build ./...` does not compile it.

```console
cd poc/workspacevfs/fuseadapter
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build ./...
go tool -modfile=../../../dev/tools/go.mod golangci-lint run \
  --config=../../../dev/tools/.golangci.yaml ./...
```

The integration test needs a fuse device and a user namespace, and mounts only
inside that namespace:

```console
# creates /dev/fuse (needs sudo) and runs the test under unshare -Urm
./testdata/mount-integration.sh
```

It is compiled with the `wsvfsfuse` build tag, so plain `go test ./...` and the
darwin builds never include it.

## Semantics the adapter pins down

- **No cursor.** Every read and write uses `ReadAt`/`WriteAt` with the offset the
  kernel sent. `Seek` is never called: FUSE handles are shared between kernel
  threads, and a cursor would race.
- **`io.EOF` is not a failure.** A short read that returned bytes succeeds. A
  read at or past the end returns no data and no error to the caller.
- **`O_APPEND` is resolved here.** Core is never given `O_APPEND`; the adapter
  writes at the current size under one lock for the whole mount. Every client of
  the mount, including separate processes, goes through the same FUSE daemon, so
  appends are atomic across all of them. Separate mounts are not coordinated.
- **`mmap` and `exec` are refused, not emulated.** Writable opens and files at or
  above `DirectIOThreshold` (default 1 MiB) get `FOPEN_DIRECT_IO`, which makes
  `mmap` fail with `ENODEV` instead of reading a partially materialized file.
  `ForceDirectIO` applies that to every open. To execute a file, materialize it
  first (`vfs.Restore` or the CLI).
- **Lookups do not follow symlinks.** The adapter asks core for `Lstat`, so a
  symlink is reported as a symlink and `readlink` works. The kernel resolves the
  target itself, exactly as it does on a local filesystem.
- **A missing `SpoolDir` makes `statfs` fail.** With no spool there is no
  writable filesystem to report, so `statfs` returns `ENOSYS`. It never falls
  back to the mountpoint, which would ask this same mount for its own
  statistics.
- **`statfs` reports the spool filesystem.** `f_bavail` and `f_bfree` come from
  the filesystem holding `SpoolDir`, because that is what bounds writes. The
  snapshot's logical size is added to `f_blocks` only. Reporting the snapshot as
  free space would let an agent fill the disk.
- **Inode numbers are stable within one mount.** Rename keeps them, unlink drops
  them, and a new file at a reused path gets a new number. Nothing is persisted,
  so numbers change across mounts.
- **Attributes report the mounting user.** A snapshot stores permission bits but
  no owner, so every entry reports `UID`/`GID` from the config. `chmod` is
  stored and survives a snapshot; `truncate` and `ftruncate` resize the file in
  the spool, filling a grown tail with zeros; `utimes` updates the single
  recorded modification time and persists in snapshots (`atime` shares it);
  `chown` returns `ENOTSUP`. A truncate request carries kernel bookkeeping bits such as
  `FATTR_FH`; only real attribute changes are checked against what the adapter
  supports.
- **Unsupported operations fail.** `mknod`, `link`, xattrs, ACLs, locks, and
  `fallocate` return `ENOTSUP`. `copy_file_range` is not implemented
  either, but the kernel never asks the adapter: on Linux 6.18 it copies the
  bytes with its own read/write fallback and the call succeeds. The integration
  test checks the result byte for byte rather than assuming an error.
- **Read-only mounts enforce themselves.** `ReadOnly` adds the `ro` option to the
  kernel mount and makes every mutating operation return `EROFS`, so a caller
  cannot write even if the kernel option were ignored.
- **No passthrough.** `PassthroughFd` always declines: handing the host
  descriptor to the kernel would bypass on-demand reads and the access journal.

## Two views of one workspace

The mount shows the full virtual tree; `SpoolDir` holds only the files that were
written or hydrated. The single source of truth is still core, so the two never
need to be synchronized. Do not write to a `Restore` output directory and a
mount of the same snapshot at the same time: those are two independent views and
core assumes a single writer.

## Known limits

- A file that is unlinked while open can still be read, written, and `fstat`ed
  through its handle. The adapter records attributes against the inode the handle
  belongs to, and answers `getattr` from the open handle when the kernel sends
  one, so a write is visible as soon as the kernel asks again. The kernel caches
  attributes for `AttrTimeout` (one second by default), so `fstat` can report the
  pre-write size for up to that long; the bytes are already readable through the
  handle. A handle whose path was unlinked never allocates a second inode number.
- Write amplification: the first write to a file hydrates the whole file into the
  spool. This is core's current behavior, amplified by the mount.
- No snapshot switching: `Reload` returns `ErrUnsupported`. Swapping a snapshot
  has to invalidate every cached attribute and entry.
- Mounting inside a user namespace needs a fuse device that the mapped root can
  open (`mknod /dev/fuse c 10 229`, mode 666). Without `CAP_SYS_ADMIN` in that
  namespace, or without the device, mounting fails and says why.
- The inode table keeps one entry per path that was ever looked up or listed in
  a mount. It shrinks on unlink and rename but not on release, so a long-lived
  mount that walks millions of distinct paths keeps that many entries. A
  generation counter is the fix if this ever matters.
- Lookups are case-sensitive, like the snapshot format. Folding names for a
  case-insensitive macOS volume belongs to the darwin transport, which is not
  written yet.
- A crashed process can leave a stale mount. Use `fusermount3 -uz <mountpoint>`
  or `umount -f`.
