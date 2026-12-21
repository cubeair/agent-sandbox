# Directory bundle: stage 2 evidence

This file records one labelled measurement of the opt-in directory bundle. It
does not replace the three-repetition baseline under
`poc/workspacevfs/bench/results/20261217/`.

## What was measured

The bundle changes how `vfs.Open` reads tree objects: it walks the tree breadth
first and asks the cache for each frontier in batches of at most 512 KiB and 256
objects. Only tree digests are requested, so no file object and no chunk is
fetched. The stage-1 snapshot stores and traces were reused, so the comparison
is the same snapshot with the flag off and on.

Two runs per configuration:

1. An empty trace isolates open cost: the process opens the volume, records no
   operation, and exits.
2. The T1 trace checks that reads, errors, and requested bytes do not change.

Commands:

```console
$ sandbox-workspace-vfs session --store <store> --cache <fresh> --snapshot <id> \
    --trace <empty or T1> --spool <fresh> --memory-bytes 64MiB \
    --cache-bytes 256MiB --mode off [--bundle]
```

Each configuration ran three times with a fresh cache and spool. The host is the
same as the stage-1 run: 5 vCPU, virtiofs, Go 1.27.4, 64 MiB memory cache.

## Open cost in ms (empty trace, three runs)

| repository | files | directories | off | bundle | bundle metadata |
| --- | --- | --- | --- | --- | --- |
| prometheus/client_golang | 219 | 54 | 41, 57, 60 (57) | 41, 49, 74 (49) | 6 batches, 53 objects, 42,701 bytes |
| kubernetes-sigs/agent-sandbox | 2086 | 588 | 341, 379, 480 (379) | 362, 393, 407 (393) | 9 batches, 587 objects, 459,959 bytes |
| cilium/cilium | 28400 | 5960 | 3705, 3936, 4613 (3936) | 3880, 3882, 4734 (3882) | 27 batches, 5959 objects, 6,025,113 bytes |

The numbers in parentheses are medians. The ranges overlap in all three rows:
the bundle reduces the number of cache calls from one per directory to 6, 9, and
27, but on this local store the time is dominated by digest verification and
JSON decoding, not by the call boundary. Cilium is 54 ms (1.4%) faster at the
median and agent-sandbox is 14 ms (4%) slower, both inside the run-to-run
spread. The honest conclusion is that the bundle is neutral for a local source;
its purpose is to bound and batch metadata traffic when a source is a network
round trip away.

## Reads are unchanged (T1 trace)

| repository | off reads / errors | bundle reads / errors | requested bytes |
| --- | --- | --- | --- |
| client_golang | 9 / 0 | 9 / 0 | equal |
| agent-sandbox | 46 / 0 | 46 / 0 | equal |
| cilium | 572 / 0 | 572 / 0 | equal |

`session` reports the same `ops_replayed`, `reads`, and `read_errors` with and
without the flag.

## Validation

- `gofmt -l poc cmd/sandbox-workspace-vfs` is clean.
- `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` passes.
- `go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1` passes, including:
  - `TestBundleLoadsTheSameTree` compares every directory entry and attribute
    between the recursive and bundled loaders, with a one-byte batch cap.
  - `TestBundleFetchesMetadataOnly` records every digest the loader requests and
    asserts the set equals the snapshot's tree objects, so no file or chunk is
    fetched at open.
  - `TestBundleOptionIsOffByDefault` runs the same trace with the flag off and
    on, checks the off run reports zero bundle traffic, and checks reads and
    requested bytes match.
  - `TestCacheGetBatchRespectsBudget` checks the byte cap and the guarantee that
    one object is fetched per call.
- Darwin `arm64` and `amd64` builds pass.
- Not run here: `-race` (no gcc), kind/e2e (no Docker), and multi-repetition
  medians.

## Limits

- The batch boundary is between the VFS and the cache. The cache still asks the
  local source for one object at a time, because a local `Get` is a file read,
  not a round trip. A remote source needs a batch method behind the same
  interface before the call-count reduction turns into latency.
- Tree objects are small (about 1 KiB on average in these repositories), so the
  512 KiB cap binds only on very wide directories.
