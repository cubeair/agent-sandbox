# Workspace VFS benchmark

Started: 2026-12-18T06:07:23Z

Workload W2: 41 files, 45 directories, 10919627 bytes (scale 0.20, 1 repetitions)

Snapshot `5c6193970c11056635a0a2942ef13be9c5bd17806b183f52236d55b8efb10faf`: built in 221 ms, 137 new objects, 10941188 new bytes, 0 reused objects, 21561 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 12 | 6 | 24576 | 0.00 |
| T2 | 1 | 235 | 82 | 10919627 | 0.00 |
| T3 | 1 | 44 | 41 | 341547 | 0.00 |
| T3 | 2 | 44 | 41 | 341547 | 1.00 |
| T3 | 3 | 44 | 41 | 341547 | 1.00 |
| T3 | 4 | 44 | 41 | 341547 | 1.00 |
| T3 | 5 | 44 | 41 | 341547 | 1.00 |

| variant | trace | session | reps | first read µs (median [min, max]) | session ms | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted | auto |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| A | T1 | 1 | 1 | 115057 [115057, 115057] | 115 [115, 115] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T2 | 1 | 1 | 98972 [98972, 98972] | 109 [109, 109] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 1 | 1 | 83351 [83351, 83351] | 86 [86, 86] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 2 | 1 | 100118 [100118, 100118] | 104 [104, 104] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 3 | 1 | 102329 [102329, 102329] | 106 [106, 106] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 4 | 1 | 103941 [103941, 103941] | 107 [107, 107] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| A | T3 | 5 | 1 | 125852 [125852, 125852] | 129 [129, 129] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T1 | 1 | 1 | 5543 [5543, 5543] | 63 [63, 63] | 1157434 [1157434, 1157434] | 1157434 [1157434, 1157434] | 0.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T2 | 1 | 1 | 5554 [5554, 5554] | 175 [175, 175] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 0.742 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 1 | 1 | 4657 [4657, 4657] | 156 [156, 156] | 2972011 [2972011, 2972011] | 2972011 [2972011, 2972011] | 0.045 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 2 | 1 | 1921 [1921, 1921] | 67 [67, 67] | 0 [0, 0] | 2972011 [2972011, 2972011] | 1.000 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 3 | 1 | 2107 [2107, 2107] | 71 [71, 71] | 1048576 [1048576, 1048576] | 4020587 [4020587, 4020587] | 0.977 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 4 | 1 | 2054 [2054, 2054] | 71 [71, 71] | 1048576 [1048576, 1048576] | 5069163 [5069163, 5069163] | 0.977 | 0 [0, 0] | 0 [0, 0] | - |
| B | T3 | 5 | 1 | 2347 [2347, 2347] | 74 [74, 74] | 629145 [629145, 629145] | 5698308 [5698308, 5698308] | 0.977 | 0 [0, 0] | 0 [0, 0] | - |
| C | T1 | 1 | 1 | 5987 [5987, 5987] | 75 [75, 75] | 1157434 [1157434, 1157434] | 1157434 [1157434, 1157434] | 0.833 | 91905 [91905, 91905] | 0 [0, 0] | - |
| C | T2 | 1 | 1 | 5958 [5958, 5958] | 130 [130, 130] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 0.948 | 853298 [853298, 853298] | 0 [0, 0] | - |
| C | T3 | 4 | 1 | 2525 [2525, 2525] | 70 [70, 70] | 1048576 [1048576, 1048576] | 5069163 [5069163, 5069163] | 0.977 | 853298 [853298, 853298] | 0 [0, 0] | - |
| C | T3 | 5 | 1 | 2787 [2787, 2787] | 82 [82, 82] | 629145 [629145, 629145] | 5698308 [5698308, 5698308] | 0.977 | 853298 [853298, 853298] | 0 [0, 0] | - |
| auto | T1 | 1 | 1 | 123397 [123397, 123397] | 194 [194, 194] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T2 | 1 | 1 | 120699 [120699, 120699] | 195 [195, 195] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 1 | 1 | 87846 [87846, 87846] | 148 [148, 148] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 2 | 1 | 23973 [23973, 23973] | 54 [54, 54] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 3 | 1 | 21074 [21074, 21074] | 48 [48, 48] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 4 | 1 | 19985 [19985, 19985] | 56 [56, 56] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |
| auto | T3 | 5 | 1 | 22766 [22766, 22766] | 57 [57, 57] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A |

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
/tmp/sandbox-workspace-vfs bench --work /workspace/wsvfs-stage1 --workload all --trace all --repeats 1 --scale 0.2 --auto --out /workspace/wsvfs-stage1/report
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
