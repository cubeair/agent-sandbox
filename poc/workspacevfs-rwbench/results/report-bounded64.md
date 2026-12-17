# Workspace VFS real-world benchmark (final3-bounded64)

Generated 2026-12-17T18:05:56Z by `rwbench-1`.

## Environment

- Go: go1.27.4, CPUs: 5, GOMAXPROCS: 4
- Repetitions per group: 3; cache quota: 64.0 MiB; memory cache: 64.0 MiB; prefetch workers: 2
- Page cache dropped between repetitions: false
- Command: `/workspace/wsvfs-rw/bin/rwbench run --repo-root /tmp/vfs-final --data /workspace/wsvfs-rw --results /workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results --run-id final3-bounded64 --repos cilium --classes bulk --variants A,B,C --modes proc --reps 3 --cache-bytes 67108864 --memory-bytes 67108864`

## Repositories

| Repository | Kind | Commit | Files | Bytes | Snapshot | Snapshot build (ms, median of reps) |
| --- | --- | --- | ---: | ---: | --- | ---: |
| agent-sandbox | medium | `92f7e358dcd5` | 2110 | 19.9 MiB | `dbf5c62ef568` (4705 objects) | 2762 |
| cilium | large | `274205f001bb` | 21456 | 202.8 MiB | `8ab37721bbcc` (45957 objects) | 29479 |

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
- `disk footprint` is the cache L2 peak plus the spool plus this session's access journal. Variant B runs the policy off, and an off policy writes no journal, so B's footprint is cache plus spool. Variant C records a journal and its footprint includes the measured journal size. A has no cache and no journal, so its footprint is the restored tree.
- `fold` is the access-session close, which runs after `session` stops. C folds its journal into the access model there.
- `plan files` is the number of files the adaptive policy planned for prefetch. B runs the policy off and reports 0.
- `dir loads` counts the directory tree objects the volume decoded during the session. The volume decodes a directory when a session first lists it. A restores a directory tree instead, so it has no such counter and reports n/a.
- Every measured session starts with an empty L1 and L2 cache. C learns in two unmeasured sessions whose caches are deleted.
- Traces are closed-loop: the recorded timestamps are agent think time and are not slept through, so session time measures storage work.

## In-process sessions (`proc`)

### cilium

| Class | Variant | n | Cold start -> first read (ms) | First-read p50 / p90 (ms) | Session (ms) | Fold (ms) | Fetched | Disk footprint (cache+spool+journal) | Hit | Read p50 / p90 | Plan files | Dir loads | Task |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| bulk | A | 3 | 30186 [29116 - 33918] | 30186 / 33918 | 32646 [range 5213] | n/a | 202.8 MiB | 202.8 MiB | n/a | 0.1 / 0.1 | n/a | n/a | n/a |
| bulk | B | 3 | 3182 [2531 - 3239] | 3182 / 3239 | 36982 [range 3624] | 0 | 207.7 MiB | 64.0 MiB | 9% | 1.1 / 2.0 | 0 | 4705 | n/a |
| bulk | C | 3 | 2408 [2261 - 2578] | 2408 / 2578 | 46311 [range 2744] | 33 | 207.7 MiB | 67.3 MiB | 9% | 1.1 / 2.8 | 256 | 4705 | n/a |


## Mounted sessions (`mount`)


## Audit: CPU profile by subsystem

Flat CPU percentage per subsystem, averaged over the profile repetitions. The mapping is by symbol and the raw `go tool pprof -top` output is saved next to each profile.

| variant | category | flatPercent |
| --- | --- | --- |
| A | other | 4.28 |
| A | gc | 0.91 |
| A | copy | 0.91 |
| A | json | 0.64 |
| A | vfs | 0.14 |
| A | syscall-io | 78.17 |
| A | dir-walk | 0.35 |
| A | sha256 | 4.63 |
| B | vfs | 0.46 |
| B | syscall-io | 75.55 |
| B | sha256 | 4.44 |
| B | copy | 0.96 |
| B | dir-walk | 0.75 |
| B | json | 0.40 |
| B | gc | 1.40 |
| B | cache | 0.23 |
| B | other | 4.17 |

## Audit: prefetch concurrency sweep

Variant C with different prefetch worker counts, against the B baseline, in both ascending (`fwd`) and descending (`rev`) order. Same trace, same cache quota, model learned before each measured session.

| variant | pass | workers | sessionMs | firstReadUs | readP50Us | readP90Us | hitRatio | prefetchBytes | prefetchFiles | prefetchDropped | planFiles | fetchedObjects | rchar | wchar | readBytes | writeBytes | syscr | syscw |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| B | base | 0 | 24662 | 2718898 | 1005 | 1167 | 0.0897 | 0 | 0 | 0 | 0 | 45955 | 217745454 | 217659015 | 0 | 217658703 | 92017 | 45994 |
| C | fwd | 1 | 25750 | 2763295 | 1031 | 1262 | 0.0925 | 146228 | 64 | 192 | 256 | 45955 | 218610282 | 222018693 | 0 | 222018333 | 92027 | 46070 |
| C | fwd | 2 | 24604 | 2451770 | 1000 | 1209 | 0.0925 | 147286 | 65 | 191 | 256 | 45955 | 218610354 | 222018685 | 0 | 222018253 | 92036 | 46080 |
| C | fwd | 4 | 26791 | 2578470 | 1078 | 1403 | 0.0925 | 154532 | 65 | 191 | 256 | 45955 | 218610362 | 222018693 | 0 | 222018253 | 92037 | 46080 |
| C | rev | 4 | 25823 | 2545087 | 1044 | 1351 | 0.0925 | 155194 | 65 | 191 | 256 | 45955 | 218610274 | 222018605 | 0 | 222018253 | 92026 | 46070 |
| C | rev | 2 | 24847 | 2675261 | 1012 | 1219 | 0.0925 | 146567 | 65 | 191 | 256 | 45955 | 218610419 | 222018750 | 0 | 222018254 | 92044 | 46089 |
| C | rev | 1 | 25843 | 2643600 | 1035 | 1350 | 0.0925 | 146228 | 64 | 192 | 256 | 45955 | 218610443 | 222018853 | 0 | 222018333 | 92047 | 46090 |

## Audit: L2 checksum cost

One B session with `VerifyDiskRead` on and one with it off. `l2Hits` is the number of reads that paid the checksum.

| variant | l2Hits | sessionMs | readP50Us | hitRatio |
| --- | --- | --- | --- | --- |
| verify-on | 0 | 24662 | 1005 | 0.0897 |
| verify-off | 0 | 26565 | 1041 | 0.0897 |

## Audit: access-session close

Session time stops before the access session closes. C folds its journal into the model in `Close`, so `foldMs` is work C pays that the session column does not show. `journalBytes` is the journal both B and C write during the session.

| variant | sessionMs | foldMs | journalBytes | hitRatio | planFiles | fetchedObjects |
| --- | --- | --- | --- | --- | --- | --- |
| B | 27433 | 0 | 0 | 0.0897 | 0 | 45955 |
| C | 24868 | 41 | 3494155 | 0.0925 | 256 | 45955 |

## Audit: scan summary

| repo | variant | rep | sessionMs | firstReadUs | restoreMs | reads | ops | bytesFetched | bytesRequested | fetchedObjects | readP50Us | readP90Us | hitRatio | diskPeakBytes | rchar | wchar | readBytes | writeBytes | syscr | syscw |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| cilium | A | 1 | 32101 | 30168551 | 29587 | 22677 | 47832 | 212684737 | 212684737 | 0 | 57 | 77 | 0.0000 | 212685178 | 430432486 | 212706650 | 0 | 212706650 | 114670 | 21546 |
| cilium | A | 2 | 31707 | 29575052 | 29015 | 22677 | 47832 | 212684737 | 212684737 | 0 | 64 | 81 | 0.0000 | 212685178 | 430432610 | 212705647 | 0 | 212705647 | 114670 | 21541 |
| cilium | B | 1 | 27842 | 2554726 | 0 | 22677 | 47832 | 217658703 | 212684737 | 45955 | 1178 | 1343 | 0.0897 | 217658703 | 217747489 | 217678427 | 0 | 217677899 | 92055 | 46101 |
| cilium | B | 2 | 25965 | 2953936 | 0 | 22677 | 47832 | 217658703 | 212684737 | 45955 | 1042 | 1245 | 0.0897 | 217658703 | 217747260 | 217677855 | 0 | 217677559 | 92026 | 46071 |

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
