# Workspace VFS benchmark

Started: 2026-12-18T06:45:06Z

Workload client_golang: 219 files, 54 directories, 2922712 bytes (scale 1.00, 1 repetitions)

Snapshot `ed9748aac83761a7cbf6a53549a7a318f1368fb70f441f32dc178a22f3c0bc3e`: built in 450 ms, 492 new objects, 2998527 new bytes, 0 reused objects, 75815 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 15 | 9 | 11548 | 0.00 |
| T2 | 1 | 277 | 260 | 2922712 | 0.00 |
| T3 | 1 | 203 | 200 | 854219 | 0.00 |
| T3 | 2 | 203 | 200 | 849478 | 0.91 |
| T3 | 3 | 203 | 200 | 852526 | 0.92 |
| T3 | 4 | 203 | 200 | 863521 | 0.91 |
| T3 | 5 | 203 | 200 | 858682 | 0.91 |

| variant | trace | session | reps | first read µs (median [min, max]) | session ms | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted | auto | bundle objects |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| A | T1 | 1 | 1 | 300435 [300435, 300435] | 301 [301, 301] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T2 | 1 | 1 | 334604 [334604, 334604] | 358 [358, 358] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 1 | 1 | 326564 [326564, 326564] | 345 [345, 345] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 2 | 1 | 298771 [298771, 298771] | 322 [322, 322] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 3 | 1 | 302035 [302035, 302035] | 318 [318, 318] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 4 | 1 | 244999 [244999, 244999] | 260 [260, 260] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 5 | 1 | 252990 [252990, 252990] | 270 [270, 270] | 2922712 [2922712, 2922712] | 2922712 [2922712, 2922712] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T1 | 1 | 1 | 2775 [2775, 2775] | 76 [76, 76] | 59997 [59997, 59997] | 59997 [59997, 59997] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T2 | 1 | 1 | 3231 [3231, 3231] | 447 [447, 447] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 0.072 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 1 | 1 | 2312 [2312, 2312] | 432 [432, 432] | 2778155 [2778155, 2778155] | 2778155 [2778155, 2778155] | 0.015 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 2 | 1 | 950 [950, 950] | 209 [209, 209] | 207260 [207260, 207260] | 2985415 [2985415, 2985415] | 0.911 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 3 | 1 | 533 [533, 533] | 146 [146, 146] | 0 [0, 0] | 2985415 [2985415, 2985415] | 1.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 4 | 1 | 380 [380, 380] | 161 [161, 161] | 13112 [13112, 13112] | 2998527 [2998527, 2998527] | 0.995 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 5 | 1 | 835 [835, 835] | 193 [193, 193] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| C | T1 | 1 | 1 | 2537 [2537, 2537] | 93 [93, 93] | 59997 [59997, 59997] | 59997 [59997, 59997] | 0.889 | 11548 [11548, 11548] | 0 [0, 0] | - | - |
| C | T2 | 1 | 1 | 3859 [3859, 3859] | 554 [554, 554] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 0.284 | 292208 [292208, 292208] | 0 [0, 0] | - | - |
| C | T3 | 4 | 1 | 3266 [3266, 3266] | 231 [231, 231] | 13112 [13112, 13112] | 2998527 [2998527, 2998527] | 0.995 | 292250 [292250, 292250] | 8811 [8811, 8811] | - | - |
| C | T3 | 5 | 1 | 2732 [2732, 2732] | 221 [221, 221] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 292247 [292247, 292247] | 8890 [8890, 8890] | - | - |
| auto | T1 | 1 | 1 | 3198 [3198, 3198] | 125 [125, 125] | 59997 [59997, 59997] | 59997 [59997, 59997] | 0.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T2 | 1 | 1 | 406266 [406266, 406266] | 580 [580, 580] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A | - |
| auto | T3 | 1 | 1 | 390173 [390173, 390173] | 523 [523, 523] | 2998527 [2998527, 2998527] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | A | - |
| auto | T3 | 2 | 1 | 582 [582, 582] | 231 [231, 231] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 3 | 1 | 503 [503, 503] | 178 [178, 178] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 4 | 1 | 1418 [1418, 1418] | 278 [278, 278] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 5 | 1 | 1049 [1049, 1049] | 182 [182, 182] | 0 [0, 0] | 2998527 [2998527, 2998527] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |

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
/tmp/swvfs3 bench --work /workspace/rb5/client_golang --source /workspace/repos/client_golang --name client_golang --repeats 1 --trace all --auto --out /workspace/rb5/client_golang/report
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
