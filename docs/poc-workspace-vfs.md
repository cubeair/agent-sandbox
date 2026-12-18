# Workspace VFS: snapshot format, on-demand reads, and adaptive prefetch

Status: proof of concept on branch `poc/workspace-vfs-20261217`, built on commit
`92f7e358`. Nothing in this document changes a production package; the code
lives in `poc/workspacevfs/` and `cmd/sandbox-workspace-vfs/`.

## 1. What it is

`poc/workspacevfs` serves a workspace snapshot as a virtual file tree without
restoring it: metadata is read at open, file content is fetched chunk by chunk
when a read asks for it, and writes go to a local overlay that can be written
back as a new snapshot. `poc/workspacevfs/access` records how a session reads
and turns those records into a bounded prefetch plan for later sessions.

The tool is user space only. It does not mount anything, does not talk to a
Kubernetes API server, and does not require FUSE. A FUSE adapter can be built on
the same `vfs` API later; section 8 describes what that adapter must add.

Three comparison points are implemented and measured by
`cmd/sandbox-workspace-vfs bench`:

| variant | what it does |
| --- | --- |
| A | restores the whole snapshot, then reads a real directory |
| B | serves the snapshot through the VFS with no access policy |
| C | serves the snapshot through the VFS with the learned prefetch model |

## 2. Package layout

```
poc/workspacevfs/
  format/   snapshot objects: snapshot header, tree, file object, chunks, layout
  store/    content-addressed store, bounded two-level cache, snapshot headers
  vfs/      virtual tree, on-demand reads, overlay writes, snapshot/diff/restore
  access/   journals, learned model, prefetch policy, metrics
  bench/    workloads W1/W2, traces T1/T2/T3, A/B/C runner, report
cmd/sandbox-workspace-vfs/   CLI: snapshot, verify, stat, ls, cat, restore,
                             diff, session, bench
```

Dependencies point downward only: `vfs` uses `format` and `store`; `access`
uses `vfs` only for the event type and the `Core` interface; `bench` uses
everything; the CLI uses `bench` and `vfs`. `vfs` and `store` never import
`access`, so the read path cannot depend on the policy.

Only the Go standard library is used. Nothing outside `poc/`, `cmd/`, and
`docs/` changed; `go.mod`, `Makefile`, `controllers/`, and `internal/` are
untouched.

## 3. Snapshot format

Everything is content addressed by the lowercase hex SHA-256 of its canonical
encoding. Encoding is `encoding/json` over structs with a fixed field order and
no maps, so packing the same tree twice produces byte-identical objects and the
same snapshot ID.

### 3.1 Objects

```
snapshots/<snapshot-id>/snapshot.json   header (see 3.2); the ID is the hash of
                                        this file's contents
snapshots/<snapshot-id>/meta.json       mutable build metadata; not part of the
                                        identity
objects/<xx>/<sha256>                   tree objects, file objects, and chunks
```

A tree object lists one directory:

```json
{"format":"wsvfs-tree/1","entries":[
  {"name":"a.txt","type":"file","mode":420,"size":15,"mtimeNs":1700000000000000000,
   "digest":"<sha256 of the file object>"},
  {"name":"dir","type":"dir","mode":493,"mtimeNs":...,"digest":"<sha256 of the tree>"},
  {"name":"link","type":"symlink","mode":0,"mtimeNs":...,"target":"a.txt"}
]}
```

Entries are sorted by name, names are validated as single path elements
(no `/`, no `\`, no NUL, not `.` or `..`), and the mode is limited to permission
bits. A tree with an unknown type, an unsorted or duplicate entry, or a file
entry without a digest is rejected.

A file object lists the chunks of one file:

```json
{"format":"wsvfs-file/1","size":200,"chunks":[
  {"h":"<sha256>","n":200}
]}
```

The file object carries no mode or mtime, so two files with the same bytes share
one object even when their permissions differ.

The snapshot header:

```json
{"format":"wsvfs-snapshot/1","chunkSize":1048576,"smallFileMax":65536,
 "compression":"none","root":"<tree digest>",
 "stats":{"files":2,"dirs":3,"symlinks":1,"bytes":1048591,"chunks":2,
          "chunkBytes":1048591}}
```

`stats.chunks` and `stats.chunkBytes` count unique chunks referenced by the
snapshot, so verify can recompute them from the objects.

### 3.2 Chunking

A file of at most `smallFileMax` (default 64 KiB) is one chunk. A larger file is
sliced at fixed `chunkSize` offsets (default 1 MiB), with a short final chunk.
Fixed offsets make a range read a division; they also mean an in-place edit of
one region only rewrites the chunks it touches (after hydration, see 4.4).

The layout is recorded in the header. Two snapshots with different layouts have
different IDs even when the trees are equal. `compression` is `none`: random
access needs offsets that do not depend on earlier bytes, so a compressed chunk
would have to be decompressed whole anyway. A header with any other value is
rejected with `format.ErrUnsupportedFormat`.

### 3.3 Determinism

Given the same directory, layout, mtime policy, and exclude list, `Build`
produces the same snapshot ID. Tests assert this by building twice and checking
that the second build writes zero new objects. `--ignore-mtime` stores a zero
mtime so two trees with equal content but different timestamps compare equal.

### 3.4 Validation and refusal

Decoding uses `json.Decoder` with `DisallowUnknownFields`, a 64 MiB object
limit, and a check that no second JSON value follows the first. A snapshot
directory whose header hashes to a different ID (a copy or a hand edit) is
refused. A missing or corrupt tree, file object, or chunk is an explicit error,
never a short read:

| condition | error |
| --- | --- |
| unknown format version or unknown field | `format.ErrUnsupportedFormat` / decode error |
| bad digest, unsorted tree, inconsistent chunk list | `format.ErrCorrupt` |
| tree entry with `/` or `..` in its name | `format.ErrInvalidPath` |
| missing chunk | `vfs.ErrChunkMissing` (exit 4) |
| chunk whose bytes do not match its digest | `vfs.ErrChunkCorrupt` (exit 4) |
| metadata object missing or invalid | `vfs.ErrCorruptManifest` (exit 3) |

Chunks are verified on every path that can introduce bytes from outside the
process: source fetches are always hashed, and cache-drive reads are hashed
unless `VerifyDiskRead` is turned off. A failed check discards the cached copy
and retries the source once.

### 3.5 What the format does not store

- The root directory's own mode and mtime.
- Hard links (they become independent files).
- Sockets, devices, and FIFOs; `Build` refuses them.
- Extended attributes, ACLs, and ownership.
- Sparse files; content is stored as bytes.

These are deliberate: a sandbox workspace is files, directories, and symlinks.
Anything else needs a format version.

## 4. VFS

### 4.1 API

```go
fs, err := vfs.Open(ctx, vfs.Options{
    Snapshots: snapshots,  // store.SnapshotStore
    Objects:   cache,      // *store.Cache
    Writes:    local,      // store.Store for Snapshot; nil on a read-only volume
    ID:        snapshotID,
    SpoolDir:  spool,      // where written files live
    ReadOnly:  false,
    Observer:  session,    // access.Session implements vfs.Observer
})

fs.Stat(ctx, path)                 (Attr, error)
fs.ReadDir(ctx, path)              ([]DirEntry, error)
fs.Open(ctx, path, os.O_*, perm)   (*Handle, error)
fs.Mkdir(ctx, path, mode)          error
fs.Remove(ctx, path)               error
fs.Rename(ctx, from, to)           error
fs.Truncate(ctx, path, size)       error
fs.Lookup(path)                    (size, digest, ok)   // no IO
fs.Prefetch(ctx, path)             error
fs.PrefetchBlocks(ctx, path, blks) error
fs.SetRetention(path, grade)       error
fs.Snapshot(ctx)                   (SnapshotResult, error)
fs.Close()                         error

vfs.Build(ctx, snapshots, objects, dir, opts)   // snapshot a real directory
vfs.Restore(ctx, snapshots, cache, id, opts)    // materialize
vfs.Diff(ctx, snapshots, cache, base, next)     // compare
vfs.Verify(ctx, snapshots, cache, id)           // read and check everything
```

`Handle` implements `io.Reader`, `io.ReaderAt`, `io.Writer`, `io.WriterAt`,
`io.Seeker`, plus `Stat`, `Truncate`, `Sync`, and `Close`.

### 4.2 Open loads metadata, not content

`Open` reads every tree object (a few hundred for the measured workloads) and no
file content. File objects are loaded on the first read of a file. `Stat` and
`ReadDir` therefore never fetch content; a test asserts that the store sees zero
additional reads for metadata operations after open.

This is an explicit choice: an eager metadata index makes `Stat` and `ReadDir`
predictable and keeps path resolution simple, at the cost of an open that is
proportional to the number of directories. A lazy tree would trade that for
per-directory latency and more complex locking. The benchmark reports open as
part of the first-read latency.

### 4.3 Range reads fetch only what they cover

`ReadAt` maps the range to chunk indices with `format.Layout.ChunkRange`, fetches
those chunks through the cache, verifies each length against the chunk list, and
copies the covered bytes. A 64 KiB read inside a 1 MiB chunk fetches that one
chunk. A read past the end returns the bytes that exist; a failed fetch is an
error, never a short read.

The cache is a two-level LRU:

- L1 is in-process and bounded by `MemoryBytes`. A copy handed to a reader is
  immutable and stays valid after eviction because eviction only drops the map
  reference.
- L2 is a persistent directory bounded by `DiskBytes`, shared by every process
  that points at it. Its object files are the same content-addressed files a
  store holds; sizes are recomputed by scanning at open, so a deleted file is
  noticed rather than counted twice.
- Concurrent fetches of one digest are collapsed into one with a per-digest
  singleflight. A waiter reports `fetched=false`; only the goroutine that read
  the source counts the bytes.
- A missing object is retried three times with a growing pause; a corrupt one is
  retried once.

### 4.4 Writes: copy-on-write overlay

Chunks are immutable, so a write to a snapshot file hydrates the whole file into
the spool and then writes there. New files, `O_TRUNC`, and `mkdir` never hydrate.
`rename` and `remove` only change the tree.

Overlay operations: `Open` with `O_CREATE`, `O_EXCL`, `O_TRUNC`, `O_APPEND`;
`Mkdir`; `Remove` (files, symlinks, empty directories); `Rename` (replace
semantics, refusing to move a directory into itself); `Truncate` (grow fills
with zeros); `Write` and `WriteAt`.

An open handle survives `rename` and `remove`: it points at the node, not at the
path. Handles serialize their own operations, so two goroutines on one handle
see a consistent offset.

`Snapshot` walks the live tree and writes only what changed: unchanged files
reuse their file object, written files are chunked from the spool, and one tree
object per directory on a changed path is rewritten. A test edits one byte of
one of ten files and asserts at most four new objects.

The cost is write amplification: the first write to a file of size *S* copies *S*
bytes into the spool. Per-block copy-on-write is the obvious next step and is
listed in section 10.

### 4.5 Not implemented

These return an explicit error rather than pretending:

- `O_SYNC`/`O_DSYNC`, `mmap`, `ioctl`, `fallocate`, `xattr`, `chmod`/`chown`,
  `utimes`, `link`, `readlink` as a system call (the API reports link targets
  through `Attr`), `fsync` of a directory.
- Hard links, sparse files, file locking.
- Opening a directory as a file, and executing a file.
- `O_APPEND` is not atomic across writers.
- Concurrent writes to one file from several processes: the last writer wins in
  its own spool; there is no cross-process merge.
- `Snapshot` during concurrent writes captures whatever bytes were there, the
  same non-guarantee a `tar` run gives.

## 5. Access recording and adaptive policy

### 5.1 What is recorded

Every VFS operation is an event: `stat`, `list`, `open`, `read`, `readat`,
`write`, `create`, `mkdir`, `truncate`, `rename`, `remove`, `snapshot`. A read
event carries the path, offset, length, bytes fetched from the store, the chunk
indices fetched, whether it was served from cache, its duration, and its error.

The journal is JSONL, one record per line, with the schema in
`access.Record` (`v`, `session_id`, `workspace_id`, `snapshot_id`, `seq`,
`ts_unix_nano`, `op`, `path`, `offset`, `len`, `bytes_fetched`, `blocks`,
`cache_hit`, `duration_us`, `err`). Writes are asynchronous: `Observe` copies the
event into a bounded queue and drops it when full, so recording can never stall a
read. A dropped record increments `records_dropped`.

State lives outside the workspace:

```
<state>/ws-<sha256(workspace)[:16]>/
  journals/journal-<session>.jsonl
  snap-<sha256(snapshot)[:16]>/model.json
  ws-model.json
  metrics/<session>.json
  .lock
```

Every path element is derived from a hash, so a workspace name cannot inject a
path. A state directory that cannot be created degrades the session to
"record nothing, policy off" instead of failing it.

### 5.2 The model

A model is written by folding journals:

- `freq[p] = decay * freq[p] + 1` for every session that read `p`, with
  `decay = 0.7`. Frequency counts sessions, not reads, so one noisy session
  cannot dominate.
- `score = freq * recency`, where `recency` is 1.0 for an entry seen in the
  previous session and 0.8 for older ones. Entries below `freq 0.3` or older
  than three sessions are dropped.
- `hot_blocks[p]` keeps the 64 most frequently read chunk indices, so a large
  file can be prefetched partially.
- Affinity counts consecutive first reads within a session
  (`A then B`). An edge needs two occurrences before it is used, and each source
  keeps at most four targets. A single occurrence is kept for one session and
  then dropped. This differs from the design note, which prunes every edge with
  one occurrence: that rule can never observe two, because pruning happens at
  the end of every fold.
- Models are capped (512 hot entries, 2048 edges), snapshot models are pruned to
  eight per workspace and 14 days, and the five most recent journals are kept.

Each entry stores the size and content hash it was learned with. The policy
checks both against the live snapshot before prefetching, so a changed file is
skipped instead of prefetched from a stale prediction.

### 5.3 The policy

- **Plan, session start.** Candidates are `hot` entries with `score >= 1.5`.
  Small files (≤ 1 MiB) are prefetched whole; larger ones prefetch their hot
  blocks. The budget is `min(--budget, 10% of the snapshot)`, at most 256 files.
  The plan is executed by two workers, so a prefetch never competes with the
  foreground read for every core.
- **Affinity, first read.** After the first read of a path, edges from it with
  `prob >= 0.6` and at least three sessions of evidence prefetch up to two
  successors, bounded by a separate per-session budget.
- **Retention.** Prefetched files are marked in the cache as protected from
  eviction while a byte budget allows. Retention changes eviction preference
  only; it never changes what a read returns.
- **Failure is contained.** `Start` never fails because of policy state: an
  unreadable model is reported as `model_corrupt` and the session runs cold. A
  failed prefetch increments `prefetch_failed` and the read path is untouched:
  the chunk is simply fetched on demand.
- **Mode `off` is exactly on-demand.** It records and computes no plan, which is
  what variant B measures. Mode `dry-run` computes and reports a plan without
  fetching, which is how a deployment can be evaluated before turning prefetch
  on.

There is no static list of startup files anywhere. A test reads every
non-test Go file in the package and asserts that no assistant or project file
name appears as a string literal.

### 5.4 Cross-member persistence

A member is a container or process that opens the same workspace snapshot. The
state directory is the only shared state: member 1's journal is folded at its
close, member 2's `Start` reads the model, and member 2's prefetches land in the
shared cache directory, which member 3 can reuse. A restart is just another
member: the L2 cache and the model both survive, and tests assert that a second
process reads the same file with `bytes_fetched == 0`.

Folding is serialized by an advisory lock implemented with `O_CREATE|O_EXCL` and
a stale timeout. It uses no `flock` and no platform-specific call, which keeps it
portable; its weakness is that a process suspended longer than the timeout could
have its lock broken, which costs a duplicated fold and never data.

Orphaned journals from crashed sessions are folded by the next session, which is
why folding scans the journal directory instead of only the current file.

## 6. AgentSandbox integration

This PoC does not modify the controller, the router, or `sandboxd`. The
integration it is shaped for:

1. **Pack once, at workspace creation or first save.** `Build` writes a snapshot
   into a store under the workspace's persistent volume, exactly where the
   existing sharded loader expects a snapshot root.
2. **Serve per member.** A member process opens the VFS over the snapshot
   instead of restoring. Reads are on demand; writes go to a spool under the
   member's own directory.
3. **Persist on close.** `Snapshot` writes a new snapshot that shares unchanged
   objects with its parent; `Diff` shows what a member changed and is cheap
   because equal directories prune.
4. **Keep state outside the workspace.** The access state and the cache live
   next to, not inside, the workspace, so they are not part of a snapshot and do
   not leak between tenants.

The CLI maps to that lifecycle: `snapshot` at creation, `session` per member,
`restore` for a full-recovery path, `diff` between snapshots, `bench` for
capacity planning. Everything is configured by flag or environment variable
(`WS_VFS_STORE`, `WS_VFS_CACHE`, `WS_VFS_STATE`, `WS_VFS_WORK`); no path is
hard coded.

Relation to the existing snapshot sharding work (S6): the format here is
independent. It reuses the same content-addressing idea and the same
"manifest plus chunks" shape, but it adds file objects, deterministic
re-encoding, snapshot IDs derived from headers, and a VFS that reads chunks
without materializing. The two can coexist; a future shard adapter can implement
`store.Source` over the existing storage and reuse the whole VFS and policy.

## 7. Performance

### 7.1 Measured hot spots

`go test -bench` over the VFS read path, profiled with `-cpuprofile` (x86-64,
Go 1.27.4, 4 `GOMAXPROCS`):

| benchmark | result | note |
| --- | --- | --- |
| `BenchmarkReadAtWarm` | 2013 ns per 64 KiB read, 0 allocs | copy from L1 only, 32.5 GB/s |
| `BenchmarkReadAtCold` | 948 µs per 64 KiB read, 69 MB/s effective | fetches a 1 MiB chunk, hashes it, 1 MiB allocated |
| `BenchmarkCacheGetWarm` | 33.6 ns per hit, 0 allocs | mutex + map |
| `BenchmarkBuildChunking` | 665 MB/s | SHA-256 of 8 MiB plus slicing, 50 allocs |

CPU profile (5.4 s of samples, `poc/workspacevfs/bench/results/20261217/` records
the same run's report; the raw profile stays outside the repository):

| flat | function |
| --- | --- |
| 40.6% | `crypto/internal/fips140/sha256.blockSHANI` |
| 26.6% | `runtime.memmove` |
| 5.1% | `internal/sync.(*Mutex).Lock` |
| 4.6% | `store.(*Cache).Get` (47.7% cumulative) |
| 4.0% | `internal/sync.(*Mutex).Unlock` |
| 2.0% | `store.(*l1).get` |

Verification dominates a cold read and copies dominate a warm one, which is the
expected shape: the design chooses integrity over fetch speed, and a warm read
is a copy by construction.

### 7.2 Optimizations applied

- **Per-object directory fsync removed.** Every object write used to sync its
  directory. Building 425 objects (3.1 MiB) took 1063 ms; after making object
  writes non-syncing and keeping the flush for headers, models, and metrics it
  took 309 ms on the same machine. Durability of an in-progress build is now
  weaker by design: a crash can leave a header referencing objects that never
  reached disk, and `verify` reports that rather than returning wrong bytes.
- **One chunk buffer per build.** `objectWriter` reuses a 1 MiB buffer across
  files, so a build does not allocate per chunk.
- **Zero-copy reads from L1.** A cached chunk is handed to the read path as an
  immutable slice; eviction drops the map reference, so no pinning and no copy
  are needed.
- **Singleflight.** Concurrent readers of one chunk cost one fetch; the test
  asserts one source read for sixteen readers.
- **Buffer reuse in the trace runner and prefetch plan** keeps the benchmark's
  own allocations out of the measurement where possible.

### 7.3 Not optimized, on purpose

- The L1 hit path takes one mutex. Sharding it would help a many-core reader
  workload and complicate eviction; the profile does not justify it yet.
- A cold 64 KiB read fetches a full 1 MiB chunk (16× amplification). A smaller
  default chunk would reduce that and increase metadata; the layout is a flag,
  and section 9 reports what the default costs.
- `store.Memory` copies on `Get` by design (it is a test double); the profile's
  `memmove` share is inflated by that copy.

## 8. OS and FUSE boundary

What a future adapter must add, and what this code deliberately does not do:

- **Inode identity and lifetime.** The VFS addresses nodes by path and keeps an
  in-memory tree; FUSE wants stable inode numbers with lookup/forget counts. The
  tree already has a per-node sequence number to build on.
- **Attribute changes.** `chmod`, `chown`, `utimes`, and `xattr` are not
  implemented; a read-write mount would need them before it could replace a bind
  mount.
- **Interrupts and deadlines.** `Handle` carries a context, but a FUSE interrupt
  must cancel an in-flight chunk fetch; the cache already propagates
  cancellation, so the adapter needs to pass a per-request context.
- **Writeback and flush.** FUSE expects `Flush`/`Fsync`/`Release`; `Sync` exists
  and `Close` releases the handle, but there is no writeback cache to coordinate.
- **Entry and attribute timeouts** decide how long the kernel may cache metadata;
  the tree is immutable until the member writes, so generous timeouts are safe
  for a read-only mount.

Platform notes, because the tool must also run on macOS:

- **Case-insensitive volumes.** APFS is case-insensitive by default, while a
  Linux-built snapshot can contain `Readme.md` and `README.md`. `Restore`
  detects such a directory and fails with `ErrCaseCollision` instead of silently
  merging two files into one. `Build` on macOS cannot produce that case in the
  first place.
- **Directory fsync.** `fsync` on a directory is not supported on macOS. The
  code treats it as best effort on every platform and documents that a rename is
  atomic for readers but its durability across a power loss is platform
  dependent.
- **Rename atomicity.** `os.Rename` replaces a file atomically on both Linux and
  macOS; the object store relies on it. Replacing a non-empty directory is
  refused explicitly.
- **Symlinks.** Targets are stored verbatim and resolution never leaves the
  virtual root: an absolute target or one that climbs above the root is refused
  with `ErrPathEscapes`, and more than 40 hops is `ErrSymlinkLoop`. On macOS the
  same rules apply to `/Volumes` links, which therefore also cannot be followed
  out of a workspace.
- **Locking.** No `flock`, no `fcntl`: the state lock is an exclusive-create file
  with a stale timeout, which works identically on Linux and macOS.
- **No Linux-only calls.** There is no `/proc`, `O_DIRECT`, `fallocate`, `statx`,
  or tmpfs assumption. Files are written with `os.OpenFile` and reads use
  `ReadAt`.
- **Cross-compilation.** `GOOS=darwin GOARCH=arm64` and `amd64` build, and the
  platform-independent tests pass on Linux. Sections 11 and 12 state what still
  needs a macOS machine.

## 9. Benchmark

### 9.1 Method

`bench` generates a workload (random but seeded), builds one snapshot, generates
tracers, and runs each variant `--repeats` times, alternating the order
(A, B, C then C, B, A, ...) so a warming page cache cannot favour one variant.

- **W1** ("harness"): 8000 files of 1–40 KiB over 105 directories, 160 MiB.
- **W2** ("large asset"): 200 small files over 105 directories plus one 48 MiB
  file, 52 MiB.
- **T1** (sparse): one session, five startup reads chosen by sorted path, then
  2 % of the workspace at random offsets.
- **T2** (full scan): one session, every directory listed and every file read in
  64 KiB pieces.
- **T3** (repeat): five sessions over a 400-file pool, 200 files each, 50 %
  overlap with the previous session.

Each session reports first-read latency, total session time, bytes fetched from
the store, disk peak, hit ratio, and prefetch bytes and waste. Disk peak samples
the cache and spool directories every 100 ms; for A it is the restored tree size.
Three repetitions are summarized by median and range.

Variant C for T1 and T2 gets two unmeasured warm-up sessions with their own cache
directory and the shared state directory, so the second measured session uses a
model with enough evidence to pass the score threshold and the prefetch benefit
is not confused with cache reuse. For T3, sessions 1–3 are the learning
sessions and only 4 and 5 are measured.

### 9.2 Results

Environment: Linux, 4 `GOMAXPROCS` on a 5-vCPU container, Go 1.27.4, 512 MiB disk
cache, 256 MiB memory cache, workspace on virtiofs. Three repetitions; the
bracket is `[min, max]` and is omitted when all repetitions agree. "Metadata" is
the serialized tree and file objects, not the chunks behind them. Raw data:
`poc/workspacevfs/bench/results/20261217/` (`results.json`, `sessions.csv`,
`report.md`, `bench.log`). The generated workloads and the snapshot store stay
outside the repository at `/workspace/bench-final2/wsvfs-bench-1707431157/`.

### W1

8000 files, 105 directories, 159.9 MiB; snapshot built in 10201 ms, 16105 new objects, 162.3 MiB new, 2.3 MiB metadata. Three repetitions.

| trace | session | variant | first read ms (median [min, max]) | session ms | fetched MiB | disk peak MiB | hit ratio | prefetch MiB | wasted MiB |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| T1 | 1 | A | 8273.3 [8232.8, 8728.3] | 8304 | 159.9 | 159.9 | 0.00 | 0.0 | 0.0 |
| T2 | 1 | A | 8043.4 [7993.2, 8665.5] | 8948 | 159.9 | 159.9 | 0.00 | 0.0 | 0.0 |
| T3 | 1 | A | 7818.2 [7623.7, 8968.8] | 7843 | 159.9 | 159.9 | 0.00 | 0.0 | 0.0 |
| T3 | 2 | A | 7956.3 [7933.1, 8640.5] | 7983 | 159.9 | 159.9 | 0.00 | 0.0 | 0.0 |
| T3 | 3 | A | 8063.0 [7973.9, 8290.0] | 8090 | 159.9 | 159.9 | 0.00 | 0.0 | 0.0 |
| T3 | 4 | A | 8310.4 [8275.3, 8332.1] | 8343 | 159.9 | 159.9 | 0.00 | 0.0 | 0.0 |
| T3 | 5 | A | 8050.5 [7874.2, 8100.8] | 8077 | 159.9 | 159.9 | 0.00 | 0.0 | 0.0 |
| T1 | 1 | B | 2.7 [2.2, 3.0] | 418 | 4.5 | 4.5 | 0.01 | 0.0 | 0.0 |
| T2 | 1 | B | 5.0 [4.8, 13.5] | 13122 | 162.3 | 162.3 | 0.00 | 0.0 | 0.0 |
| T3 | 1 | B | 2.7 [2.5, 2.7] | 517 | 5.4 | 5.4 | 0.00 | 0.0 | 0.0 |
| T3 | 2 | B | 0.5 [0.5, 0.7] | 291 | 1.2 | 6.6 | 0.67 | 0.0 | 0.0 |
| T3 | 3 | B | 0.5 [0.5, 0.6] | 288 | 0.8 | 7.4 | 0.78 | 0.0 | 0.0 |
| T3 | 4 | B | 0.6 [0.5, 0.7] | 302 | 0.8 | 8.2 | 0.83 | 0.0 | 0.0 |
| T3 | 5 | B | 0.6 [0.4, 1.8] | 231 | 0.4 | 8.6 | 0.91 | 0.0 | 0.0 |
| T1 | 1 | C | 3.5 [2.6, 7.5] | 398 | 4.5 | 4.5 | 0.37 | 1.2 | 0.0 |
| T2 | 1 | C | 7.8 [7.3, 12.5] | 13234 | 162.3 | 162.3 | 0.01 | 1.4 | 0.0 |
| T3 | 4 | C | 2.2 [2.2, 5.3] | 244 | 0.8 | 8.2 | 0.83 | 1.2 | 0.4 |
| T3 | 5 | C | 3.7 [2.4, 3.7] | 246 | 0.4 | 8.6 | 0.91 | 1.2 | 0.4 |

### W2

201 files, 106 directories, 51.9 MiB; snapshot built in 490 ms, 555 new objects, 52.0 MiB new, 0.1 MiB metadata. Three repetitions.

| trace | session | variant | first read ms (median [min, max]) | session ms | fetched MiB | disk peak MiB | hit ratio | prefetch MiB | wasted MiB |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| T1 | 1 | A | 444.6 [403.8, 460.1] | 445 | 51.9 | 51.9 | 0.00 | 0.0 | 0.0 |
| T2 | 1 | A | 448.5 [426.2, 455.3] | 499 | 51.9 | 51.9 | 0.00 | 0.0 | 0.0 |
| T3 | 1 | A | 446.1 [444.0, 472.6] | 462 | 51.9 | 51.9 | 0.00 | 0.0 | 0.0 |
| T3 | 2 | A | 429.9 [402.0, 455.2] | 445 | 51.9 | 51.9 | 0.00 | 0.0 | 0.0 |
| T3 | 3 | A | 398.1 [381.9, 425.2] | 411 | 51.9 | 51.9 | 0.00 | 0.0 | 0.0 |
| T3 | 4 | A | 440.4 [428.4, 461.1] | 456 | 51.9 | 51.9 | 0.00 | 0.0 | 0.0 |
| T3 | 5 | A | 478.1 [421.5, 483.9] | 493 | 51.9 | 51.9 | 0.00 | 0.0 | 0.0 |
| T1 | 1 | B | 6.2 [5.5, 7.6] | 120 | 1.2 | 1.2 | 0.00 | 0.0 | 0.0 |
| T2 | 1 | B | 5.8 [5.7, 9.1] | 661 | 52.0 | 52.0 | 0.74 | 0.0 | 0.0 |
| T3 | 1 | B | 5.5 [5.2, 6.1] | 477 | 5.9 | 5.9 | 0.01 | 0.0 | 0.0 |
| T3 | 2 | B | 2.0 [1.8, 3.5] | 167 | 0.0 | 6.0 | 1.00 | 0.0 | 0.0 |
| T3 | 3 | B | 2.0 [2.0, 2.2] | 165 | 1.0 | 7.0 | 1.00 | 0.0 | 0.0 |
| T3 | 4 | B | 2.0 [2.0, 3.1] | 161 | 1.0 | 8.0 | 1.00 | 0.0 | 0.0 |
| T3 | 5 | B | 2.2 [2.0, 3.3] | 169 | 1.0 | 9.0 | 1.00 | 0.0 | 0.0 |
| T1 | 1 | C | 7.0 [5.8, 20.0] | 123 | 1.2 | 1.2 | 0.88 | 0.1 | 0.0 |
| T2 | 1 | C | 7.9 [7.3, 8.7] | 643 | 52.0 | 52.0 | 0.81 | 1.2 [1.1, 1.2] | 0.0 |
| T3 | 4 | C | 5.1 [3.3, 5.5] | 179 | 1.0 | 8.0 | 1.00 | 1.1 | 0.0 |
| T3 | 5 | C | 3.6 [3.1, 5.8] | 154 | 1.0 | 9.0 | 1.00 | 1.2 [1.1, 1.2] | 0.0 |

### Observations

- **Sparse reads (W1 T1).** A restores 159.9 MiB before its first read: 8273 ms
  first read, 8304 ms session. B answers the first read in 2.7 ms and the session
  in 418 ms while fetching 4.5 MiB, 35× less than A. C is close (3.5 ms, 398 ms)
  because the warm-up session left 1.2 MiB of prefetched blocks in the cache, and
  it wastes nothing: every prefetched byte was read.
- **Full scan (W1 T2).** A is still the fastest cold path: 8948 ms against
  13122 ms for B and 13234 ms for C. B creates one cache file per fetched chunk,
  and 8000 files cost more than writing 8000 files once through `Restore`. C
  prefetches 1.4 MiB ahead but cannot overlap it with a trace that has no think
  time. This is the honest limit of an on-demand VFS on a full cold scan.
- **Repeated sessions (W1 T3).** Once the cache is warm, B fetches 0.8 MiB and
  0.4 MiB in sessions 4 and 5 (hit 0.83 and 0.91) and runs in 302 ms and 231 ms.
  C prefetches 1.2 MiB per session and wastes 0.4 MiB of it; that buys 58 ms in
  session 4 and costs 15 ms in session 5. The trade is close to neutral at this
  scale, which is why the mode is a flag rather than a default.
- **Small workspace (W2).** A restores 51.9 MiB in 445 ms. B's first read is
  6.2 ms, its T2 session 661 ms; C's T2 session is 643 ms with 1.2 MiB prefetched
  and none wasted. T3 sessions after the first run at a 1.00 hit ratio for both
  because the pool fits in the 512 MiB cache.
- **Metadata stays small.** The 8000-file snapshot carries 2.3 MiB of tree and
  file objects on top of 159.9 MiB of content, so metadata is 1.4 % of the
  snapshot.
- **Prefetch waste stays at or below 0.4 MiB** in every measured session, and
  `readErrors` is 0 everywhere.

### 9.3 How to reproduce

```console
$ go build -o bin/sandbox-workspace-vfs ./cmd/sandbox-workspace-vfs
$ bin/sandbox-workspace-vfs bench --work /tmp/wsvfs --workload all --trace all --repeats 3
```

Raw sessions and the summary are written to `<work>/<workload>/reports/`:
`results.json`, `sessions.csv`, `report.md`. The traces and the generated
workload stay in `<work>`, so a run can be inspected or replayed with
`session --trace`.

### 9.4 Auto mode (opt in)

`bench --auto` adds a fourth arm that picks between a bounded warm (A) and on
demand (B) for each session. The flag defaults to false, so the baseline report
is unchanged, and the arm is measured with the same traces and cache quota as
the other three.

The chooser sees only the snapshot's total bytes *S*, file count *N*, directory
count *D*, the share of the snapshot already in the persistent cache, and an
EWMA of the share of the snapshot each session asked to read (*r̂*, half life
two sessions). It never sees paths, file names, repository names, or trace
contents, so two snapshots with the same *S*, *N*, and *D* get the same
decision.

The hard rules are checked in this order:

1. *S* > 64 MiB: on demand. Between 64 MiB and 512 MiB the rules are still
   evaluated and recorded as a shadow decision, but the session is not warmed.
2. Cached share ≥ 0.8: on demand. The reads are already cache hits, so another
   warm cannot help.
3. *S* ≤ 4 MiB and *r̂* known: warm.
4. *S* ≤ 64 MiB and *r̂* ≥ 0.6: warm.
5. *r̂* unknown: on demand. A first session measured on demand won on every
   repository, including the tiny one, so auto learns the ratio from that
   session instead of paying for a warm it may not need.
6. *N* ≤ 1200 and *S* ≤ 32 MiB: warm.
7. *r̂* ≤ 0.35: on demand.

The size guardrails come first so a large snapshot is never warmed just because
its ratio is still unknown. Otherwise the cost model picks the cheaper path,
estimating a warm as *S*·(1 + 0.1·*r̂*) bytes and an on-demand session as
*r̂*·*S* + 4 KiB·*N*·*r̂*.

A hard rule switches on the session that fires it. A cost-model switch needs
two consecutive sessions in agreement, a 10% margin over the current path, and
three sessions of residence after the previous switch. A twofold change in *S*
or *N*, a different cache, or a different snapshot resets the history and
decides immediately.

When the decision is warm, the runner walks the already-loaded tree and
prefetches files until the cache quota or an 8 s deadline is reached. A
prefetch skips every chunk that is already in L1 or L2, so repeating it does not
re-read or re-verify the cache. The trace then reads through the same VFS, so
content is byte-identical to the on-demand path. A warm that times out, fails,
or stops at the budget only leaves the missing chunks for the read path to
fetch; the session never fails because of it, and `sessions.csv` records
`warmAttempted`, `warmBytes`, `warmMs`, `warmComplete`, `warmFallback`, and the
decision reason for every session.

Reproduce with:

```console
$ bin/sandbox-workspace-vfs bench --work /tmp/wsvfs --workload all --trace all --repeats 3 --auto
```

### 9.5 Directory bundles (opt in)

`bench --bundle` and `session --bundle` load the directory tree breadth first and
fetch each frontier in bundles. A bundle is at most 512 KiB of tree objects and
at most 256 objects; `session --bundle-bytes` lowers the byte cap for testing.
Only tree objects are requested, so no file content and no chunk is part of a
bundle.

The loader drains a bounded queue: it takes the next batch, asks the cache for
those digests in one call, and puts back any object that did not fit under the
byte cap. Every call fetches at least one object, so the queue always makes
progress. The root object is read first, so `Open` still fails before returning
when the manifest is incomplete.

With the flag off, `Open` uses the original recursive loader and every read,
listing, and error is unchanged. The summary table reports the number of tree
objects a session fetched through a bundle; the default rows are `-`.

## 10. Risks and open questions

1. **Write amplification.** Hydrating a whole file on first write costs *S* bytes
   for a file of *S* bytes. Per-block copy-on-write (a bitmap plus a partial
   file object) is the next step; the current API does not change.
2. **Metadata volume.** Tree objects hold a 64-character digest per entry. W1's
   metadata is 2.3 MiB for 8000 files, 1.4 % of the snapshot, which is fine; a
   workspace with millions of small files would need smaller digests or a packed
   index.
3. **Open cost.** Metadata is loaded eagerly. At hundreds of directories this is
   measurable but small; at tens of thousands a lazy tree becomes necessary.
4. **Durability.** Object writes are not fsynced. A crash can leave a header
   whose objects are missing; `verify` reports it, and there is no `gc` command
   yet to remove orphans or rebuild a snapshot.
5. **Predictions on a changed snapshot.** Entries carry content hashes and are
   skipped on mismatch. That is safe but coarse: a reformatted file loses its
   prediction even when its blocks are unchanged.
6. **Benchmark realism.** Traces have no think time, so C's prefetch has almost
   no startup window to hide behind on T1 and T2; the measured benefit there is
   mostly fewer foreground fetches, not lower first-read latency.
7. **Single writer assumption.** The overlay has no cross-process merge. Members
   that write concurrently need one snapshot per member and an explicit merge,
   which is out of scope.
8. **macOS verification.** Case collisions, directory fsync behaviour, and
   APFS-specific rename semantics are handled in code and reasoned about here,
   but not yet exercised on a real Mac.
9. **Policy tuning.** `MinScore 1.5`, `decay 0.7`, the 10 % budget cap, and the
   two-worker pool are starting points, not validated optima.
10. **Security.** Paths are confined to the virtual root and restore uses
    `os.Root`, but the store is trusted: a writable store can serve any content
    whose digest matches, which is the property the design relies on.

## 11. Deviations from the design documents

1. **Access package layout.** The architecture note proposes `record/` and
   `policy/`; the access design proposes `access/`. The implementation uses one
   `access` package with `record.go`, `model.go`, `policy.go`, and `metrics.go`,
   which keeps the model, the journal, and the policy in one reviewable unit.
2. **Affinity pruning.** The access note drops edges with fewer than two
   occurrences at the end of every fold. That makes two occurrences impossible
   to reach, so an edge now survives one session before being pruned, and
   `last_session` was added to the edge schema.
3. **Model index file.** The disk cache does not persist a recency index;
   recency is per process and the directory is the source of truth. This avoids a
   second format whose failure modes only cost eviction quality.
4. **Eager metadata.** Tree objects are loaded at open rather than lazily.
5. **Stats definition.** `stats.chunks` counts unique chunks referenced, not
   chunk references; verify recomputes and compares the whole stats struct.
6. **No `record`/`policy` split, no `PrefetchBudget` object.** The budget is a
   field and a check in the plan loop.
7. **Variant A** is an equivalent full restore through this package's `Restore`,
   not the existing sharded loader. The handoff allows either; using one code
   path keeps the comparison honest about what the VFS replaces.
8. **Benchmark harness.** The runner is `poc/workspacevfs/bench` driven by
   `sandbox-workspace-vfs bench`, not a separate program. The three variants
   share the session runner, and the raw output of the reported run is committed
   under `poc/workspacevfs/bench/results/20261217/` so the numbers can be
   checked without regenerating 7 GB of workload.
9. **No new dependencies.** The PoC is standard library only, as the parallel
   work on the main branch requires, so `go.mod` and `go.sum` are untouched.

## 12. Verification status

Executed in this environment (Linux, 4 `GOMAXPROCS`, Go 1.27.4):

- `go build ./poc/... ./cmd/sandbox-workspace-vfs/`
- `go vet ./poc/... ./cmd/sandbox-workspace-vfs/`
- `go test ./poc/... -count=1` (format, store, vfs, access, bench)
- `go test ./poc/workspacevfs/vfs/ -run '^$' -bench 'BenchmarkReadAt|BenchmarkCacheGetWarm|BenchmarkBuildChunking' -benchmem` and
  `go tool pprof -top` over its `-cpuprofile`
- `golangci-lint run --config=dev/tools/.golangci.yaml ./poc/... ./cmd/sandbox-workspace-vfs/`
  with the repository's pinned v2.15.0: 0 issues
- `GOOS=darwin GOARCH=arm64` and `amd64`: `go build` and `go vet` of the CLI and
  the packages, so the code and its tests type-check for macOS without cgo
- CLI smoke: snapshot, stat, ls, cat with read statistics, verify, restore and
  byte comparison, diff
- the benchmark in section 9, three repetitions, raw data under
  `poc/workspacevfs/bench/results/20261217/`

Not executed here, and therefore inferred rather than measured:

- Running on macOS. The code compiles and its tests type-check for both macOS
  architectures, but the case-insensitive volume, directory fsync behaviour,
  APFS rename semantics, and the cost of `os.Root` there are reasoned about, not
  observed.
- FUSE or kernel mount behaviour; none exists in this PoC.
- Kubernetes scheduling, multiple members on one volume, and the router.
- `-race`; the sandbox has no C toolchain, so the concurrency tests run without
  the race detector.
- Large workspaces beyond the generated 8000-file workload.
- Prefetch behaviour on a real agent workload with think time; the traces have
  none, so section 9 measures the fetch cost, not the latency a human-paced
  workload would hide.
