# Auto mode and warm fast path: stage 1 evidence

This file records a single, labelled run of the opt-in `--auto` arm. It does
**not** replace the three-repetition baseline under
`poc/workspacevfs/bench/results/20261217/`, and the numbers here are not used to
judge a regression.

## What was measured

- Tree: the stage-1 commit on `poc/workspace-vfs-20261217` (source mode and auto
  arm included). The exact commit and tree are reported with the commit.
- Host: 5 vCPU, 9 GiB RAM, Linux, Go 1.27.4, `GOMAXPROCS=4`, workspace on
  virtiofs. 512 MiB persistent cache and 256 MiB in-memory cache per variant.
- Repetitions: 1. Traces: T1 (sparse), T2 (full scan), T3 (5 repeated
  sessions). C keeps its existing warm-up/learning sessions; auto has no
  warm-up and decides from the sessions it has already served.
- Command:

```console
$ sandbox-workspace-vfs bench --work <work> --source <repo> --name <repo> \
    --trace all --repeats 1 --auto
```

The same command with the generated W1/W2 workloads and `--scale 0.2` produced
the synthetic rows. The raw reports are next to this file (`w1/`, `w2/`,
`client_golang/`, `agent-sandbox/`, `cilium/`); `results.json` is omitted for the
real repositories because it repeats the indexed file list, and `bench.log`
holds every decision line.

## Workloads

| workload | files | directories | bytes | auto decisions |
| --- | --- | --- | --- | --- |
| W1, scale 0.2 | 1600 | 105 | 33,276,896 | A on T1 (unknown), B everywhere else |
| W2, scale 0.2 | 41 | 46 | 10,919,627 | A everywhere (files <= 1200 and bytes <= 32 MiB) |
| prometheus/client_golang | 219 | 54 | 2,922,712 | A everywhere (bytes <= 4 MiB) |
| kubernetes-sigs/agent-sandbox | 2086 | 588 | 20,715,934 | A on T1, B on T2 and T3 |
| cilium/cilium | 28400 | 5960 | 311,207,390 | A on T1 (unknown, capped), B afterwards |

## Session time in ms (first read in ms in brackets)

| workload | trace | A | B | auto | auto choice |
| --- | --- | --- | --- | --- | --- |
| W1 | T1 | 2041 (2036) | 166 (3.5) | 2893 (2607) | A, warm 2606 |
| W1 | T2 | 1927 (1774) | 2563 (5.4) | 2870 (3.4) | B |
| W1 | T3 s1 | 1396 (1373) | 447 (2.2) | 468 (1.7) | B |
| W1 | T3 s2-5 | 1402-1599 | 175-222 | 223-299 | B |
| W2 | T1 | 115 (115) | 63 (5.5) | 194 (123) | A, warm 122 |
| W2 | T2 | 109 (99) | 175 (5.6) | 195 (121) | A, warm 120 |
| W2 | T3 s1 | 86 (83) | 156 (4.7) | 148 (88) | A, warm 87 |
| W2 | T3 s2-5 | 104-129 | 67-74 | 48-57 | A, warm 20-24 |
| client_golang | T1 | 278 (278) | 82 (2.8) | 540 (414) | A, warm 413 |
| client_golang | T2 | 311 (289) | 501 (3.7) | 438 (343) | A, warm 342 |
| client_golang | T3 s1 | 310 (291) | 518 (3.6) | 482 (388) | A, warm 386 |
| client_golang | T3 s2-5 | 263-298 | 171-197 | 133-177 | A, warm 46-69 |
| agent-sandbox | T1 | 3190 (3182) | 642 (2.4) | 4049 (3322) | A, warm 3321 |
| agent-sandbox | T2 | 3437 (3275) | 4383 (4.1) | 3892 (5.1) | B |
| agent-sandbox | T3 s1 | 2311 (2289) | 975 (2.9) | 787 (2.5) | B |
| agent-sandbox | T3 s2-5 | 2400-3339 | 388-413 | 268-333 | B |
| cilium | T1 | 50655 (50465) | 5968 (2.5) | 14458 (8002) | A, timeout after 8 s / 53.71 MiB |
| cilium | T2 | 54785 (50597) | 58770 (21.4) | 61085 (21.3) | B |
| cilium | T3 s1 | 49646 (49593) | 4721 (2.5) | 4780 (2.5) | B |
| cilium | T3 s2-5 | 44832-50207 | 1371-1624 | 1201-1645 | B |

## Benefit

- **Repeated sessions.** Once auto has chosen warm, later sessions read every
  chunk from L1/L2. On T3 sessions 2-5 that is 4.7-7x faster than A on W1, 7-12x
  on agent-sandbox, 30-37x on cilium, 1.5-2.2x on client_golang, and 2.2x on W2.
  Compared with B, auto is 17-38 ms faster on client_golang and W2 and 80-120 ms
  faster on agent-sandbox, 48-77 ms slower on W1 (the warm re-checks the cache
  every session), and within run-to-run noise on cilium.
- **Full scans.** Auto picks B when the measured ratio is low and pays 0.09-0.94 s
  of session time compared with A on the four smaller workloads (6.3 s on
  cilium), while its first read stays 5-21 ms instead of 1.8-50.6 s. Which of the
  two matters depends on whether a caller waits for the first byte or for the
  session to finish.
- **Warm is not cheaper than restore for one session on this host.** The warm
  costs 0.41 s vs 0.28 s on client_golang, 2.61 s vs 2.04 s on W1, 3.32 s vs
  3.18 s on agent-sandbox, and 0.12 s vs 0.10-0.12 s on W2. Prefetching visits
  every chunk through both cache levels and verifies it, while `Restore` streams
  the snapshot. The fast path therefore pays off when its cache is reused, not
  when it is thrown away after one session.

## Misjudgement cost

- **Unknown ratio on a sparse first session.** The rule says warm, so a sparse
  T1 pays 0.46 s (client_golang), 0.85 s (W1), 3.4 s (agent-sandbox), and 8.5 s
  (cilium) over B. Cilium is the worst case: the 8 s deadline stops the warm
  after 53.71 MiB of 311.2 MiB and the session continues on demand, so the
  first-read wait is 8.0 s instead of 50.5 s for a full restore, and no read
  fails.
- **A low-ratio history followed by a full scan.** Auto keeps B on T2 for
  agent-sandbox and cilium, costing 0.46 s and 6.3 s of session time compared
  with A (0.94 s on W1). First-read latency is 5-21 ms instead of 1.8-50.6 s.
- The hard rule for manifests at or below 4 MiB forces warm on client_golang
  even for T1, where B is 0.46 s faster. This is the most visible fixed cost of
  the rule set on a small repository; it is a deliberate bound, not a tuning
  knob.

## Validation

- `gofmt -l poc cmd/sandbox-workspace-vfs` is clean.
- `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` passes.
- `go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1` passes, including
  the new tests for path-independent decisions, hard boundaries (4 MiB,
  512 MiB, 1200 files, 0.6 and 0.35 ratios), EWMA half life, residence and
  two-session confirmation, dead zone, forced recompute, warm timeout fallback,
  byte-identical content between warm and on-demand reads, and the on-demand
  variant staying unchanged.
- Darwin `arm64` and `amd64` builds of `./poc/...` and the CLI pass.
- Not run here: `-race` (no gcc in this environment), kind/e2e (no Docker), and
  multi-repetition medians. Every number above is one run.

## Limits

- The host uses virtiofs, so absolute restore and warm times are much slower
  than a local disk; only the ratios and the ordering should be reused.
- The workspace tree includes generated files in the repositories (for example
  `vendor/` content that the upstream repository tracks), because the benchmark
  indexes what the checkout contains.
- The 8 s deadline is a constant, not a flag. It is what bounds the unknown-ratio
  mistake on a large snapshot; the cilium row is the evidence that the fallback
  works at that size.
