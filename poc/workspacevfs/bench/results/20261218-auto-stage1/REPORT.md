# Auto mode fixes: stage 1 rerun

This is a single, labelled rerun after the first measurement showed the rules
were wrong. It supersedes the initial stage-1 numbers, which remain in git
history at commit `1f18411`. It does not replace the three-repetition baseline
under `poc/workspacevfs/bench/results/20261217/`.

## What changed

- **Unknown ratio starts on demand.** The first session no longer warms. It
  learns the read ratio from a plain on-demand session, which was faster on
  every repository in the first measurement.
- **A cached share of 0.8 or more selects on demand.** The next session after a
  completed warm does not walk and prefetch the tree again.
- **Prefetch is idempotent.** A chunk already in L1 or L2 is skipped without
  being read or verified, so a repeated warm cannot re-read the cache.
- **A manifest above 64 MiB is never warmed.** Between 64 MiB and 512 MiB the
  rules are still evaluated and recorded as a shadow decision, but the session
  stays on demand.

The tiny-snapshot rule now requires a known ratio: a tiny manifest also starts
on demand, and warms only after a session has measured the ratio. The cached
share rule is checked before it, so a fully cached tiny snapshot stays on
demand.

## Configuration

- Tree: the fix commit on `poc/workspace-vfs-20261217`; exact commit and tree
  are reported with the commit.
- Host: 5 vCPU, 9 GiB RAM, Linux, Go 1.27.4, `GOMAXPROCS=4`, workspace on
  virtiofs. 512 MiB persistent cache and 256 MiB in-memory cache per variant.
- One repetition, traces T1 (sparse), T2 (full scan), T3 (five sessions).
  Commands:

```console
$ sandbox-workspace-vfs bench --work <work> --source <repo> --name <repo> \
    --trace all --repeats 1 --auto
```

The synthetic rows use the same command with `--workload all --scale 0.2` and
no `--source`.

## First session: T1 session 1, ms (first read in ms)

| workload | bytes | A | B | auto | auto decision |
| --- | --- | --- | --- | --- | --- |
| W1, scale 0.2 | 33,276,896 | 2085 (2080) | 262 (3.6) | 183 (2.8) | B, unknown |
| W2, scale 0.2 | 10,919,627 | 96 (96) | 72 (5.1) | 93 (24.7) | B, unknown |
| prometheus/client_golang | 2,922,712 | 244 (244) | 107 (3.2) | 125 (3.2) | B, unknown |
| kubernetes-sigs/agent-sandbox | 20,715,934 | 2749 (2742) | 622 (2.4) | 654 (2.0) | B, unknown |
| cilium/cilium | 311,207,390 | 54847 (54717) | 5497 (2.2) | 5968 (2.1) | B, unknown |

Auto now tracks B on all five workloads. The previous rule warmed every first
session and cost 0.46 s to 8.5 s over B; that penalty is gone. Cilium never
warms: its first read is 2.1 ms instead of the 8.0 s timeout from the first
measurement, because the 64 MiB ceiling rejects the warm before it starts.

## T3 steady state: sessions 2-5, session ms range (auto first read in ms)

| workload | A | B | auto | auto decision |
| --- | --- | --- | --- | --- |
| W1 | 1895-2101 | 290-404 | 202-323 | B |
| W2 | 85-105 | 64-91 | 69-97 (1.8-2.6) | B |
| client_golang | 280-309 | 173-204 | 178-278 (0.5-1.4) | B |
| agent-sandbox | 3086-3339 | 274-363 | 332-396 (0.6-2.9) | B |
| cilium | 48104-52193 | 1201-1862 | 1315-1859 (0.6-0.8) | B |

Auto is B in steady state on every workload. The cached-share rule is what
switches W2 and client_golang to B after their first warm: sessions 2-5 fetch 0
bytes and report a warm share of 1.00. The repeated warm of 48-77 ms from the
first measurement is gone; the idempotent prefetch also cuts a warm that still
runs (client_golang session 1 of T3) from the earlier 46-69 ms to 25-44 ms.

## T3 session 1: the handover from warm to on demand

| workload | A | B | auto | auto choice |
| --- | --- | --- | --- | --- |
| W1 | 2211 (2183) | 537 (2.8) | 518 (2.5) | B |
| W2 | 88 (85) | 172 (6.3) | 217 (141) | A, warm 140 ms |
| client_golang | 291 (274) | 503 (4.1) | 523 (390) | A, warm 385 ms |
| agent-sandbox | 3105 (3078) | 711 (1.8) | 886 (2.8) | B |
| cilium | 52372 (52329) | 5154 (2.8) | 4908 (2.1) | B |

W2 and client_golang warm this session because their trees are small and the
ratio is now known. From the next session the cache covers the snapshot and
both stay on demand.

## Full scan: T2, session ms (first read in ms)

| workload | A | B | auto | auto choice |
| --- | --- | --- | --- | --- |
| W1 | 2190 (1983) | 3023 (3.1) | 2886 (4.1) | B |
| W2 | 88 (79) | 203 (5.4) | 206 (120) | A, warm 118 ms |
| client_golang | 281 (259) | 548 (3.6) | 580 (406) | A, warm 405 ms |
| agent-sandbox | 3395 (3204) | 3815 (9.0) | 4267 (4.1) | B |
| cilium | 54178 (50150) | 54923 (21.2) | 59334 (17.6) | B |

## Remaining costs, stated plainly

- **A full scan on a small tree warms even though restore is cheaper.** The
  small-tree and tiny rules choose A for T2: W2 pays 118 ms more than A and
  client_golang pays 299 ms more. The rules target repeated sessions, and the
  steady state is correct, but a single full scan would prefer A.
- **A full scan on a large tree stays on demand.** Auto pays 0.70 s more than A
  on W1, 0.87 s on agent-sandbox, and 5.2 s on cilium for session time, while
  its first read is 4-18 ms instead of 2-50 s. This is the same trade the
  ratio rule makes everywhere: latency to first byte over total session time.
- **Warm is still slower than restore for one session on this host.** The warm
  costs 118 ms vs 88 ms on W2, 405 ms vs 281 ms on client_golang, and 385 ms vs
  291 ms on the T3 opener. The fast path pays off only when its cache is reused.
- The first measurement's 8 s timeout is no longer reachable through the normal
  rules: the 64 MiB ceiling rejects every large manifest before the warm. The
  timeout remains as the backstop for a tiny or medium manifest whose source
  stalls.

## What this run does not show

In this bench auto resolves to on demand almost everywhere: every first session
and every T3 steady-state session chose B, and W1, agent-sandbox, and cilium
chose B on every session. Only the small-tree rule warmed, on T2 and the T3
opener of W2 and client_golang. Aggregated over sessions, auto therefore equals
B within noise.

The A path is unreachable for the large workloads here: each either exceeds the
64 MiB ceiling or reads well under 0.35 of its snapshot, and once the cache
covers the snapshot the cached-share rule keeps it on demand. A can only pay
when the same warm is amortized over an M2-style multi-session workload, where
later sessions reuse the warmed cache without tripping the coverage rule early.
These numbers show that auto no longer costs more than B; they are not evidence
that auto beats B, and the warm path's benefit is not demonstrated.

## Validation

- `gofmt -l poc cmd/sandbox-workspace-vfs` is clean.
- `go vet ./poc/... ./cmd/sandbox-workspace-vfs/` passes.
- `go test ./poc/... ./cmd/sandbox-workspace-vfs/ -count=1` passes. New or
  updated tests cover: unknown ratio starting on demand (including tiny
  manifests), the 64 MiB ceiling and shadow decisions up to 512 MiB, cached
  share 0.8 suppressing the warm (including a fully cached tiny manifest), the
  one-byte bundle cap, hysteresis and residence, dead zone, forced recompute,
  warm timeout fallback, byte-identical content, and prefetch idempotency
  (`TestPrefetchIsIdempotent`: a second warm adds no L2 hits, misses, or
  fetches).
- Darwin `arm64` and `amd64` builds pass.
- Not run here: `-race` (no gcc), kind/e2e (no Docker), multi-repetition
  medians. Every number is one run.

## Limits

- The virtiofs host makes restore and warm much slower than a local disk; use
  the ratios and ordering, not the absolute milliseconds.
- The cilium run was produced by a binary built before the final ordering edit
  (cached share is now checked before the tiny rule, and the tiny rule requires
  a known ratio). At 311 MiB the 64 MiB ceiling decides first, so the cilium
  decision path is identical; the decision lines show the ceiling reason on
  every session.
- `results.json` is omitted for the three real repositories because it repeats
  the indexed file list; the summary and every session are in `report.md`,
  `sessions.csv`, and `bench.log`.
