# Workspace VFS benchmark

Started: 2026-12-18T06:10:10Z

Workload agent-sandbox: 2086 files, 588 directories, 20715934 bytes (scale 1.00, 1 repetitions)

Snapshot `9283fc97aac090c3132b805e43039d16a16c6c8c9b111eac12f8f6c7ec6895c4`: built in 3746 ms, 4654 new objects, 20552059 new bytes, 106 reused objects, 737651 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 52 | 46 | 113754 | 0.00 |
| T2 | 1 | 2703 | 2610 | 20715934 | 0.00 |
| T3 | 1 | 203 | 203 | 788380 | 0.00 |
| T3 | 2 | 203 | 202 | 825566 | 0.66 |
| T3 | 3 | 203 | 202 | 815408 | 0.68 |
| T3 | 4 | 203 | 202 | 795432 | 0.70 |
| T3 | 5 | 203 | 202 | 783841 | 0.62 |

| variant | trace | session | reps | first read µs (median [min, max]) | session ms | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted | auto |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| A | T1 | 1 | 1 | 3181595 [3181595, 3181595] | 3190 [3190, 3190] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T2 | 1 | 1 | 3274711 [3274711, 3274711] | 3437 [3437, 3437] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 1 | 1 | 2288716 [2288716, 2288716] | 2311 [2311, 2311] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 2 | 1 | 2697149 [2697149, 2697149] | 2718 [2718, 2718] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 3 | 1 | 2366634 [2366634, 2366634] | 2400 [2400, 2400] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 4 | 1 | 2804876 [2804876, 2804876] | 2836 [2836, 2836] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 5 | 1 | 3307348 [3307348, 3307348] | 3339 [3339, 3339] | 20715934 [20715934, 20715934] | 20715951 [20715951, 20715951] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T1 | 1 | 1 | 2388 [2388, 2388] | 642 [642, 642] | 907059 [907059, 907059] | 907059 [907059, 907059] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T2 | 1 | 1 | 4052 [4052, 4052] | 4383 [4383, 4383] | 20552013 [20552013, 20552013] | 20552013 [20552013, 20552013] | 0.067 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 1 | 1 | 2934 [2934, 2934] | 975 [975, 975] | 3588752 [3588752, 3588752] | 3588752 [3588752, 3588752] | 0.010 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 2 | 1 | 632 [632, 632] | 406 [406, 406] | 948976 [948976, 948976] | 4537728 [4537728, 4537728] | 0.675 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 3 | 1 | 1718 [1718, 1718] | 388 [388, 388] | 481825 [481825, 481825] | 5019553 [5019553, 5019553] | 0.783 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 4 | 1 | 2466 [2466, 2466] | 402 [402, 402] | 122618 [122618, 122618] | 5142171 [5142171, 5142171] | 0.882 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 5 | 1 | 2694 [2694, 2694] | 413 [413, 413] | 156142 [156142, 156142] | 5298313 [5298313, 5298313] | 0.862 | 0 [0, 0] | 0 [0, 0] | - |
| C | T1 | 1 | 1 | 2991 [2991, 2991] | 612 [612, 612] | 907059 [907059, 907059] | 907059 [907059, 907059] | 0.696 | 434452 [434452, 434452] | 0 [0, 0] | - |
| C | T2 | 1 | 1 | 8115 [8115, 8115] | 3982 [3982, 3982] | 20552013 [20552013, 20552013] | 20552013 [20552013, 20552013] | 0.096 | 498553 [498553, 498553] | 0 [0, 0] | - |
| C | T3 | 4 | 1 | 2777 [2777, 2777] | 348 [348, 348] | 122618 [122618, 122618] | 5142171 [5142171, 5142171] | 0.882 | 1750805 [1750805, 1750805] | 163423 [163423, 163423] | - |
| C | T3 | 5 | 1 | 3347 [3347, 3347] | 349 [349, 349] | 156142 [156142, 156142] | 5298313 [5298313, 5298313] | 0.862 | 592156 [592156, 592156] | 189766 [189766, 189766] | - |
| auto | T1 | 1 | 1 | 3322302 [3322302, 3322302] | 4049 [4049, 4049] | 20552059 [20552059, 20552059] | 20552059 [20552059, 20552059] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T2 | 1 | 1 | 5142 [5142, 5142] | 3892 [3892, 3892] | 20552013 [20552013, 20552013] | 20552013 [20552013, 20552013] | 0.067 | 0 [0, 0] | 0 [0, 0] | B |
| auto | T3 | 1 | 1 | 2474 [2474, 2474] | 787 [787, 787] | 3588752 [3588752, 3588752] | 3588752 [3588752, 3588752] | 0.010 | 0 [0, 0] | 0 [0, 0] | B |
| auto | T3 | 2 | 1 | 1222 [1222, 1222] | 333 [333, 333] | 948976 [948976, 948976] | 4537728 [4537728, 4537728] | 0.675 | 0 [0, 0] | 0 [0, 0] | B |
| auto | T3 | 3 | 1 | 450 [450, 450] | 308 [308, 308] | 481825 [481825, 481825] | 5019553 [5019553, 5019553] | 0.783 | 0 [0, 0] | 0 [0, 0] | B |
| auto | T3 | 4 | 1 | 901 [901, 901] | 268 [268, 268] | 122618 [122618, 122618] | 5142171 [5142171, 5142171] | 0.882 | 0 [0, 0] | 0 [0, 0] | B |
| auto | T3 | 5 | 1 | 544 [544, 544] | 280 [280, 280] | 156142 [156142, 156142] | 5298313 [5298313, 5298313] | 0.862 | 0 [0, 0] | 0 [0, 0] | B |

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
/tmp/sandbox-workspace-vfs bench --work /workspace/realbench/agent-sandbox --source /workspace/repos/agent-sandbox --name agent-sandbox --repeats 1 --trace all --auto --out /workspace/realbench/agent-sandbox/report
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
