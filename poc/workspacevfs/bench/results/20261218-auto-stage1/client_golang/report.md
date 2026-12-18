# Workspace VFS benchmark

Started: 2026-12-18T06:09:05Z

Workload client_golang: 219 files, 54 directories, 2922712 bytes (scale 1.00, 1 repetitions)

Snapshot `3c154acafc5c2d3db0e2f48b5bedb738722b7d92c8d8e857532fe40bb268f020`: built in 419 ms, 492 new objects, 2998527 new bytes, 0 reused objects, 75815 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 15 | 9 | 11548 | 0.00 |
| T2 | 1 | 277 | 260 | 2922712 | 0.00 |
| T3 | 1 | 203 | 200 | 854219 | 0.00 |
| T3 | 2 | 203 | 200 | 849478 | 0.91 |
| T3 | 3 | 203 | 200 | 852526 | 0.92 |
| T3 | 4 | 203 | 200 | 863521 | 0.91 |
| T3 | 5 | 203 | 200 | 858682 | 0.91 |

| variant | trace | session | reps | first read µs (median [min, max]) | session ms | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted | auto |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| A | T1 | 1 | 1 | 277983 [277983, 277983] | 278 [278, 278] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T2 | 1 | 1 | 288778 [288778, 288778] | 311 [311, 311] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 1 | 1 | 291041 [291041, 291041] | 310 [310, 310] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 2 | 1 | 267840 [267840, 267840] | 285 [285, 285] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 3 | 1 | 282453 [282453, 282453] | 298 [298, 298] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 4 | 1 | 262138 [262138, 262138] | 278 [278, 278] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 5 | 1 | 248475 [248475, 248475] | 263 [263, 263] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T1 | 1 | 1 | 2839 [2839, 2839] | 82 [82, 82] | 59997 [59997, 59997] | 59997 [59997, 59997] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T2 | 1 | 1 | 3694 [3694, 3694] | 501 [501, 501] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 0.072 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 1 | 1 | 3610 [3610, 3610] | 518 [518, 518] | 2778155 [2778155, 2778155] | 2778155 [2778155, 2778155] | 0.015 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 2 | 1 | 773 [773, 773] | 185 [185, 185] | 207260 [207260, 207260] | 2985415 [2985415, 2985415] | 0.911 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 3 | 1 | 365 [365, 365] | 171 [171, 171] | 0 [0, 0] | 2985415 [2985415, 2985415] | 1.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 4 | 1 | 580 [580, 580] | 197 [197, 197] | 13112 [13112, 13112] | 2998527 [2998527, 2998527] | 0.995 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 5 | 1 | 865 [865, 865] | 176 [176, 176] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | - |
| C | T1 | 1 | 1 | 3128 [3128, 3128] | 101 [101, 101] | 59997 [59997, 59997] | 59997 [59997, 59997] | 0.889 | 11548 [11548, 11548] | 0 [0, 0] | - |
| C | T2 | 1 | 1 | 3833 [3833, 3833] | 461 [461, 461] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 0.284 | 292208 [292208, 292208] | 0 [0, 0] | - |
| C | T3 | 4 | 1 | 1857 [1857, 1857] | 189 [189, 189] | 13112 [13112, 13112] | 2998527 [2998527, 2998527] | 0.995 | 292250 [292250, 292250] | 8811 [8811, 8811] | - |
| C | T3 | 5 | 1 | 1547 [1547, 1547] | 200 [200, 200] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 292247 [292247, 292247] | 8890 [8890, 8890] | - |
| auto | T1 | 1 | 1 | 414324 [414324, 414324] | 540 [540, 540] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T2 | 1 | 1 | 343161 [343161, 343161] | 438 [438, 438] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 1 | 1 | 387625 [387625, 387625] | 482 [482, 482] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 2 | 1 | 70176 [70176, 70176] | 160 [160, 160] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 3 | 1 | 46844 [46844, 46844] | 150 [150, 150] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 4 | 1 | 47683 [47683, 47683] | 133 [133, 133] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 5 | 1 | 59690 [59690, 59690] | 177 [177, 177] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |

Medians are over the repetitions; the bracket holds [min, max]. Bytes fetched counts bytes that came from the snapshot store after cache deduplication; a full restore fetches the whole snapshot once.

## Environment

- cacheBytes: 536870912
- cpus: 5
- goVersion: go1.27.4
- goarch: amd64
- gomaxprocs: 4
- goos: linux
- memoryBytes: 268435456

## Commands

```text
/tmp/sandbox-workspace-vfs bench --work /workspace/realbench/client_golang --source /workspace/repos/client_golang --name client_golang --repeats 1 --trace all --auto --out /workspace/realbench/client_golang/report
```

## Notes

- A restores the whole snapshot before its first read, so its first-read latency includes the restore.
- Disk peak samples the cache and spool every 100 ms; for A it is the size of the restored tree.
- T3 sessions 1-3 of C are learning sessions and are excluded from the summary.
- C on T1 and T2 starts from one unmeasured warm-up session with a separate cache, so the model effect is not mixed with cache reuse.
- Cache quotas and budgets are per variant and repetition; the store and the source tree are shared.
- auto decides from manifest bytes, file count, directory count, and an EWMA of the session read share; it never sees paths, names, or trace contents.
- An auto A session prefetches under the cache quota with an 8 s deadline. A timeout or failure falls back to on-demand reads and is reported, not retried.
- auto shares the persistent cache between its sessions, so a warm in one session can serve the next one.
