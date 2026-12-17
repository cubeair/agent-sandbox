# Workspace VFS real-world benchmark (final1)

Generated 2026-12-17T11:17:35Z by `rwbench-1`.

## Environment

- Go: go1.27.4, CPUs: 5, GOMAXPROCS: 4
- Repetitions per group: 3; cache quota: 512.0 MiB; memory cache: 256.0 MiB; prefetch workers: 2
- Page cache dropped between repetitions: false
- Command: `/workspace/wsvfs-rw/bin/rwbench run --results ./results --run-id final1 --reps 3 --repos agent-sandbox,cilium --classes locate,fix,bulk --variants A,B,C --modes proc,mount`

## Repositories

| Repository | Kind | Commit | Files | Bytes | Snapshot | Snapshot build (ms, median of reps) |
| --- | --- | --- | ---: | ---: | --- | ---: |
| agent-sandbox | medium | `92f7e358dcd5` | 2110 | 19.9 MiB | `dbf5c62ef568` (4705 objects) | 2910 |
| cilium | large | `274205f001bb` | 21456 | 202.8 MiB | `8ab37721bbcc` (45957 objects) | 26755 |

## Traces

| Repository | Class | Ops | Files | Read bytes | Writes | Seed | Simulated think time (s) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| agent-sandbox | locate | 559 | 519 | 5.8 MiB | 0 | 20261217 | 15.0 |
| agent-sandbox | fix | 9 | 3 | 4.6 KiB | 2 | 20261217 | 0.3 |
| agent-sandbox | bulk | 4843 | 2640 | 19.9 MiB | 0 | 20261217 | 133.7 |
| cilium | locate | 2387 | 2351 | 14.9 MiB | 0 | 20261217 | 65.3 |
| cilium | fix | 15 | 4 | 176.7 KiB | 3 | 20261217 | 0.5 |
| cilium | bulk | 47832 | 25154 | 202.8 MiB | 0 | 20261217 | 1316.5 |

## Method in brief

- `proc` rows run in the benchmark process: A restores the snapshot to disk, B serves the VFS with the policy off, C serves it with the adaptive policy on.
- `mount` rows run in a child process inside `unshare -Urm`, with go-fuse `DirectMount: true`; the trace uses ordinary `open`/`read`/`write` on the mount point.
- A has no mount form. `A*` in the mount tables is the direct-directory baseline repeated from the in-process table; A and B/C are never timed in the same process.
- `cold start -> first read` is session start to the first read that returned at least one byte. For A it includes the whole restore; for mount rows it includes mount setup.
- `first-read p50/p90` are computed over the repeated sessions of the group (n = repetitions), not over reads.
- `read p50/p90` are the medians of the per-session read-latency percentiles.
- `fetched` counts bytes the store served after cache deduplication, including prefetch. A restores the whole snapshot, so its fetched bytes are the snapshot size.
- `disk peak` samples cache plus spool every 100 ms; for A it is the restored tree.
- Every measured session starts with an empty L1 and L2 cache. C learns in two unmeasured sessions whose caches are deleted.
- Traces are closed-loop: the recorded timestamps are agent think time and are not slept through, so session time measures storage work.

## In-process sessions (`proc`)

### agent-sandbox

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk peak | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A | 3 | 2870 [2671 - 2909] | 2870 / 2909 | 3058 [IQR 228] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A | 3 | 2735 [2491 - 2986] | 2735 / 2986 | 2736 [IQR 494] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.1 | pass |
| locate | A | 3 | 2912 [2707 - 3064] | 2912 / 3064 | 2982 [IQR 380] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.2 | n/a |
| bulk | B | 3 | 404 [403 - 414] | 404 / 414 | 3155 [IQR 110] | 19.8 MiB | 19.8 MiB | 7% | 1.2 / 1.5 | n/a |
| fix | B | 3 | 440 [334 - 460] | 440 / 460 | 443 [IQR 126] | 463.7 KiB | 468.2 KiB | 50% | 0.1 / 1.4 | not-run-inprocess |
| locate | B | 3 | 457 [424 - 467] | 457 / 467 | 1266 [IQR 186] | 6.3 MiB | 6.3 MiB | 7% | 1.5 / 1.7 | n/a |
| bulk | C | 3 | 416 [408 - 430] | 416 / 430 | 3078 [IQR 170] | 19.8 MiB | 19.8 MiB | 10% | 1.2 / 1.4 | n/a |
| fix | C | 3 | 408 [403 - 424] | 408 / 424 | 409 [IQR 21] | 463.7 KiB | 468.2 KiB | 100% | 0.1 / 1.8 | not-run-inprocess |
| locate | C | 3 | 429 [381 - 445] | 429 / 445 | 1101 [IQR 250] | 6.3 MiB | 6.3 MiB | 19% | 1.3 / 1.6 | n/a |

### cilium

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk peak | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A | 3 | 33583 [33508 - 36534] | 33583 / 36534 | 35928 [IQR 3006] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A | 3 | 32517 [32188 - 32771] | 32517 / 32771 | 32518 [IQR 584] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.2 | pass |
| locate | A | 3 | 32710 [31778 - 32924] | 32710 / 32924 | 33007 [IQR 1163] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.1 | n/a |
| bulk | B | 3 | 2836 [2703 - 2941] | 2836 / 2941 | 31036 [IQR 104] | 207.6 MiB | 207.6 MiB | 9% | 1.3 / 1.5 | n/a |
| fix | B | 3 | 2914 [2828 - 3193] | 2914 / 3193 | 2920 [IQR 366] | 4.5 MiB | 4.7 MiB | 62% | 0.1 / 2.4 | not-run-inprocess |
| locate | B | 3 | 2707 [2596 - 2909] | 2707 / 2909 | 6001 [IQR 148] | 19.6 MiB | 19.6 MiB | 2% | 1.3 / 1.6 | n/a |
| bulk | C | 3 | 3041 [2840 - 3200] | 3041 / 3200 | 31432 [IQR 397] | 207.6 MiB | 207.6 MiB | 9% | 1.3 / 1.5 | n/a |
| fix | C | 3 | 3049 [2913 - 3476] | 3049 / 3476 | 3051 [IQR 564] | 4.5 MiB | 4.7 MiB | 100% | 0.0 / 2.1 | not-run-inprocess |
| locate | C | 3 | 3018 [2879 - 3021] | 3018 / 3021 | 5985 [IQR 171] | 19.6 MiB | 19.6 MiB | 5% | 1.2 / 1.5 | n/a |


## Mounted sessions (`mount`)

### agent-sandbox

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk peak | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A* | 3 | 2870 [2671 - 2909] | 2870 / 2909 | 3058 [IQR 228] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A* | 3 | 2735 [2491 - 2986] | 2735 / 2986 | 2736 [IQR 494] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.1 | pass |
| locate | A* | 3 | 2912 [2707 - 3064] | 2912 / 3064 | 2982 [IQR 380] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.2 | n/a |
| bulk | B | 3 | 469 [461 - 490] | 469 / 490 | 3590 [IQR 130] | 19.8 MiB | 19.8 MiB | 4% | 1.4 / 1.6 | n/a |
| fix | B | 3 | 463 [407 - 464] | 463 / 464 | 467 [IQR 58] | 584.2 KiB | 588.7 KiB | 82% | 0.1 / 2.1 | pass |
| locate | B | 3 | 451 [403 - 519] | 451 / 519 | 1272 [IQR 237] | 6.3 MiB | 6.3 MiB | 2% | 1.4 / 1.9 | n/a |
| bulk | C | 3 | 491 [465 - 495] | 491 / 495 | 3499 [IQR 206] | 19.8 MiB | 19.8 MiB | 7% | 1.3 / 1.6 | n/a |
| fix | C | 3 | 452 [408 - 565] | 452 / 565 | 456 [IQR 157] | 584.2 KiB | 588.7 KiB | 84% | 0.1 / 0.2 | pass |
| locate | C | 3 | 469 [408 - 544] | 469 / 544 | 1409 [IQR 319] | 6.3 MiB | 6.3 MiB | 15% | 1.6 / 1.9 | n/a |

### cilium

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk peak | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A* | 3 | 33583 [33508 - 36534] | 33583 / 36534 | 35928 [IQR 3006] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A* | 3 | 32517 [32188 - 32771] | 32517 / 32771 | 32518 [IQR 584] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.2 | pass |
| locate | A* | 3 | 32710 [31778 - 32924] | 32710 / 32924 | 33007 [IQR 1163] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.1 | n/a |
| bulk | B | 3 | 3435 [3416 - 3466] | 3435 / 3466 | 36168 [IQR 1027] | 207.6 MiB | 207.6 MiB | 6% | 1.4 / 1.7 | n/a |
| fix | B | 3 | 3007 [2745 - 3626] | 3007 / 3626 | 3016 [IQR 881] | 20.2 MiB | 20.4 MiB | 82% | 0.1 / 2.7 | pass |
| locate | B | 3 | 2815 [2810 - 2908] | 2815 / 2908 | 6462 [IQR 219] | 19.6 MiB | 19.6 MiB | 1% | 1.4 / 1.7 | n/a |
| bulk | C | 3 | 3478 [3477 - 3483] | 3478 / 3483 | 36437 [IQR 680] | 207.6 MiB | 207.6 MiB | 6% | 1.4 / 1.7 | n/a |
| fix | C | 3 | 2863 [2788 - 2950] | 2863 / 2950 | 2866 [IQR 163] | 20.2 MiB | 20.4 MiB | 82% | 0.1 / 0.8 | pass |
| locate | C | 3 | 2909 [2841 - 2998] | 2909 / 2998 | 6495 [IQR 248] | 19.6 MiB | 19.6 MiB | 4% | 1.4 / 1.7 | n/a |


## Content verification

Every variant reads the same sampled files; `mismatches` counts bytes that differ from the source.

| repo | variant | mode | files | reads | mismatches | readErrors | result |
| --- | --- | --- | --- | --- | --- | --- | --- |
| agent-sandbox | A | proc | 40 | 46 | 0 | 0 | pass |
| agent-sandbox | B | proc | 40 | 46 | 0 | 0 | pass |
| agent-sandbox | B | mount | 40 | 46 | 0 | 0 | pass |
| cilium | A | proc | 40 | 41 | 0 | 0 | pass |
| cilium | B | proc | 40 | 41 | 0 | 0 | pass |
| cilium | B | mount | 40 | 41 | 0 | 0 | pass |

## Reading the numbers

- Variant A should be read as the cost of the current full-recovery path: first read waits for the restore, and disk peak equals the workspace size.
- Variant B trades restore time for per-file fetch work; its disk peak is the cache, not the workspace.
- Variant C differs from B only in prefetch and retention. Compare C with B, never C with A alone.
- Task results are `go build`/`go test` outcomes for the fix class. In-process B and C report `not-run-inprocess` because the API has no POSIX view for the Go tool.

## Not measured here

- Remote object storage or network CAS: the source is a local object directory, so no network latency is modelled.
- Kubernetes, S6 shard loader, controller, and warm pool: not runnable in this environment (no container runtime or cluster).
- Kernel-side FUSE statistics (`/sys/fs/fuse`), cgroup CPU throttling, and page-cache hit counters: unavailable inside the user namespace.
- mmap and exec of virtual files: the VFS does not support them.
