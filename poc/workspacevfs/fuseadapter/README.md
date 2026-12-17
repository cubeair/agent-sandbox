# workspace VFS: OS mount adapter

This module mounts a workspace snapshot so ordinary processes see the whole tree
through normal system calls while only the bytes they touch are materialized.
It sits on top of `poc/workspacevfs/vfs` and changes nothing in the root module.

```text
fuseadapter/            platform-independent: ops, node, file, inode, attr, errno
  transport_linux.go    go-fuse v2.12.1 over /dev/fuse
  transport_darwin.go   placeholder: macOS transport not chosen yet
  transport_other.go    no transport
```

## Status

| Platform | State |
| --- | --- |
| Linux | FUSE transport implemented. It needs `/dev/fuse` plus mount privileges, so it does not run in an unprivileged container or CI. |
| macOS | Builds without cgo. Mounting returns `ErrUnsupported` until the transport is chosen (NFS loopback or macFUSE). |
| Other | Builds; mounting is unsupported. |

**No mount has been exercised in this repository's test environment.** There is
no `/dev/fuse` and no mount privilege in the sandbox, so every test runs the
node, file, and ops layers directly against a mock provider. Treat "Linux
support" as "compiles and passes unit tests", not as "verified on a real mount".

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

## Semantics the adapter pins down

- **No cursor.** Every read and write uses `ReadAt`/`WriteAt` with the offset the
  kernel sent. `Seek` is never called: FUSE handles are shared between kernel
  threads, and a cursor would race.
- **`io.EOF` is not a failure.** A short read that returned bytes succeeds. A
  read at or past the end returns no data and no error to the caller.
- **`O_APPEND` is resolved here.** Core is never given `O_APPEND`; the adapter
  writes at the current size under a per-handle lock. That is atomic within the
  process, not across processes.
- **`mmap` and `exec` are refused, not emulated.** Writable opens and files at or
  above `DirectIOThreshold` (default 1 MiB) get `FOPEN_DIRECT_IO`, which makes
  `mmap` fail with `ENODEV` instead of reading a partially materialized file.
  `ForceDirectIO` applies that to every open. To execute a file, materialize it
  first (`vfs.Restore` or the CLI).
- **`statfs` reports the spool filesystem.** `f_bavail` and `f_bfree` come from
  the filesystem holding `SpoolDir`, because that is what bounds writes. The
  snapshot's logical size is added to `f_blocks` only. Reporting the snapshot as
  free space would let an agent fill the disk.
- **Inode numbers are stable within one mount.** Rename keeps them, unlink drops
  them, and a new file at a reused path gets a new number. Nothing is persisted,
  so numbers change across mounts.
- **Attributes report the mounting user.** A snapshot stores permission bits but
  no owner, so every entry reports `UID`/`GID` from the config. `chmod`, `chown`,
  and `utimes` return `ENOTSUP`; only `truncate` is honored.
- **Unsupported operations fail.** `symlink`, `mknod`, `link`, xattrs, ACLs, and
  locks return `ENOTSUP`; `copy_file_range` and `fallocate` are not registered,
  so the kernel returns `ENOSYS`. Nothing pretends to succeed.
- **No passthrough.** `PassthroughFd` always declines: handing the host
  descriptor to the kernel would bypass on-demand reads and the access journal.

## Two views of one workspace

The mount shows the full virtual tree; `SpoolDir` holds only the files that were
written or hydrated. The single source of truth is still core, so the two never
need to be synchronized. Do not write to a `Restore` output directory and a
mount of the same snapshot at the same time: those are two independent views and
core assumes a single writer.

## Known limits

- A file that is unlinked while open can be read and `fstat`ed through its
  handle, but `getattr` on the orphaned inode returns `ENOENT`.
- Write amplification: the first write to a file hydrates the whole file into the
  spool. This is core's current behavior, amplified by the mount.
- No snapshot switching: `Reload` returns `ErrUnsupported`. Swapping a snapshot
  has to invalidate every cached attribute and entry.
- Lookups are case-sensitive, like the snapshot format. Folding names for a
  case-insensitive macOS volume belongs to the darwin transport, which is not
  written yet.
- A crashed process can leave a stale mount. Use `fusermount3 -uz <mountpoint>`
  or `umount -f`.
