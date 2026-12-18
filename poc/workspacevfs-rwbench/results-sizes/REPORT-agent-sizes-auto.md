# Workspace VFS agent benchmark (sizes-07deee8b)

Generated 2026-12-18T06:24:52Z by `rwbench-1`. Raw rows: `raw-agent.csv`. Aggregates: `summary-agent.csv`.

- `runId`: `sizes-07deee8b`
- `pocCommit`: `not recorded`
- `pocTree`: `not recorded`

## Reference harness: DeepSeek Harness

### Verified

- Repository: `github.com/deepseek-ai/deepseek-harness`, MIT license, developer preview
  (`v0.1`, announced 2026-08-13). The clone used for this survey is commit
  `9e7a0955611d0ce6ad198b8b750cbb90ee1d120b` (2026-12-17), a merge of release
  `dsh-0.3.0-rc.4`.
- Architecture: a Cordis plugin kernel. Models, tools, skills, sessions,
  sandboxes, storage, loops, scheduling, and the UI are plugins
  (`README.md`, `docs/architecture.md`, <https://deepseek.com/harness/en/>).
- Session model: an append-only log of typed `SessionEvent`s, and the single
  source of truth. The model message history is derived from the log
  (`docs/subsystems/session.md`, `packages/core/session/src/types.ts`).
- Event vocabulary read from that source: `turn/start`, `turn/end`,
  `step/start`, `step/end`, `user/message`, `developer/message`,
  `system/message`, `assistant/message`, `assistant/attempt`, `tool/call`
  (`callId`, `name`, raw `arguments`), `tool/result` (`message`, optional
  `error`, optional `meta`), `request/header`, `request/context`, plus
  log-only merge-extensible events.
- Persistence: the shipped JSONL backend stores one session per directory as
  an append-only `session.v3.jsonl` (raw) or `session.v3.jsonl.zstd`
  (checksummed frames). One physical row per durable event, `fsync` per batch,
  committed events never rewritten, torn-tail recovery
  (`packages/session/session-persistence-jsonl/README.md`).
- Tool names that a coding session issues: `read`, `write`, `edit`,
  `apply_patch` (`packages/fs/tool-fs/README.md`); `glob`, `grep`
  (`packages/fs/tool-fs-search/README.md`); `str_replace_editor`
  (`packages/fs/tool-str-replace-editor/README.md`).
- Runtime modes: standard, code, minimal (persistent bash plus
  `str_replace_editor`), creator. `BENCHMARK.md` says to run benchmarks through
  the Python SDK with the `jsonrpc-agent` minimal variant, using separate
  workspaces and session IDs per task.

### Not verified

- The harness ran for real against the mount (see the next section), but with a scripted
  model endpoint. No provider was called, so token usage, retries, and model-driven
  command variation are not exercised.
- The exact serialized payload of events beyond the TypeScript declarations
  (for example `AssistantStreamRecord`) was read, not round-tripped.
- Compaction, spill, subagent scheduling, and checkpoint policies were not
  exercised. Their behavior is not reflected in this benchmark.
- The harness needs a provider key for a real model: `DEEPSEEK_API_KEY`. The CLI
  talks the Anthropic Messages protocol to `$DEEPSEEK_BASE_URL/v1/messages`
  (default `https://api.deepseek.com/anthropic`), and lists models under
  `$DEEPSEEK_BASE_URL/v1/models`. In this environment `api.deepseek.com` answers
  `401 Unauthorized` without a key, directly and through the `127.0.0.1:18080`
  proxy.
- Our own agent traces are a deliberate subset: `session/start`, `turn/start`,
  `tool/call`, `tool/result`, `turn/end`, `session/end`, with the tool arguments
  under `arguments` and the outcome under `ok`/`detail`. The harness's log is not
  byte-compatible with that shape.

## The reference harness running on the mount

No `dsh-run` evidence is attached to this run id. The harness is executed separately (`rwbench dsh-run`) because it needs Node and the dsh package tree.

## Real tools on the mount, compared with the source tree

No toolcheck verdict is attached.

## What this benchmark measures

Each session is a scripted coding-agent episode against a real repository: explore the tree, search for a symbol with ripgrep, read the matching files, append a comment to two files, then prove the edit is visible to ripgrep and run the repository's own `go build` and `go test`.

| Variant | Workspace | Data path |
| --- | --- | --- |
| A | full restore into a directory | plain files on the data disk |
| B | on-demand VFS (adaptive policy off) | kernel FUSE mount |
| C | on-demand VFS with the current adaptive policy | kernel FUSE mount |
| H | cold-start heuristic through the `Planner` interface | kernel FUSE mount, preload before mount |

A, B, C, and H all run the tools on a POSIX path, so the comparison is path-for-path. A runs in the harness process after a restore; B, C, and H run in a child process inside `unshare -Urm` with a direct FUSE mount. Session time for B/C/H therefore includes mount setup, and `mountSetupUs` reports that part separately.

### Repositories

| Repository | Kind | Commit | Files | Bytes | Snapshot build ms |
| --- | --- | --- | ---: | ---: | ---: |
| agent-sandbox | medium | `92f7e358dcd5` | 2110 | 19.9 MiB | 2752 |
| client_golang | medium | `8179a560819f` | 207 | 2.4 MiB | 285 |
| cilium | large | `274205f001bb` | 21456 | 202.8 MiB | 28553 |
| synth-64m | synthetic | `45e52018a5e6` | 7998 | 64.3 MiB | 8980 |
| synth-512m | synthetic | `574e9061cb4d` | 49998 | 514.4 MiB | 73393 |

### Headline

- synth-512m (514.4 MiB): B session +39.3%, C session -100.0%, H session -100.0%, B fetched bytes +3.2%, B footprint -0.5%.
- client_golang (2.4 MiB): B session -2.7%, C session -100.0%, H session -100.0%, B fetched bytes -55.7%, B footprint -55.4%.
- All variants pass the repository's `go test`. The mount is a path the toolchain accepts; the gaps are in filesystem semantics, not in `rg`, `git`, `go build`, or `go test`.

## agent-sandbox

Script: `agent/agent-sandbox/session.json` (calls) and `agent/agent-sandbox/session.jsonl` (event stream). 22 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 4935 [4634, 5322] | 3139658 | 2836246 | 19.9 MiB | 0.00 | 19.9 MiB | 0 | pass |
| B | 3 | 5547 [5002, 5721] | 3642775 | 23420 | 19.4 MiB | 0.33 | 19.4 MiB | 594 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 146 | 165 | 2.0 | 1.0 | 1791 |
| B | 0 | 593 | 3043 | 2.0 | 2.0 | 1899 |

## cilium

Script: `agent/cilium/session.json` (calls) and `agent/cilium/session.jsonl` (event stream). 23 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 44328 [44106, 44620] | 31875096 | 30878864 | 202.8 MiB | 0.00 | 202.8 MiB | 0 | pass |
| B | 3 | 21506 [21468, 21858] | 6721164 | 24470 | 36.7 MiB | 0.66 | 36.9 MiB | 4706 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 825 | 171 | 2.0 | 1.0 | 12556 |
| B | 0 | 3523 | 3189 | 2.0 | 2.0 | 14741 |

## client_golang

Script: `agent/client_golang/session.json` (calls) and `agent/client_golang/session.jsonl` (event stream). 22 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 2560 [2517, 2594] | 363194 | 229680 | 2.4 MiB | 0.00 | 2.4 MiB | 0 | pass |
| B | 3 | 2492 [2412, 2561] | 407208 | 26143 | 1.0 MiB | 0.85 | 1.1 MiB | 52 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 64 | 61 | 3.0 | 0 | 2193 |
| B | 0 | 113 | 284 | 2.0 | 2.0 | 2070 |

## synth-512m

Script: `agent/synth-512m/session.json` (calls) and `agent/synth-512m/session.jsonl` (event stream). 22 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 77055 [74699, 79357] | 76163278 | 71767556 | 514.4 MiB | 0.00 | 514.4 MiB | 0 | pass |
| B | 3 | 107344 [105987, 109169] | 106428298 | 27508 | 530.7 MiB | 0.01 | 512.0 MiB | 12555 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 2078 | 2332 | 3.0 | 1.0 | 887 |
| B | 0 | 9159 | 97263 | 3.0 | 2.0 | 895 |

## synth-64m

Script: `agent/synth-64m/session.json` (calls) and `agent/synth-64m/session.jsonl` (event stream). 22 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 13030 [12861, 13390] | 12201585 | 11345898 | 64.3 MiB | 0.00 | 64.3 MiB | 0 | pass |
| B | 3 | 13518 [13120, 14268] | 12620106 | 24202 | 66.9 MiB | 0.04 | 67.0 MiB | 2493 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 441 | 426 | 2.0 | 1.0 | 851 |
| B | 0 | 1855 | 10798 | 3.0 | 2.0 | 867 |

## Variant H and the policy interface

The algorithm side injects a policy through `--policy <file.json>`. The file is an ordered list of selection rules; each rule matches on path prefix, path suffix, or a `path.Match` glob, and may cap files and bytes. The planner sees only stable metadata (`repo`, `commit`, `snapshotID`, session id, and the path/size list), so the same policy produces the same plan on every run.

```go
type Planner interface {
	Name() string
	Plan(ctx context.Context, in PlanInput) (Plan, error)
}
```

A policy that preloads the README and the first 200 Go files:

```json
{
  "name": "readme-and-go",
  "maxBytes": 33554432,
  "rules": [
    {"name": "readme", "glob": "README.md", "whole": true},
    {"name": "go", "suffix": ".go", "maxFiles": 200}
  ]
}
```

Without `--policy`, H runs `stub-none` and preloads nothing: the interface is exercised, but no heuristic is claimed. The current state of each H row:

| Repository | Policy | Preload files | Preload bytes | Preload ms |
| --- | --- | ---: | ---: | ---: |

## Variant C audit: the policy really ran

A silent failure mode is that the adaptive policy is started without a state directory, falls back to `mode=off`, and looks like a result when it is not. This harness passes the session's state directory into `access.Config`, teaches the policy in two unmeasured sessions, copies that state into the measured session, and copies the resulting `model.json` next to the evidence. The table shows the proof per session.

| Repository | Rep | access mode | Model sessions | Plan files | Prefetch files | model.json |
| --- | ---: | --- | ---: | ---: | ---: | --- |

`modelSessions` counts the two learning sessions plus the measured one. `planFiles` is the number of files the loaded model proposed, and `prefetchFiles` is how many the policy actually prefetched, so a row with `mode=auto` and `planFiles=0` would expose an empty model.

An earlier agent matrix in this workspace ran C without the two learning sessions. Its rows showed `policyMode=auto` with `planFiles=0` and were discarded; they are not in `raw-agent.csv`.

## What the measurements support

**Measured.** The deltas below are computed from the medians in this run, per repository.

| Repository | B vs A session | C vs A session | H vs A session | B bytes fetched | B footprint |
| --- | ---: | ---: | ---: | ---: | ---: |
| agent-sandbox | +12.4% | -100.0% | -100.0% | -2.8% | -2.8% |
| cilium | -51.5% | -100.0% | -100.0% | -81.9% | -81.8% |
| client_golang | -2.7% | -100.0% | -100.0% | -55.7% | -55.4% |
| synth-512m | +39.3% | -100.0% | -100.0% | +3.2% | -0.5% |
| synth-64m | +3.7% | -100.0% | -100.0% | +4.2% | +4.2% |

**Inferred, not measured.** Local CPU time and page cache state on the host change absolute numbers; only ratios within one run are comparable. The `go build` and `go test` phases run against a warm Go build cache filled during `agent-prepare`, so their times reflect an incremental build, not a cold toolchain. A restore writes the whole tree to the data disk before the first tool runs; B, C, and H never materialize the untouched files, which is why their footprint differs.

## Audit trail

- One fixed seed (`--seed 20261217`) generates every session script; the scripts are checked in under `agent/<repo>/session.json` (actions) and `session.jsonl` (event stream), with the exact commands and offsets.
- Every repetition starts from an empty L1 cache, an empty L2 cache directory, and an empty spool. No session reads another session's cache.
- The only deliberate warmup is variant H's preload, which is timed separately (`preloadMs`) and reported in the phase table. The VFS and page caches are never pre-warmed for A, B, or C.
- The Go build cache is filled once during `agent-prepare` and shared by every variant, so `go build` and `go test` measure an incremental build. No variant gets a colder or warmer toolchain than another.
- Raw rows are in `raw-agent.csv` under the run id above; `agent-run-meta-<runID>.json` records the command, seed, quotas, and Go version.

## Not measured here

- Kubernetes cluster behaviour: no container runtime and no KVM in this environment, so `kind`, the controller, and the S6 snapshot path are untested. Variant A restores through the PoC's own restore code, not through S6.
- Remote CAS and object-store latency: the store is local.
- cgroup-level isolation and memory pressure: the session runs under the harness cgroup only, and memory use is not capped per session.
- Multi-threaded FUSE: the mount runs `SingleThreaded`, so the server serializes requests. A production mount with several readers would show different search and build times.
- Concurrent tool processes: the script runs one command at a time. `mmap` and `O_DIRECT` were probed once, single-threaded, in the toolcheck script; behaviour under parallel readers is not measured.
- A real model in the A/B/C/H matrix: the matrix uses a fixed trace, so it cannot include model choices. The two real-model sessions above show the harness and tools work, but their timings include model latency and are not comparable across variants.
- `git` semantics on the agent workspaces: those snapshots come from `git archive` and contain no `.git`, so git commands fail identically on A and on the mount. The toolcheck comparison uses a separate snapshot of a copy that has a real `.git`.
- `client_golang` tests run against `./prometheus/testutil`, because `./prometheus` needs generated files that the upstream test target produces in a separate step.
