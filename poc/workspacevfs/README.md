# Workspace VFS PoC

A user space virtual file system over workspace snapshots: an immutable
content-addressed store, on-demand chunk reads, a bounded cache, a copy-on-write
overlay, and an access policy that learns what to prefetch. The core packages
need no FUSE, no kernel mount, and no cluster; the `fuseadapter` module adds a
Linux FUSE mount and an NFSv3 export for macOS.

The design and the measured results are in
[`docs/poc-workspace-vfs.md`](../../docs/poc-workspace-vfs.md).

## Packages

| package | responsibility |
| --- | --- |
| [`format`](format) | snapshot header, tree and file objects, chunk layout, canonical encoding, validation |
| [`store`](store) | local content-addressed store, in-memory store for tests, two-level bounded cache, snapshot headers |
| [`vfs`](vfs) | tree, path resolution, on-demand reads, overlay writes, `Build`, `Diff`, `Restore`, `Verify` |
| [`access`](access) | journals, learned model, prefetch gates, cold-start heuristic, metrics, acceptance judgement |
| [`bench`](bench) | workloads W1/W2, traces T1/T2/T3, A/B/C/H runner and report |
| [`fuseadapter`](fuseadapter) | FUSE transport (separate Go module); `ops/` holds the path, errno, attribute, and statfs rules a second transport shares |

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
      --trace trace.jsonl --adaptive auto --prefetch hybrid \
      --cache /tmp/cache --state /tmp/state
```

`--coldstart` defaults to `shadow`: the heuristic scores a plan, records which
files it would have loaded and which of them the session read, and fetches
nothing.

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
order, and writes `results.json`, `sessions.csv`, `report.md`, and
`judgement.json` under `<work>/<workload>/reports/`. `--variants=A,B,C,H` adds
the cold-start variant H. The summary tables are also printed to stdout.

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

- `vfs.Open` decodes only the root directory object. Every other directory is
  fetched the first time an operation looks inside it, so opening a snapshot
  with thousands of directories costs one tree object. `ReadDir` loads the
  directory it lists; `Stat` and `Open` load only the directories on their path.
  `Snapshot` loads the whole tree, because it has to write all of it. Metadata
  operations never fetch file objects or chunks.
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
- The access journal is compact: it holds one header line and one line per path
  with that path's final usage in the session, flushed once a second. A newer
  line replaces an older one, so a crash loses at most the last second of
  updates. `mode=off` writes no journal at all: it folds nothing, so recording
  would be pure IO. Recording starts with `dry-run` and `auto`.
- `Handle.ReadAt` follows `io.ReaderAt`: a read that reaches the end of the file
  returns the bytes it found with `io.EOF`, and `io.Copy` and `io.ReadFull`
  behave as they do on an `os.File`.
- Spool file names carry a per-volume prefix. Two volumes can share a
  `SpoolDir` without reading each other's writes, and the FS never deletes files
  from a directory the caller supplied.
- On a read-only volume, `O_CREATE` refuses only the cases that would create a
  file: a missing path is `ErrReadOnly`, and `O_EXCL` on an existing path is
  `ErrExists`. Opening an existing file with `O_RDONLY|O_CREATE` works, the way
  POSIX treats `O_CREAT` without `O_EXCL`.
- `cat --offset` equal to the file size prints nothing and exits 0. An offset
  past the end, or a negative one, is an error and exits 1, because exit 0 with
  no output would hide a typo.
- No hard links, sparse files, xattrs, ACLs, ownership, `mmap`, or platform
  advisory locks. The access state directory serializes writers with an
  exclusive-create lock file and a stale timeout, which behaves the same on
  Linux and macOS. `O_APPEND` is not atomic across writers.
- The learned model carries four version bits: `model_version` (structure),
  `stat_version` (what `freq` means), `feature_version` (weights and half-life),
  and `chunk_config` (block layout). A chunk mismatch discards the model, a
  counter mismatch drops the statistics, and a feature mismatch only resets the
  cold-start weights. `score` is never written: it is recomputed from `freq` on
  load and at plan time.
- Prefetch runs only when four gates pass: session overlap at least 0.75, cache
  at least twice the hot set, budget at most an eighth of the cache, and measured
  waste at most 20%. A gate with no history yet passes and is reported in
  `gate_notes`.
- Retention is a mask recomputed at every session start; paths that dropped out
  are released, so a cooling file cannot leak its pin.
- The cold-start heuristic never names a repository file. It scores the root and
  two levels of subdirectories (`coldMaxDepth = 2`) from metadata with nine
  generic features, and its weights are learned per workspace. A test parses the
  scoring files and fails on any literal that looks like a file name.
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
lazy directory loading, restart reuse, concurrent reads, path escapes, symlink
loops, case collisions, hostile restore targets), and the access package
(journal truncation and compaction, fold scoring and pruning, affinity evidence,
plan budgets, corrupt models, version-bit downgrades, prefetch gates, retention
mask recomputation, prefetch failures, cold-start determinism and budget caps,
weight rollback and reset, rename robustness, acceptance judgement,
cross-session reuse).

The main module uses only the standard library, so its packages build for
`GOOS=darwin GOARCH=arm64` and `amd64` without cgo. `fuseadapter` is a separate
module with its own dependencies.
