# Workspace VFS benchmark

Started: 2026-12-18T06:42:11Z

Workload W2: 41 files, 45 directories, 10919627 bytes (scale 0.20, 1 repetitions)

Snapshot `6af90139e9e9882e5b0ee24e3161cd4a38753187b15a407e0d9f4e508b52260d`: built in 127 ms, 137 new objects, 10941188 new bytes, 0 reused objects, 21561 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 12 | 6 | 24576 | 0.00 |
| T2 | 1 | 235 | 82 | 10919627 | 0.00 |
| T3 | 1 | 44 | 41 | 341547 | 0.00 |
| T3 | 2 | 44 | 41 | 341547 | 1.00 |
| T3 | 3 | 44 | 41 | 341547 | 1.00 |
| T3 | 4 | 44 | 41 | 341547 | 1.00 |
| T3 | 5 | 44 | 41 | 341547 | 1.00 |

| variant | trace | session | reps | first read µs (median [min, max]) | session ms | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted | auto | bundle objects |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| A | T1 | 1 | 1 | 96145 [96145, 96145] | 96 [96, 96] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T2 | 1 | 1 | 78862 [78862, 78862] | 88 [88, 88] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 1 | 1 | 85273 [85273, 85273] | 88 [88, 88] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 2 | 1 | 82096 [82096, 82096] | 85 [85, 85] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 3 | 1 | 102690 [102690, 102690] | 105 [105, 105] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 4 | 1 | 84318 [84318, 84318] | 87 [87, 87] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| A | T3 | 5 | 1 | 81137 [81137, 81137] | 85 [85, 85] | 10919627 [10919627, 10919627] | 10919627 [10919627, 10919627] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T1 | 1 | 1 | 5062 [5062, 5062] | 72 [72, 72] | 1157434 [1157434, 1157434] | 1157434 [1157434, 1157434] | 0.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T2 | 1 | 1 | 5397 [5397, 5397] | 203 [203, 203] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 0.742 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 1 | 1 | 6255 [6255, 6255] | 172 [172, 172] | 2972011 [2972011, 2972011] | 2972011 [2972011, 2972011] | 0.045 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 2 | 1 | 2604 [2604, 2604] | 77 [77, 77] | 0 [0, 0] | 2972011 [2972011, 2972011] | 1.000 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 3 | 1 | 2318 [2318, 2318] | 91 [91, 91] | 1048576 [1048576, 1048576] | 4020587 [4020587, 4020587] | 0.977 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 4 | 1 | 2086 [2086, 2086] | 74 [74, 74] | 1048576 [1048576, 1048576] | 5069163 [5069163, 5069163] | 0.977 | 0 [0, 0] | 0 [0, 0] | - | - |
| B | T3 | 5 | 1 | 1845 [1845, 1845] | 64 [64, 64] | 629145 [629145, 629145] | 5698308 [5698308, 5698308] | 0.977 | 0 [0, 0] | 0 [0, 0] | - | - |
| C | T1 | 1 | 1 | 6276 [6276, 6276] | 112 [112, 112] | 1157434 [1157434, 1157434] | 1157434 [1157434, 1157434] | 0.833 | 91905 [91905, 91905] | 0 [0, 0] | - | - |
| C | T2 | 1 | 1 | 5966 [5966, 5966] | 130 [130, 130] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 0.948 | 853298 [853298, 853298] | 0 [0, 0] | - | - |
| C | T3 | 4 | 1 | 2682 [2682, 2682] | 71 [71, 71] | 1048576 [1048576, 1048576] | 5069163 [5069163, 5069163] | 0.977 | 853298 [853298, 853298] | 0 [0, 0] | - | - |
| C | T3 | 5 | 1 | 2813 [2813, 2813] | 88 [88, 88] | 629145 [629145, 629145] | 5698308 [5698308, 5698308] | 0.977 | 853298 [853298, 853298] | 0 [0, 0] | - | - |
| auto | T1 | 1 | 1 | 24658 [24658, 24658] | 93 [93, 93] | 1157434 [1157434, 1157434] | 1157434 [1157434, 1157434] | 0.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T2 | 1 | 1 | 119555 [119555, 119555] | 206 [206, 206] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A | - |
| auto | T3 | 1 | 1 | 141127 [141127, 141127] | 217 [217, 217] | 10941188 [10941188, 10941188] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | A | - |
| auto | T3 | 2 | 1 | 2645 [2645, 2645] | 75 [75, 75] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 3 | 1 | 2409 [2409, 2409] | 69 [69, 69] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 4 | 1 | 2295 [2295, 2295] | 73 [73, 73] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |
| auto | T3 | 5 | 1 | 1842 [1842, 1842] | 97 [97, 97] | 0 [0, 0] | 10941188 [10941188, 10941188] | 1.000 | 0 [0, 0] | 0 [0, 0] | B | - |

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
/tmp/swvfs3 bench --work /workspace/rb1 --workload all --trace all --repeats 1 --scale 0.2 --auto --out /workspace/rb1/report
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
