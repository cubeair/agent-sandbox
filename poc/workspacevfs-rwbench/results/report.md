# Workspace VFS real-world benchmark (final2)

Generated 2026-12-17T12:50:52Z by `rwbench-1`.

## Environment

- Go: go1.27.4, CPUs: 5, GOMAXPROCS: 4
- Repetitions per group: 3; cache quota: 512.0 MiB; memory cache: 256.0 MiB; prefetch workers: 2
- Page cache dropped between repetitions: false
- Command: `/workspace/wsvfs-rw/bin/rwbench run --results ./results --run-id final2 --reps 3 --repos agent-sandbox,cilium --classes locate,fix,bulk --variants A,B,C --modes proc,mount`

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
- The FUSE server runs `SingleThreaded: true`. go-fuse retires request readers at its reader cap, and a burst of kernel requests could retire every reader and leave the mount waiting forever; one reader keeps the connection alive at the cost of serialized request handling.
- A has no mount form. `A*` in the mount tables is the direct-directory baseline repeated from the in-process table; A and B/C are never timed in the same process.
- `cold start -> first read` is session start to the first read that returned at least one byte. For A it includes the whole restore; for mount rows it includes mount setup.
- `first-read p50/p90` are computed over the repeated sessions of the group (n = repetitions), not over reads.
- `read p50/p90` are the medians of the per-session read-latency percentiles.
- `fetched` counts bytes the store served after cache deduplication, including prefetch. A restores the whole snapshot, so its fetched bytes are the snapshot size.
- `disk footprint` is the cache L2 peak plus the spool plus this session's access journal. The journal is part of what the session leaves on disk, and for a full scan it is 27.3 MiB. A has no cache and no journal, so its footprint is the restored tree.
- Every measured session starts with an empty L1 and L2 cache. C learns in two unmeasured sessions whose caches are deleted.
- Traces are closed-loop: the recorded timestamps are agent think time and are not slept through, so session time measures storage work.

## In-process sessions (`proc`)

### agent-sandbox

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk footprint (cache+spool+journal) | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A | 3 | 2727 [2633 - 2778] | 2727 / 2778 | 2924 [range 124] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A | 3 | 2587 [2469 - 2720] | 2587 / 2720 | 2587 [range 251] | 19.9 MiB | 19.9 MiB | n/a | 0.0 / 0.1 | pass |
| locate | A | 3 | 2728 [2634 - 2995] | 2728 / 2995 | 2794 [range 366] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.2 | n/a |
| bulk | B | 3 | 419 [388 - 421] | 419 / 421 | 3124 [range 140] | 19.8 MiB | 22.5 MiB | 7% | 1.2 / 1.4 | n/a |
| fix | B | 3 | 409 [376 - 426] | 409 / 426 | 411 [range 50] | 463.7 KiB | 473.5 KiB | 50% | 0.1 / 1.3 | not-run-inprocess |
| locate | B | 3 | 447 [421 - 489] | 447 / 489 | 1142 [range 208] | 6.3 MiB | 6.6 MiB | 7% | 1.2 / 1.5 | n/a |
| bulk | C | 3 | 435 [372 - 556] | 435 / 556 | 3070 [range 150] | 19.8 MiB | 22.5 MiB | 10% | 1.2 / 1.4 | n/a |
| fix | C | 3 | 406 [377 - 414] | 406 / 414 | 407 [range 36] | 463.7 KiB | 473.5 KiB | 100% | 0.1 / 1.3 | not-run-inprocess |
| locate | C | 3 | 410 [402 - 433] | 410 / 433 | 1033 [range 26] | 6.3 MiB | 6.6 MiB | 19% | 1.2 / 1.4 | n/a |

### cilium

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk footprint (cache+spool+journal) | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A | 3 | 33577 [33558 - 34362] | 33577 / 34362 | 36077 [range 791] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A | 3 | 34113 [32206 - 34232] | 34113 / 34232 | 34114 [range 2026] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.2 | pass |
| locate | A | 3 | 34412 [33332 - 36270] | 34412 / 36270 | 34714 [range 2988] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.2 | n/a |
| bulk | B | 3 | 2931 [2847 - 3170] | 2931 / 3170 | 29796 [range 1610] | 207.6 MiB | 234.8 MiB | 9% | 1.2 / 1.4 | n/a |
| fix | B | 3 | 2934 [2873 - 2938] | 2934 / 2938 | 2938 [range 64] | 4.5 MiB | 4.7 MiB | 62% | 0.1 / 1.7 | not-run-inprocess |
| locate | B | 3 | 2986 [2744 - 3040] | 2986 / 3040 | 6032 [range 613] | 19.6 MiB | 20.9 MiB | 2% | 1.2 / 1.4 | n/a |
| bulk | C | 3 | 2897 [2751 - 2918] | 2897 / 2918 | 29232 [range 771] | 207.6 MiB | 234.8 MiB | 9% | 1.2 / 1.4 | n/a |
| fix | C | 3 | 2823 [2674 - 2864] | 2823 / 2864 | 2825 [range 190] | 4.5 MiB | 4.7 MiB | 100% | 0.0 / 2.0 | not-run-inprocess |
| locate | C | 3 | 2956 [2823 - 3135] | 2956 / 3135 | 6062 [range 261] | 19.6 MiB | 20.9 MiB | 5% | 1.2 / 1.4 | n/a |


## Mounted sessions (`mount`)

### agent-sandbox

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk footprint (cache+spool+journal) | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A* | 3 | 2727 [2633 - 2778] | 2727 / 2778 | 2924 [range 124] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A* | 3 | 2587 [2469 - 2720] | 2587 / 2720 | 2587 [range 251] | 19.9 MiB | 19.9 MiB | n/a | 0.0 / 0.1 | pass |
| locate | A* | 3 | 2728 [2634 - 2995] | 2728 / 2995 | 2794 [range 366] | 19.9 MiB | 19.9 MiB | n/a | 0.1 / 0.2 | n/a |
| bulk | B | 3 | 467 [462 - 473] | 467 / 473 | 3575 [range 300] | 19.8 MiB | 22.5 MiB | 4% | 1.3 / 1.7 | n/a |
| fix | B | 3 | 423 [375 - 425] | 423 / 425 | 427 [range 49] | 584.2 KiB | 588.7 KiB | 82% | 0.1 / 1.4 | pass |
| locate | B | 3 | 423 [392 - 430] | 423 / 430 | 1158 [range 3.0] | 6.3 MiB | 6.6 MiB | 2% | 1.3 / 1.6 | n/a |
| bulk | C | 3 | 484 [458 - 517] | 484 / 517 | 3384 [range 156] | 19.8 MiB | 22.5 MiB | 7% | 1.3 / 1.5 | n/a |
| fix | C | 3 | 425 [363 - 453] | 425 / 453 | 427 [range 91] | 584.2 KiB | 588.7 KiB | 84% | 0.1 / 0.3 | pass |
| locate | C | 3 | 434 [401 - 442] | 434 / 442 | 1114 [range 13] | 6.3 MiB | 6.6 MiB | 15% | 1.3 / 1.6 | n/a |

### cilium

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fetched | Disk footprint (cache+spool+journal) | Hit | Read p50 / p90 | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A* | 3 | 33577 [33558 - 34362] | 33577 / 34362 | 36077 [range 791] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.1 | n/a |
| fix | A* | 3 | 34113 [32206 - 34232] | 34113 / 34232 | 34114 [range 2026] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.2 | pass |
| locate | A* | 3 | 34412 [33332 - 36270] | 34412 / 36270 | 34714 [range 2988] | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.2 | n/a |
| bulk | B | 3 | 3522 [3429 - 3541] | 3522 / 3541 | 34488 [range 1501] | 207.6 MiB | 234.9 MiB | 6% | 1.3 / 1.6 | n/a |
| fix | B | 3 | 2961 [2875 - 3281] | 2961 / 3281 | 2966 [range 410] | 20.2 MiB | 20.4 MiB | 82% | 0.1 / 2.4 | pass |
| locate | B | 3 | 3277 [2783 - 3318] | 3277 / 3318 | 6797 [range 1295] | 19.6 MiB | 20.9 MiB | 1% | 1.4 / 1.6 | n/a |
| bulk | C | 3 | 3450 [3361 - 3464] | 3450 / 3464 | 34581 [range 626] | 207.6 MiB | 234.9 MiB | 6% | 1.3 / 1.6 | n/a |
| fix | C | 3 | 3065 [3020 - 3154] | 3065 / 3154 | 3068 [range 135] | 20.2 MiB | 20.4 MiB | 82% | 0.1 / 1.1 | pass |
| locate | C | 3 | 2932 [2860 - 3246] | 2932 / 3246 | 6358 [range 497] | 19.6 MiB | 20.9 MiB | 4% | 1.4 / 1.6 | n/a |


## Audit: CPU profile by subsystem

Flat CPU percentage per subsystem, averaged over the profile repetitions. The mapping is by symbol and the raw `go tool pprof -top` output is saved next to each profile.

| variant | category | flatPercent |
| --- | --- | --- |
| A | cache | 0.20 |
| A | syscall-io | 79.71 |
| A | sha256 | 4.00 |
| A | other | 3.98 |
| A | copy | 0.53 |
| A | dir-walk | 0.14 |
| A | gc | 1.26 |
| A | json | 0.40 |
| B | syscall-io | 63.86 |
| B | json | 1.73 |
| B | copy | 2.62 |
| B | gc | 2.19 |
| B | vfs | 0.42 |
| B | dir-walk | 0.28 |
| B | sha256 | 3.78 |
| B | other | 11.20 |
| B | policy | 0.28 |
| B | cache | 0.28 |

## Audit: prefetch concurrency sweep

Variant C with different prefetch worker counts, against the B baseline, in both ascending (`fwd`) and descending (`rev`) order. Same trace, same cache quota, model learned before each measured session.

| variant | pass | workers | sessionMs | firstReadUs | readP50Us | readP90Us | hitRatio | prefetchBytes | prefetchFiles | prefetchDropped | planFiles | fetchedObjects | rchar | wchar | readBytes | writeBytes | syscr | syscw |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| B | base | 0 | 29896 | 2786989 | 1212 | 1466 | 0.0897 | 0 | 0 | 0 | 0 | 45956 | 217747246 | 246379322 | 0 | 246378490 | 92113 | 46563 |
| C | fwd | 1 | 29784 | 3270534 | 1182 | 1445 | 0.0921 | 146228 | 64 | 192 | 256 | 45956 | 247590136 | 247501646 | 0 | 247501070 | 92526 | 46534 |
| C | fwd | 2 | 29011 | 2798196 | 1182 | 1378 | 0.0925 | 146228 | 64 | 192 | 256 | 45956 | 247590255 | 247501041 | 0 | 247500193 | 92559 | 46570 |
| C | fwd | 4 | 29600 | 2836661 | 1201 | 1406 | 0.0925 | 146253 | 65 | 191 | 256 | 45956 | 247590052 | 247500740 | 0 | 247500020 | 92544 | 46556 |
| C | rev | 4 | 30575 | 2729785 | 1231 | 1565 | 0.0925 | 146228 | 64 | 192 | 256 | 45956 | 247590350 | 247501108 | 0 | 247500372 | 92547 | 46559 |
| C | rev | 2 | 29541 | 3011910 | 1182 | 1440 | 0.0925 | 146972 | 65 | 191 | 256 | 45956 | 247590262 | 247500965 | 0 | 247499885 | 92588 | 46605 |
| C | rev | 1 | 29458 | 2842979 | 1191 | 1402 | 0.0923 | 146228 | 64 | 192 | 256 | 45956 | 247590088 | 247501105 | 0 | 247500249 | 92561 | 46573 |

## Audit: L2 checksum cost

One B session with `VerifyDiskRead` on and one with it off. `l2Hits` is the number of reads that paid the checksum.

| variant | l2Hits | sessionMs | readP50Us | hitRatio |
| --- | --- | --- | --- | --- |
| verify-on | 0 | 29896 | 1212 | 0.0897 |
| verify-off | 0 | 29231 | 1184 | 0.0897 |

## Audit: access-session close

Session time stops before the access session closes. C folds its journal into the model in `Close`, so `foldMs` is work C pays that the session column does not show. `journalBytes` is the journal both B and C write during the session.

| variant | sessionMs | foldMs | journalBytes | hitRatio | planFiles | fetchedObjects |
| --- | --- | --- | --- | --- | --- | --- |
| B | 29356 | 0 | 28579958 | 0.0897 | 0 | 45956 |
| C | 29437 | 288 | 28578323 | 0.0925 | 256 | 45956 |

## Audit: scan summary

| repo | variant | rep | sessionMs | firstReadUs | restoreMs | reads | ops | bytesFetched | bytesRequested | fetchedObjects | readP50Us | readP90Us | hitRatio | diskPeakBytes | rchar | wchar | readBytes | writeBytes | syscr | syscw |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| cilium | A | 1 | 37208 | 35047247 | 34463 | 22677 | 47832 | 212684737 | 212684737 | 0 | 63 | 87 | 0.0000 | 212685178 | 430433051 | 212705237 | 0 | 212705237 | 114707 | 21540 |
| cilium | A | 2 | 37189 | 34914105 | 34265 | 22677 | 47832 | 212684737 | 212684737 | 0 | 68 | 88 | 0.0000 | 212685178 | 430433142 | 212706379 | 0 | 212706379 | 114708 | 21544 |
| cilium | B | 1 | 29497 | 3039198 | 0 | 22677 | 47832 | 217659569 | 212684737 | 45956 | 1184 | 1435 | 0.0897 | 217659569 | 217749398 | 246335423 | 0 | 246334319 | 92159 | 46712 |
| cilium | B | 2 | 30040 | 2997055 | 0 | 22677 | 47832 | 217659569 | 212684737 | 45956 | 1188 | 1521 | 0.0897 | 217659569 | 217748832 | 246332182 | 0 | 246331694 | 92082 | 46618 |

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
