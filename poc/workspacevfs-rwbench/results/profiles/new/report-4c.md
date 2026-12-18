# Workspace VFS benchmark

Started: 2026-12-18T04:37:37Z

Workload W1: 2400 files, 104 directories, 50095458 bytes (scale 0.30, 3 repetitions)

Snapshot `261d8765fbc4eb4498822c5ff11465e1408c983d37cbdc5fb9389cbeeb8a7480`: built in 3520 ms, 4905 new objects, 50838121 new bytes, 0 reused objects, 742663 metadata bytes.

| trace | session | ops | files | bytes | overlap with previous |
| --- | --- | --- | --- | --- | --- |
| T1 | 1 | 58 | 52 | 210905 | 0.00 |
| T2 | 1 | 2500 | 2500 | 50095458 | 0.00 |
| T3 | 1 | 203 | 203 | 1575113 | 0.00 |
| T3 | 2 | 203 | 202 | 1556926 | 0.64 |
| T3 | 3 | 203 | 202 | 1576041 | 0.67 |
| T3 | 4 | 203 | 202 | 1549240 | 0.69 |
| T3 | 5 | 203 | 203 | 1541751 | 0.68 |

| variant | trace | session | reps | first read µs (median [min, max]) | session ms | dir loads | bytes fetched | disk peak | hit ratio | prefetch bytes | prefetch wasted |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| B | T1 | 1 | 3 | 4465 [4336, 4864] | 195 [190, 196] | 44 [44, 44] | 1331309 [1331309, 1331309] | 1331309 [1331309, 1331309] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| B | T2 | 1 | 3 | 121127 [97714, 135236] | 4305 [3792, 4898] | 105 [105, 105] | 50838121 [50838121, 50838121] | 50838121 [50838121, 50838121] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 1 | 3 | 4733 [2929, 5696] | 552 [495, 647] | 97 [97, 97] | 4923953 [4923953, 4923953] | 4923953 [4923953, 4923953] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 2 | 3 | 818 [758, 903] | 339 [338, 367] | 102 [102, 102] | 1620808 [1620808, 1620808] | 6544761 [6544761, 6544761] | 0.650 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 3 | 3 | 970 [965, 990] | 323 [286, 351] | 96 [96, 96] | 951937 [951937, 951937] | 7496698 [7496698, 7496698] | 0.793 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 4 | 3 | 998 [712, 1052] | 343 [272, 353] | 96 [96, 96] | 435909 [435909, 435909] | 7932607 [7932607, 7932607] | 0.867 | 0 [0, 0] | 0 [0, 0] |
| B | T3 | 5 | 3 | 881 [796, 1071] | 300 [270, 337] | 101 [101, 101] | 565997 [565997, 565997] | 8498604 [8498604, 8498604] | 0.892 | 0 [0, 0] | 0 [0, 0] |
| C | T1 | 1 | 3 | 50785 [39486, 62174] | 104 [73, 125] | 44 [44, 44] | 1331309 [1331309, 1331309] | 1331309 [1331309, 1331309] | 0.808 | 1148332 [1148332, 1148332] | 0 [0, 0] |
| C | T2 | 1 | 3 | 233045 [232401, 266986] | 3856 [3645, 4463] | 105 [105, 105] | 50838121 [50838121, 50838121] | 50838121 [50838121, 50838121] | 0.027 | 1309023 [1309023, 1321124] | 0 [0, 0] |
| C | T3 | 4 | 3 | 28064 [27953, 29690] | 307 [276, 309] | 105 [105, 105] | 435909 [435909, 435909] | 7932607 [7932607, 7932607] | 0.867 | 0 [0, 0] | 0 [0, 0] |
| C | T3 | 5 | 3 | 31174 [27385, 35879] | 343 [303, 375] | 105 [105, 105] | 565997 [565997, 565997] | 8498604 [8498604, 8498604] | 0.892 | 0 [0, 0] | 0 [0, 0] |
| H | T1 | 1 | 3 | 30238 [25406, 30978] | 236 [217, 261] | 80 [80, 80] | 2838228 [2838228, 2838228] | 2838228 [2838228, 2838228] | 0.019 | 0 [0, 0] | 0 [0, 0] |
| H | T2 | 1 | 3 | 74774 [66817, 91460] | 4345 [4266, 4521] | 105 [105, 105] | 50838121 [50838121, 50838121] | 50838121 [50838121, 50838121] | 0.027 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 1 | 3 | 24354 [23826, 32543] | 445 [346, 445] | 99 [99, 99] | 6321665 [6321665, 6321665] | 6321665 [6321665, 6321665] | 0.000 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 2 | 3 | 2206 [1995, 2457] | 282 [260, 320] | 104 [104, 104] | 1612584 [1612584, 1612584] | 7934249 [7934249, 7934249] | 0.650 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 3 | 3 | 21196 [17631, 24260] | 290 [240, 299] | 105 [105, 105] | 951937 [951937, 951937] | 8886186 [8886186, 8886186] | 0.793 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 4 | 3 | 28140 [22386, 31778] | 266 [225, 330] | 105 [105, 105] | 435909 [435909, 435909] | 9322095 [9322095, 9322095] | 0.867 | 0 [0, 0] | 0 [0, 0] |
| H | T3 | 5 | 3 | 48644 [36078, 49098] | 257 [238, 319] | 105 [105, 105] | 565997 [565997, 565997] | 9888092 [9888092, 9888092] | 0.892 | 0 [0, 0] | 0 [0, 0] |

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
/workspace/poc-build/bin/vfs-new bench --scale 0.3 --repeats 3 --variants B,C,H --workload W1 --trace all --work /workspace/agent-bench/prof-new-EyX6x6 --out /workspace/agent-bench/prof-new-EyX6x6/reports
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
| B | T1 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T1/s1/spool | 0 | 0 | valid |
| B | T2 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T2/s1/spool | 0 | 0 | valid |
| B | T3 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/s1/spool | 0 | 0 | valid |
| B | T3 | 1 | 2 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/s2/spool | 4923953 | 0 | valid |
| B | T3 | 1 | 3 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/s3/spool | 6544761 | 0 | valid |
| B | T3 | 1 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/s4/spool | 7496698 | 0 | valid |
| B | T3 | 1 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/B/T3/s5/spool | 7932607 | 0 | valid |
| C | T1 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T1/s1/spool | 0 | 0 | valid |
| C | T2 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T2/s1/spool | 0 | 0 | valid |
| C | T3 | 1 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T3/s4/spool | 7496698 | 0 | valid |
| C | T3 | 1 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/C/T3/s5/spool | 7932607 | 0 | valid |
| H | T1 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T1/s1/spool | 0 | 0 | valid |
| H | T2 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T2/s1/spool | 0 | 0 | valid |
| H | T3 | 1 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/s1/spool | 0 | 0 | valid |
| H | T3 | 1 | 2 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/s2/spool | 6321665 | 0 | valid |
| H | T3 | 1 | 3 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/s3/spool | 7934249 | 0 | valid |
| H | T3 | 1 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/s4/spool | 8886186 | 0 | valid |
| H | T3 | 1 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep1/H/T3/s5/spool | 9322095 | 0 | valid |
| H | T1 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T1/s1/spool | 0 | 0 | valid |
| H | T2 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T2/s1/spool | 0 | 0 | valid |
| H | T3 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/s1/spool | 0 | 0 | valid |
| H | T3 | 2 | 2 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/s2/spool | 6321665 | 0 | valid |
| H | T3 | 2 | 3 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/s3/spool | 7934249 | 0 | valid |
| H | T3 | 2 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/s4/spool | 8886186 | 0 | valid |
| H | T3 | 2 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/H/T3/s5/spool | 9322095 | 0 | valid |
| C | T1 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T1/s1/spool | 0 | 0 | valid |
| C | T2 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T2/s1/spool | 0 | 0 | valid |
| C | T3 | 2 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T3/s4/spool | 7496698 | 0 | valid |
| C | T3 | 2 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/C/T3/s5/spool | 7932607 | 0 | valid |
| B | T1 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T1/s1/spool | 0 | 0 | valid |
| B | T2 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T2/s1/spool | 0 | 0 | valid |
| B | T3 | 2 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/s1/spool | 0 | 0 | valid |
| B | T3 | 2 | 2 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/s2/spool | 4923953 | 0 | valid |
| B | T3 | 2 | 3 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/s3/spool | 6544761 | 0 | valid |
| B | T3 | 2 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/s4/spool | 7496698 | 0 | valid |
| B | T3 | 2 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep2/B/T3/s5/spool | 7932607 | 0 | valid |
| B | T1 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T1/s1/spool | 0 | 0 | valid |
| B | T2 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T2/s1/spool | 0 | 0 | valid |
| B | T3 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/s1/spool | 0 | 0 | valid |
| B | T3 | 3 | 2 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/s2/spool | 4923953 | 0 | valid |
| B | T3 | 3 | 3 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/s3/spool | 6544761 | 0 | valid |
| B | T3 | 3 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/s4/spool | 7496698 | 0 | valid |
| B | T3 | 3 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/B/T3/s5/spool | 7932607 | 0 | valid |
| C | T1 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T1/s1/spool | 0 | 0 | valid |
| C | T2 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T2/s1/spool | 0 | 0 | valid |
| C | T3 | 3 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T3/s4/spool | 7496698 | 0 | valid |
| C | T3 | 3 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/C/T3/s5/spool | 7932607 | 0 | valid |
| H | T1 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T1/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T1/s1/spool | 0 | 0 | valid |
| H | T2 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T2/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T2/s1/spool | 0 | 0 | valid |
| H | T3 | 3 | 1 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/s1/spool | 0 | 0 | valid |
| H | T3 | 3 | 2 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/s2/spool | 6321665 | 0 | valid |
| H | T3 | 3 | 3 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/s3/spool | 7934249 | 0 | valid |
| H | T3 | 3 | 4 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/s4/spool | 8886186 | 0 | valid |
| H | T3 | 3 | 5 | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/cache | /workspace/agent-bench/prof-new-EyX6x6/wsvfs-bench-2346974830/w1/runs/rep3/H/T3/s5/spool | 9322095 | 0 | valid |

## Acceptance judgement (C against B)

| row | requirement | adaptive | baseline | change | result | note |
| --- | --- | --- | --- | --- | --- | --- |
| session_done | adaptive session time improves at least 10% | 309 | 337 | -8.3% | FAIL |  |
| bytes_fetched | adaptive fetched bytes improve at least 20% | 1.331e+06 | 1.331e+06 | +0.0% | FAIL |  |
| prefetch_waste | at most 20% of prefetched bytes is never read | 0 | 0 | +0.0% | PASS |  |
| t2_regression | T2 fetched bytes regress at most 1% and session time at most 15% | 5.084e+07 | 5.084e+07 | +0.0% | PASS | session change -10.4% (limit 15%) |
| disk_peak | adaptive disk peak grows at most 15% | 8.499e+06 | 8.499e+06 | +0.0% | PASS |  |
| coldstart_bytes | first session fetched bytes stay within 2% of the baseline | 0 | 0 | +0.0% | FAIL | no measured cold-start session in the C/B set |

A row without measurements fails. The cold-start row needs first sessions that ran without a model.
