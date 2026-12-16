# Sharded workspace snapshots

A workspace snapshot is what an agent sandbox restores before its agent can run:
the working tree the previous session left behind. This page documents the
sharded snapshot format and the two tools that produce and restore it.

## Why

A snapshot that is a single gzipped tarball has to be restored front to back. The
checksum covers the whole file, so nothing can be verified before everything has
been read, and the decompressor needs every earlier byte before it can produce
the file the agent wants to open first. The agent therefore waits for the last
byte of the archive, not for the files it actually needs.

A sharded snapshot replaces that serial chain with independent units:

- each shard is verified and unpacked on its own, so verification and unpacking
  run in parallel;
- the caller declares which files the agent needs to start, and those are packed
  into the leading shard, so the workspace is usable before the rest arrives;
- a shard is also the natural unit of a remote fetch: a store that keeps the
  snapshot as objects can serve shard *N* as one range request.

Measured inside a 2-core sandbox on a synthetic 128 MiB workspace of 2048 files:

| shape | restore time | usable |
| --- | --- | --- |
| one gzipped tarball | 1378 ms (copy 49 + checksum 390 + untar 919) | 1378 ms |
| 8 shards, verified and unpacked in parallel | 909 ms | 909 ms |
| first shard of 8 only | — | 119 ms |

The gains above are parallel verification and unpacking plus the first-screen
ordering. They do not include any transfer saving: with a local snapshot store
there is no transfer to save. A remote store is where the first-screen split
pays off further, because only the shards the agent needs before it starts have
to be fetched before it starts.

The numbers come from one synthetic tree; a real agent repository has more files
and deeper directories, which makes unpacking slower and therefore makes the
parallel shape relatively better. Treat the table as the shape of the win, not as
a promise about a specific workspace.

## Format

```text
snapshot/
  manifest.json
  shard-000.tgz   # first screen
  shard-001.tgz
  ...
```

`manifest.json`:

```json
{
  "version": 1,
  "totalBytes": 134217728,
  "fileCount": 2048,
  "shards": [
    {"name": "shard-000.tgz", "bytes": 17301504, "sha256": "…", "files": 256, "firstScreen": true},
    {"name": "shard-001.tgz", "bytes": 17170688, "sha256": "…", "files": 256, "firstScreen": false}
  ]
}
```

- `bytes` is the compressed size of the shard file, `sha256` is the digest of
  that file, `files` counts the regular files it carries.
- Shards whose `firstScreen` is set must be unpacked, in manifest order, before
  the agent starts. Every snapshot has at least one, even one that carries no
  file, so "the first screen is ready" is always a real event.
- Shard names are plain file names: the manifest cannot point outside the
  snapshot directory.

## Packing

```bash
sandbox-workspace-pack \
  --source /workspaces/agent-17 \
  --output /snapshots/agent-17/2026-12-17T09-00 \
  --first-screen-glob AGENTS.md \
  --first-screen-glob 'CLAUDE.md' \
  --first-screen-glob '.agent' \
  --first-screen-glob 'package.json,tsconfig.json'
```

| flag | meaning |
| --- | --- |
| `--source` | workspace directory to pack |
| `--output` | directory that receives `manifest.json` and the shards |
| `--first-screen-glob` | path relative to `--source` that the agent needs before it starts. Repeatable and comma separated. `*` stays inside one path segment, `**` crosses segments, and naming a directory selects everything below it |
| `--shard-max-bytes` | cap on the uncompressed bytes of one shard, default 32 MiB |

Packing is deterministic: the same tree packs to the same shards, so a snapshot
can be compared or deduplicated by digest. Entries are grouped by top-level
directory, which keeps a subtree in one shard; a file larger than
`--shard-max-bytes` gets a shard of its own. Symlinks are stored as links (never
followed) and empty directories are kept; sockets and devices are rejected.

## Restoring

```bash
sandbox-workspace-loader \
  --manifest /snapshots/agent-17/2026-12-17T09-00/manifest.json \
  --root /workspaces/agent-17 \
  --wait all \
  --marker-dir /var/run/workspace
```

| flag | meaning |
| --- | --- |
| `--manifest` | the snapshot's `manifest.json` |
| `--root` | directory to unpack into; created if missing, never cleared |
| `--wait` | `first-screen` returns once the workspace is usable, `all` also unpacks the rest (default `first-screen`) |
| `--marker-dir` | receives `first-screen-ready` then `all-ready`; empty disables the markers |
| `--concurrency` | how many remaining shards unpack at once, default 4 |
| `--retries` | extra attempts per shard, default 3 |

The loader prints one line of counters and one of timings, so a benchmark reads
the split directly:

```text
shards=8 first_screen_shards=1 files=2048 bytes=134217728 retries=0
first_screen_ms=119 total_ms=909
```

Each shard is checksummed over the whole file before anything is unpacked from
it, so a corrupt shard cannot leave half of its files behind. A shard that fails
is retried, and what earlier shards restored stays in place: a broken later shard
does not cost the agent the first screen. Markers are written atomically, so a
watcher never observes a half-written one.

### Init container and sidecar

The two modes match the two ways a Pod can wait for a workspace:

```yaml
spec:
  initContainers:
    - name: workspace-first-screen
      image: sandbox-workspace-loader
      args: ["--manifest=/snapshot/manifest.json", "--root=/workspace",
             "--wait=first-screen", "--marker-dir=/var/run/workspace"]
      volumeMounts:
        - {name: workspace, mountPath: /workspace}
        - {name: snapshot, mountPath: /snapshot}
        - {name: markers, mountPath: /var/run/workspace}
  containers:
    - name: workspace-rest
      image: sandbox-workspace-loader
      args: ["--manifest=/snapshot/manifest.json", "--root=/workspace",
             "--wait=all", "--marker-dir=/var/run/workspace"]
      # restartPolicy Always: re-runs are idempotent
      volumeMounts:
        - {name: workspace, mountPath: /workspace}
        - {name: snapshot, mountPath: /snapshot}
        - {name: markers, mountPath: /var/run/workspace}
    - name: agent
      # waits for /var/run/workspace/first-screen-ready
```

Nothing in the format needs a CRD field: a SandboxTemplate can carry the two
containers directly, and the agent only has to wait for the first-screen marker.

## Boundaries

- A snapshot of incompressible data is about 2% larger than one tarball of the
  same tree (measured: 137.4 MB of shards for a 134.2 MB tarball), because every
  shard pays its own gzip header and cannot share a compression dictionary with
  the next one. Below roughly 100 KiB per shard the overhead grows quickly.
- The format and both tools are standalone. Wiring a restore path that produces
  these snapshots (an engine or workspace manager writing them instead of a
  single tarball) is a separate change, and this repository ships no controller
  behaviour that depends on them.
- Metrics for shard restores are not exported yet: the tools report timings on
  stdout instead, and there is no scrape target until the loader runs inside a
  template the controller owns.
- Fetching shards over the network is not implemented; the loader reads the
  snapshot directory from a local filesystem.
