# Workspace VFS benchmark

Started: 2026-12-18T06:43:30Z

Workload agent-sandbox: 2086 files, 588 directories, 20715934 bytes (scale 1.00, 1 repetitions)

Snapshot `51bfb68c502c6876a4b2999742d1ef57c6a35e5e2a00c5aafd277b06016b2684`: built in 3023 ms, 4654 new objects, 20552059 new bytes, 106 reused objects, 737651 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 52 | 46 | 113754 | 0.00 |
| T2 | 1 | 2703 | 2610 | 20715934 | 0.00 |
| T3 | 1 | 203 | 203 | 788380 | 0.00 |
| T3 | 2 | 203 | 202 | 825566 | 0.66 |
| T3 | 3 | 203 | 202 | 815408 | 0.68 |
| T3 | 4 | 203 | 202 | 795432 | 0.70 |
| T3 | 5 | 203 | 202 | 783841 | 0.62 |

| variant | trace | session | reps | first read µs (median [min, max]) | session ms | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted | auto | bundle objects |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| A | T1 | 1 | 1 | 2742342 [2742342, 2742342] | 2749 [2749, 2749] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T2 | 1 | 1 | 3204064 [3204064, 3204064] | 3395 [3395, 3395] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 1 | 1 | 3077815 [3077815, 3077815] | 3105 [3105, 3105] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 2 | 1 | 3059085 [3059085, 3059085] | 3086 [3086, 3086] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 3 | 1 | 3228668 [3228668, 3228668] | 3264 [3264, 3264] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 4 | 1 | 3077299 [3077299, 3077299] | 3128 [3128, 3128] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 5 | 1 | 3305265 [3305265, 3305265] | 3339 [3339, 3339] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T1 | 1 | 1 | 2421 [2421, 2421] | 622 [622, 622] | 907059 [907059, 907059] | 907059 [907059, 907059] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T2 | 1 | 1 | 8954 [8954, 8954] | 3815 [3815, 3815] | 20552013 [20552013, 20552013] | 20552013 [20552013, 20552013] | 0.067 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 1 | 1 | 1816 [1816, 1816] | 711 [711, 711] | 3588752 [3588752, 3588752] | 3588752 [3588752, 3588752] | 0.010 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 2 | 1 | 636 [636, 636] | 320 [320, 320] | 948976 [948976, 948976] | 4537728 [4537728, 4537728] | 0.675 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 3 | 1 | 1238 [1238, 1238] | 363 [363, 363] | 481825 [481825, 481825] | 5019553 [5019553, 5019553] | 0.783 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 4 | 1 | 637 [637, 637] | 312 [312, 312] | 122618 [122618, 122618] | 5142171 [5142171, 5142171] | 0.882 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 5 | 1 | 1210 [1210, 1210] | 274 [274, 274] | 156142 [156142, 156142] | 5298313 [5298313, 5298313] | 0.862 | 0 [0, 0] | 0 [0, 0] | - | - |
| C | T1 | 1 | 1 | 2690 [2690, 2690] | 611 [611, 611] | 907059 [907059, 907059] | 907059 [907059, 907059] | 0.674 | 434452 [434452, 434452] | 0 [0, 0] | - | - |
| C | T2 | 1 | 1 | 9551 [9551, 9551] | 4072 [4072, 4072] | 20552013 [20552013, 20552013] | 20552013 [20552013, 20552013] | 0.096 | 520320 [520320, 520320] | 0 [0, 0] | - | - |
| C | T3 | 4 | 1 | 2762 [2762, 2762] | 310 [310, 310] | 122618 [122618, 122618] | 5142171 [5142171, 5142171] | 0.882 | 1750805 [1750805, 1750805] | 163423 [163423, 163423] | - | - |
| C | T3 | 5 | 1 | 2949 [2949, 2949] | 401 [401, 401] | 156142 [156142, 156142] | 5298313 [5298313, 5298313] | 0.862 | 592156 [592156, 592156] | 189766 [189766, 189766] | - | - |
| auto | T1 | 1 | 1 | 2049 [2049, 2049] | 654 [654, 654] | 907059 [907059, 907059] | 907059 [907059, 907059] | 0.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T2 | 1 | 1 | 4136 [4136, 4136] | 4267 [4267, 4267] | 20552013 [20552013, 20552013] | 20552013 [20552013, 20552013] | 0.067 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 1 | 1 | 2790 [2790, 2790] | 886 [886, 886] | 3588752 [3588752, 3588752] | 3588752 [3588752, 3588752] | 0.010 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 2 | 1 | 580 [580, 580] | 373 [373, 373] | 948976 [948976, 948976] | 4537728 [4537728, 4537728] | 0.675 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 3 | 1 | 904 [904, 904] | 396 [396, 396] | 481825 [481825, 481825] | 5019553 [5019553, 5019553] | 0.783 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 4 | 1 | 659 [659, 659] | 332 [332, 332] | 122618 [122618, 122618] | 5142171 [5142171, 5142171] | 0.882 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 5 | 1 | 2868 [2868, 2868] | 355 [355, 355] | 156142 [156142, 156142] | 5298313 [5298313, 5298313] | 0.862 | 0 [0, 0] | 0 [0, 0] | B | - |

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
/tmp/swvfs3 bench --work /workspace/rb3/agent-sandbox --source /workspace/repos/agent-sandbox --name agent-sandbox --repeats 1 --trace all --auto --out /workspace/rb3/agent-sandbox/report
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
