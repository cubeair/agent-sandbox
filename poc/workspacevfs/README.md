# Workspace VFS PoC

A user space virtual file system over workspace snapshots: an immutable
content-addressed store, on-demand chunk reads, a bounded cache, a copy-on-write
overlay, and an access policy that learns what to prefetch. No FUSE, no kernel
mount, no cluster.

The design and the measured results are in
[`docs/poc-workspace-vfs.md`](../../docs/poc-workspace-vfs.md).

## Packages

| package | responsibility |
| --- | --- |
| [`format`](format) | snapshot header, tree and file objects, chunk layout, canonical encoding, validation |
| [`store`](store) | local content-addressed store, in-memory store for tests, two-level bounded cache, snapshot headers |
| [`vfs`](vfs) | tree, path resolution, on-demand reads, overlay writes, `Build`, `Diff`, `Restore`, `Verify` |
| [`access`](access) | journals, learned model, prefetch policy, metrics |
| [`bench`](bench) | workloads W1/W2, traces T1/T2/T3, A/B/C runner and report |

## Quick start

```console
$ go build -o bin/sandbox-workspace-vfs ./cmd/sandbox-workspace-vfs

# Write a snapshot of a directory.
$ bin/sandbox-workspace-vfs snapshot --source ./my-workspace --store /tmp/store
snapshot 3f2a...
  files=812 dirs=44 symlinks=2 bytes=17301504
  chunks=310 chunkBytes=17301504
  newObjects=1180 newBytes=17408000 reusedObjects=0 metaBytes=106496 duration=41ms

# Inspect without restoring.
$ bin/sandbox-workspace-vfs stat --store /tmp/store --snapshot 3f2a... --path README.md
$ bin/sandbox-workspace-vfs ls   --store /tmp/store --snapshot 3f2a... --path src
$ bin/sandbox-workspace-vfs cat  --store /tmp/store --snapshot 3f2a... --path big.bin \
      --offset 1048576 --length 4096 --stats
read: bytes=4096 fetched=1048576 blocks=[1] cache_hit=false

# Check every object, then materialize.
$ bin/sandbox-workspace-vfs verify  --store /tmp/store --snapshot 3f2a...
$ bin/sandbox-workspace-vfs restore --store /tmp/store --snapshot 3f2a... --target /tmp/out

# Compare two snapshots.
$ bin/sandbox-workspace-vfs diff --store /tmp/store --base 3f2a... --next 9c11...

# Run one trace through the VFS with a policy.
$ bin/sandbox-workspace-vfs session --store /tmp/store --snapshot 3f2a... \
      --trace trace.jsonl --mode auto --cache /tmp/cache --state /tmp/state
```

`help` lists the commands, and every command has `--help`. `--path` defaults to
the workspace root, so `ls --store ... --snapshot ...` lists the top level.
Locations come from flags or from `WS_VFS_STORE`, `WS_VFS_CACHE`, `WS_VFS_STATE`,
and `WS_VFS_WORK`; nothing is hard coded.

## Benchmark

```console
$ bin/sandbox-workspace-vfs bench --work /tmp/wsvfs --workload all --trace all --repeats 3
```

`bench` generates the workloads, builds one snapshot per workload, generates the
traces, runs A (full restore), B (on demand), and C (adaptive) with alternating
order, and writes `results.json`, `sessions.csv`, and `report.md` under
`<work>/<workload>/reports/`. The summary tables are also printed to stdout.

`--auto` adds an opt-in fourth arm that chooses between a bounded warm (A) and
on demand (B) for every session. It is off by default, so an existing report is
unchanged. It decides from the manifest byte, file, and directory counts, the
share already cached, and an EWMA of the share each session reads; paths and
trace contents never enter the decision. An unknown ratio starts on demand, a
manifest above 64 MiB is never warmed, and a cached share of 0.8 or more skips
the warm. A warm is capped by the cache quota and an 8 s deadline, skips chunks
already cached, and falls back to on-demand reads without failing the session.
The decision, its reason, and its inputs are printed to stderr and recorded in
`sessions.csv`.

`--bundle` loads directory tree objects in batches of at most 512 KiB and 256
objects when a VFS opens. It fetches metadata only, and turning it off keeps the
original recursive loader. `session --bundle` does the same for one trace.

Unit benchmarks and profiles:

```console
$ go test ./poc/workspacevfs/vfs/ -bench 'BenchmarkReadAt|BenchmarkCacheGetWarm' -benchmem
$ go test -c -o /tmp/vfs.test ./poc/workspacevfs/vfs/
$ /tmp/vfs.test -test.bench . -test.benchtime=2s -test.cpuprofile /tmp/cpu.pprof
$ go tool pprof -top /tmp/vfs.test /tmp/cpu.pprof
```

## Guarantees and limits

- Objects are verified by digest on every fetch; a mismatch is an error, never a
  short read. A missing chunk is `vfs.ErrChunkMissing`; a corrupt one is
  `vfs.ErrChunkCorrupt`.
- Paths never leave the virtual root. Absolute symlink targets, targets that
  climb above the root, and loops are rejected. `Restore` writes through
  `os.Root`, so a hostile snapshot cannot escape the target directory.
- A directory whose entries differ only by case is refused on restore, because
  the default macOS volume is case-insensitive.
- Writes hydrate the whole file into the spool first. That is the write
  amplification this version accepts; see the design document. A created or
  truncated file gets an empty spool file immediately, so a snapshot never
  depends on a write having happened.
- `Handle.ReadAt` follows `io.ReaderAt`: a read that reaches the end of the file
  returns the bytes it found with `io.EOF`, and `io.Copy` and `io.ReadFull`
  behave as they do on an `os.File`.
- Spool file names carry a per-volume prefix. Two volumes can share a
  `SpoolDir` without reading each other's writes, and the FS never deletes files
  from a directory the caller supplied.
- No hard links, sparse files, xattrs, ACLs, ownership, `mmap`, or platform
  advisory locks. The access state directory serializes writers with an
  exclusive-create lock file and a stale timeout, which behaves the same on
  Linux and macOS. `O_APPEND` is not atomic across writers.
- The store is trusted: it must not serve bytes under the wrong digest, and the
  cache directory and state directory are assumed to belong to one user.

## Testing

```console
$ go test ./poc/... -count=1
$ go vet ./poc/... ./cmd/sandbox-workspace-vfs/
$ go tool -modfile dev/tools/go.mod golangci-lint run \
      --config=dev/tools/.golangci.yaml ./poc/... ./cmd/sandbox-workspace-vfs/
```

The tests cover the format (determinism, boundary sizes, unknown versions,
unknown fields), the store (quota, eviction, retention, singleflight, corrupt
and missing objects), the VFS (only needed chunks fetched, range reads, seek,
overlay operations, snapshot/diff/restore round trips, meta-only stat and list,
restart reuse, concurrent reads, path escapes, symlink loops, case collisions,
hostile restore targets), and the access package (journal truncation, fold
decay, affinity evidence, plan budgets, corrupt models, prefetch failures,
cross-session reuse).

Only the standard library is used, so the packages build for
`GOOS=darwin GOARCH=arm64` and `amd64` without cgo.
