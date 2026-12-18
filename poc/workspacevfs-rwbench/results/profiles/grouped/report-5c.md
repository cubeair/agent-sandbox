# Workspace VFS benchmark

Started: 2026-12-18T05:01:59Z

Workload W1: 2400 files, 104 directories, 50095458 bytes (scale 0.30, 3 repetitions)

Snapshot `ceb99a2488ee380f85a6579bf6fc7784b58c68526a8268877b66219541aee5de`: built in 3269 ms, 4905 new objects, 50838121 new bytes, 0 reused objects, 742663 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 58 | 52 | 210905 | 0.00 |
| T2 | 1 | 2500 | 2500 | 50095458 | 0.00 |
| T3 | 1 | 203 | 203 | 1575113 | 0.00 |
| T3 | 2 | 203 | 202 | 1556926 | 0.64 |
| T3 | 3 | 203 | 202 | 1576041 | 0.67 |
| T3 | 4 | 203 | 202 | 1549240 | 0.69 |
| T3 | 5 | 203 | 203 | 1541751 | 0.68 |

| variant | trace | session | reps | first read µs (median [min, max]) | start ms | session ms | hot bytes | dir loads | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| B | T1 | 1 | 3 | 4674 [3019, 4970] | 0 [0, 0] | 170 [148, 170] | 0 [0, 0] | 44 [44, 44] | 1331309 [1331309, 1331309] | 1331309 [1331309, 1331309] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| B | T2 | 1 | 3 | 112520 [91974, 120657] | 0 [0, 0] | 4180 [4118, 4902] | 0 [0, 0] | 105 [105, 105] | 50838121 [50838121, 50838121] | 50838121 [50838121, 50838121] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 1 | 3 | 5009 [3804, 19621] | 0 [0, 0] | 498 [483, 515] | 0 [0, 0] | 97 [97, 97] | 4923953 [4923953, 4923953] | 4923953 [4923953, 4923953] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 2 | 3 | 777 [686, 931] | 0 [0, 0] | 362 [294, 362] | 0 [0, 0] | 102 [102, 102] | 1620808 [1620808, 1620808] | 6544761 [6544761, 6544761] | 0.650 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 3 | 3 | 867 [791, 892] | 0 [0, 0] | 314 [305, 336] | 0 [0, 0] | 96 [96, 96] | 951937 [951937, 951937] | 7496698 [7496698, 7496698] | 0.793 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 4 | 3 | 842 [833, 2445] | 0 [0, 1] | 333 [296, 354] | 0 [0, 0] | 96 [96, 96] | 435909 [435909, 435909] | 7932607 [7932607, 7932607] | 0.867 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 5 | 3 | 1365 [941, 1778] | 0 [0, 0] | 339 [256, 346] | 0 [0, 0] | 101 [101, 101] | 565997 [565997, 565997] | 8498604 [8498604, 8498604] | 0.892 | 0 [0, 0] | 0 [0, 0] |
| C | T1 | 1 | 3 | 37508 [30726, 44380] | 37 [30, 44] | 95 [89, 113] | 1148332 [1148332, 1148332] | 44 [44, 44] | 1331309 [1331309, 1331309] | 1331309 [1331309, 1331309] | 0.769 | 1148332 [1148332, 1148332] | 0 [0, 0] |
| C | T2 | 1 | 3 | 217016 [173883, 247991] | 132 [115, 146] | 3856 [3735, 4061] | 10134300 [10134300, 10134300] | 105 [105, 105] | 50838121 [50838121, 50838121] | 50838121 [50838121, 50838121] | 0.027 | 1328318 [1320366, 1339764] | 0 [0, 0] |
| C | T3 | 4 | 3 | 20381 [19746, 21526] | 20 [19, 21] | 269 [269, 272] | 7028155 [7028155, 7028155] | 105 [105, 105] | 435909 [435909, 435909] | 7932607 [7932607, 7932607] | 0.867 | 0 [0, 0] | 0 [0, 0] |
| C | T3 | 5 | 3 | 24964 [23399, 39503] | 24 [23, 39] | 314 [282, 327] | 7460516 [7460516, 7460516] | 105 [105, 105] | 565997 [565997, 565997] | 8498604 [8498604, 8498604] | 0.892 | 0 [0, 0] | 0 [0, 0] |
| H | T1 | 1 | 3 | 25633 [24423, 25849] | 23 [22, 23] | 203 [177, 228] | 0 [0, 0] | 80 [80, 80] | 2835984 [2835984, 2835984] | 2835984 [2835984, 2835984] | 0.019 | 0 [0, 0] | 0 [0, 0] |
| H | T2 | 1 | 3 | 66573 [55661, 70587] | 24 [18, 24] | 4265 [3962, 4327] | 0 [0, 0] | 105 [105, 105] | 50838121 [50838121, 50838121] | 50838121 [50838121, 50838121] | 0.027 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 1 | 3 | 27451 [21270, 30854] | 24 [19, 27] | 552 [536, 563] | 0 [0, 0] | 99 [99, 99] | 6319421 [6319421, 6319421] | 6319421 [6319421, 6319421] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 2 | 3 | 2643 [2461, 3001] | 1 [1, 2] | 338 [252, 410] | 4503177 [4503177, 4503177] | 104 [104, 104] | 1612584 [1612584, 1612584] | 7932005 [7932005, 7932005] | 0.650 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 3 | 3 | 17541 [12456, 19940] | 17 [12, 19] | 366 [231, 374] | 6085860 [6085860, 6085860] | 105 [105, 105] | 951937 [951937, 951937] | 8883942 [8883942, 8883942] | 0.793 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 4 | 3 | 20032 [16294, 23926] | 19 [16, 23] | 271 [255, 339] | 7028155 [7028155, 7028155] | 105 [105, 105] | 435909 [435909, 435909] | 9319851 [9319851, 9319851] | 0.867 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 5 | 3 | 20397 [15650, 27929] | 20 [15, 27] | 267 [216, 358] | 7460516 [7460516, 7460516] | 105 [105, 105] | 565997 [565997, 565997] | 9885848 [9885848, 9885848] | 0.892 | 0 [0, 0] | 0 [0, 0] |

Medians are over the repetitions; the bracket holds [min, max]. Bytes fetched counts bytes that came from the snapshot store after cache deduplication; a full restore fetches the whole snapshot once. Start ms is the policy start-up (candidate lookups, plan, retention), not the whole session.

## Cache sizing

L1 (in-process) = 268435456 bytes; hot-set p50 = 0 bytes.

The rule L1 ≥ hot-set p50 holds.

## Environment

- cacheBytes: 536870912
- cpus: 5
- goVersion: go1.27.4
- goarch: amd64
- gomaxprocs: 5
- goos: linux
- memoryBytes: 268435456

## Commands

```text
/workspace/poc-build/bin/vfs-55dfff1d bench --scale 0.3 --repeats 3 --variants B,C,H --workload W1 --trace all --work /workspace/agent-bench/grp-5c-Rd5iAi --out /workspace/agent-bench/grp-5c-Rd5iAi/reports
```

## Notes

- A restores the whole snapshot before its first read, so its first-read latency includes the restore.
- Disk peak samples the cache and spool every 100 ms; for A it is the size of the restored tree.
- T3 sessions 1-3 of C are learning sessions and are excluded from the summary.
- C on T1 and T2 starts from one unmeasured warm-up session with a separate cache, so the model effect is not mixed with cache reuse.
- Cache quotas and budgets are per variant and repetition; the store and the source tree are shared.
- Every arm writes to its own cache and spool directory. The first session of an arm must start with both directories empty and with L1 and L2 hits at zero; otherwise the arm is marked invalid and excluded from the summary.
- Later sessions of one arm may reuse its cache, because T3 measures reuse across sessions.
- Cold-start warm-ups use their own cache directories and are deleted before the measured session starts.

## Isolation

Each arm writes to its own cache and spool directory. The first session of
an arm must see both directories empty and zero L1/L2 hits; otherwise the
whole arm is marked invalid and left out of the summary. Later sessions of
the same arm may reuse the cache, because T3 measures reuse on purpose.

| variant | trace | rep | session | cache dir | spool dir | cache bytes at start | spool bytes at start | status |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| B | T1 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T1/s1/spool | 0 | 0 | valid |
| B | T2 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T2/s1/spool | 0 | 0 | valid |
| B | T3 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/s1/spool | 0 | 0 | valid |
| B | T3 | 1 | 2 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/s2/spool | 4923953 | 0 | valid |
| B | T3 | 1 | 3 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/s3/spool | 6544761 | 0 | valid |
| B | T3 | 1 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/s4/spool | 7496698 | 0 | valid |
| B | T3 | 1 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/B/T3/s5/spool | 7932607 | 0 | valid |
| C | T1 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T1/s1/spool | 0 | 0 | valid |
| C | T2 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T2/s1/spool | 0 | 0 | valid |
| C | T3 | 1 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T3/s4/spool | 7496698 | 0 | valid |
| C | T3 | 1 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/C/T3/s5/spool | 7932607 | 0 | valid |
| H | T1 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T1/s1/spool | 0 | 0 | valid |
| H | T2 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T2/s1/spool | 0 | 0 | valid |
| H | T3 | 1 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/s1/spool | 0 | 0 | valid |
| H | T3 | 1 | 2 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/s2/spool | 6319421 | 0 | valid |
| H | T3 | 1 | 3 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/s3/spool | 7932005 | 0 | valid |
| H | T3 | 1 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/s4/spool | 8883942 | 0 | valid |
| H | T3 | 1 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep1/H/T3/s5/spool | 9319851 | 0 | valid |
| H | T1 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T1/s1/spool | 0 | 0 | valid |
| H | T2 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T2/s1/spool | 0 | 0 | valid |
| H | T3 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/s1/spool | 0 | 0 | valid |
| H | T3 | 2 | 2 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/s2/spool | 6319421 | 0 | valid |
| H | T3 | 2 | 3 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/s3/spool | 7932005 | 0 | valid |
| H | T3 | 2 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/s4/spool | 8883942 | 0 | valid |
| H | T3 | 2 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/H/T3/s5/spool | 9319851 | 0 | valid |
| C | T1 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T1/s1/spool | 0 | 0 | valid |
| C | T2 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T2/s1/spool | 0 | 0 | valid |
| C | T3 | 2 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T3/s4/spool | 7496698 | 0 | valid |
| C | T3 | 2 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/C/T3/s5/spool | 7932607 | 0 | valid |
| B | T1 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T1/s1/spool | 0 | 0 | valid |
| B | T2 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T2/s1/spool | 0 | 0 | valid |
| B | T3 | 2 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/s1/spool | 0 | 0 | valid |
| B | T3 | 2 | 2 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/s2/spool | 4923953 | 0 | valid |
| B | T3 | 2 | 3 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/s3/spool | 6544761 | 0 | valid |
| B | T3 | 2 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/s4/spool | 7496698 | 0 | valid |
| B | T3 | 2 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep2/B/T3/s5/spool | 7932607 | 0 | valid |
| B | T1 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T1/s1/spool | 0 | 0 | valid |
| B | T2 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T2/s1/spool | 0 | 0 | valid |
| B | T3 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/s1/spool | 0 | 0 | valid |
| B | T3 | 3 | 2 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/s2/spool | 4923953 | 0 | valid |
| B | T3 | 3 | 3 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/s3/spool | 6544761 | 0 | valid |
| B | T3 | 3 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/s4/spool | 7496698 | 0 | valid |
| B | T3 | 3 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/B/T3/s5/spool | 7932607 | 0 | valid |
| C | T1 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T1/s1/spool | 0 | 0 | valid |
| C | T2 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T2/s1/spool | 0 | 0 | valid |
| C | T3 | 3 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T3/s4/spool | 7496698 | 0 | valid |
| C | T3 | 3 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/C/T3/s5/spool | 7932607 | 0 | valid |
| H | T1 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T1/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T1/s1/spool | 0 | 0 | valid |
| H | T2 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T2/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T2/s1/spool | 0 | 0 | valid |
| H | T3 | 3 | 1 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/s1/spool | 0 | 0 | valid |
| H | T3 | 3 | 2 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/s2/spool | 6319421 | 0 | valid |
| H | T3 | 3 | 3 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/s3/spool | 7932005 | 0 | valid |
| H | T3 | 3 | 4 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/s4/spool | 8883942 | 0 | valid |
| H | T3 | 3 | 5 | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/grp-5c-Rd5iAi/wsvfs-bench-1187767380/w1/runs/rep3/H/T3/s5/spool | 9319851 | 0 | valid |

## Acceptance judgement (C against B)

| row | requirement | adaptive | baseline | change | result | note |
| --- | --- | --- | --- | --- | --- | --- |
| session_done | adaptive session time improves at least 10% | 282 | 339 | -16.8% | PASS |  |
| bytes_fetched | adaptive fetched bytes improve at least 20% | 1.331e+06 | 1.331e+06 | +0.0% | FAIL |  |
| prefetch_waste | at most 20% of prefetched bytes is never read | 0 | 0 | +0.0% | PASS |  |
| t2_regression | T2 fetched bytes regress at most 1% and session time at most 15% | 5.084e+07 | 5.084e+07 | +0.0% | PASS | session change -7.8% (limit 15%) |
| disk_peak | adaptive disk peak grows at most 15% | 8.499e+06 | 8.499e+06 | +0.0% | PASS |  |
| coldstart_bytes | first session fetched bytes stay within 2% of the baseline | 0 | 0 | +0.0% | FAIL | no measured cold-start session in the C/B set |

A row without measurements fails. The cold-start row needs first sessions that ran without a model.
