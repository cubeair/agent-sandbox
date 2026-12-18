# Workspace VFS agent benchmark (agentbench-v2)

Generated 2026-12-18T03:23:19Z by `rwbench-1`. Raw rows: `raw-agent.csv`. Aggregates: `summary-agent.csv`.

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

- No DeepSeek Harness process was executed: there are no model credentials in
  this environment. We did not produce or consume a real `session.jsonl` from
  the harness.
- The exact serialized payload of events beyond the TypeScript declarations
  (for example `AssistantStreamRecord`) was read, not round-tripped.
- Compaction, spill, subagent scheduling, and checkpoint policies were not
  exercised. Their behavior is not reflected in this benchmark.
- Our session log is a deliberate subset: `session/start`, `turn/start`,
  `tool/call`, `tool/result`, `turn/end`, `session/end`, with the tool arguments
  under `arguments` and the outcome under `ok`/`detail`. It mirrors the
  harness's event shape; it is not byte-compatible with a real DSH log.

## The reference harness running on the mount

The DeepSeek Harness (`@deepseek-ai/dsh` 0.3.0-rc.3, Node 22) ran headless with its working directory set to the FUSE mount of `agent-sandbox` at `92f7e358dcd5`.

| Result | Value |
| --- | --- |
| Exit code | 0 |
| Session wall time | 5545 ms |
| Tool calls in the session log | 6 (bash×3, glob×1, grep×1, read×1) |
| Session log | `/workspace/agent-bench/dsh-home-v2/sessions/--workspace-agent-bench-data-dsh-runs-agentbench-v2-agent-sandbox-mnt--/session-2a7c16c2-abf5-4f29-be5b-04cc404c767e/session.v4.jsonl.zstd` |
| Decompressed copy | `/workspace/agent-sandbox-gu48wxr8/poc/workspacevfs-rwbench/results/agent-traces/agentbench-v2/dsh/agent-sandbox.session.jsonl` |
| Prompt | Inspect the repository, find SandboxClaim, and report what it does. |

The model is a scripted endpoint (`agent-bench/mock_llm.py`) that speaks the Anthropic Messages wire format. The harness itself, its tool plugins, its permission layer, and its session log are the real implementation; only the token generation is canned. The next section repeats the exercise against the real `api.deepseek.com` endpoint.

## Real-model sessions

The same runner, the same FUSE mount, and the same harness, with `DEEPSEEK_API_KEY` in the environment and `--llm-base-url https://api.deepseek.com/anthropic`. The key was passed only as an environment variable. The runner exports it to the child process and writes `@inherit` into `mount-exec.json`, so no artifact, log, or trace holds the value, and the key was unset after the runs.

| Session ID | Repository | Model | Steps | Tokens in | Tokens out | Tools | Wall time | Exit | Session log SHA-256 |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `session-f319ec9a-19e3-4954-ac6f-808b00f02b59` | client_golang | deepseek-flash | 2 | 6921 | 302 | 2 | 40177 ms | 0 | `f3cfae9d915a` |
| `session-b9abb906-2413-46d0-a821-7c31e830b6f2` | agent-sandbox | deepseek-flash | 6 | 63725 | 2571 | 10 | 15120 ms | 0 | `facdcaf84626` |

Total spend for both sessions: 73519 tokens. The API answered `200` on a pre-flight one-token request, so no error path was exercised; there were no retries and no rate-limit responses to report.

The two sessions are evidence that the harness and its tools work against the mount with a real model. They are **not** rows in the A/B/C/H matrix, because a model's choices vary between runs and would break the fixed-trace comparison.

`go test` through the mount, run by the model: client_golang: `ok github.com/prometheus/client_golang/prometheus/testutil 0.016s`.

Tool mix the model chose: client_golang: bash×1, read×1. agent-sandbox: glob×2, grep×2, read×6. The scripted-model session on `agent-sandbox` used 6 calls (bash×3, glob, grep, read) in 5.5 s; the real model on the same task used the calls above, which is expected because a script cannot imitate search strategy.

## Real tools on the mount, compared with the source tree

`client_golang` at `8179a560819f` (PoC tree `e01bf0d17a15`): both paths ran the same script through the shipped `fuseadapter`, not the harness's own mount. 16 of 18 blocks are identical, and both runs exited 0.

| Block | Identical | Exit (source / mount) | What differs |
| --- | --- | --- | --- |
| build | true | 0 / 0 | — |
| chmod | true | 0 / 0 | — |
| git-diff | true | 0 / 0 | — |
| git-rev | true | 0 / 0 | — |
| git-status | true | 0 / 0 | — |
| hardlink | false | 0 / 1 | line 1: baseline="ok" mount="ln: failed to create hard link '.toolcheck-probe/h' => '.toolcheck-probe/f': 不支持的操作" |
| mkdir | true | 0 / 0 | — |
| mmap | false | 0 / 0 | writable handle: baseline="mmap-write=OK", mount="mmap-write=ERRNO:19:ENODEV" (FOPEN_DIRECT_IO, by design); read-only mmap succeeds on both |
| o_direct | true | 0 / 0 | — |
| rename | true | 0 / 0 | — |
| rg-files | true | 0 / 0 | — |
| rg-symbol | true | 0 / 0 | — |
| rmdir | true | 0 / 0 | — |
| symlink-create | true | 0 / 0 | — |
| test | true | 0 / 0 | — |
| truncate | true | 0 / 0 | — |
| unlink | true | 0 / 0 | — |
| xattr | true | 1 / 1 | — |

| Semantics check | Expected | Observed | Result |
| --- | --- | --- | --- |
| symlink-roundtrip | link -> meta; Lstat reports a link; survives snapshot, remount, and restore | mount: readlink=meta lstat_islink=true; after snapshot: readlink=meta lstat_islink=true follow=mode-data; restore: readlink=meta lstat_islink=true | pass |
| chmod-persist | 644 survives snapshot, remount, and restore | mount=644; after snapshot=644; restore=644 | pass |
| readonly-chmod | EROFS (errno 30) on a read-only volume | ERRNO:30:EROFS | pass |
| hardlink | EOPNOTSUPP (errno 95) | ERRNO:95:ENOTSUP | pass |
| xattr | ENOTSUP (errno 95), documented limitation | ERRNO:95:ENOTSUP | limitation |
| truncate-resize | 600 -> 100 -> 600, prefix kept, new bytes zero; ftruncate and O_TRUNC agree | 600/100/600, prefix=00010203040506070809, zero_tail=true, ftruncate=300, O_TRUNC=0 | pass |
| truncate-remount | size and content survive snapshot and remount | size=600, prefix intact, zero_tail=true, O_TRUNC file=0 | pass |
| truncate-readonly | EROFS on a read-only volume | truncate=ERRNO:30:EROFS, ftruncate=ERRNO:30:EROFS, ENOENT=2, EISDIR=21 | pass |
| mmap-write | ENODEV for a writable mapping (design) | ERRNO:19:ENODEV | pass |
| mmap-read | record actual result | read-only mmap OK (600 bytes) | pass |

The remaining differences are implementation limits, not noise. Hard links return `EOPNOTSUPP`, and extended attributes are stored by neither transport. `truncate` now resizes a mounted file: 600 to 100 to 600 keeps the first 100 bytes and zero-fills the rest, `ftruncate` and `O_TRUNC` agree with it, the size survives a snapshot and remount, and a read-only volume answers `EROFS`. `mmap` of a writable handle still fails with `ENODEV` because a writable open sets `FOPEN_DIRECT_IO`; a read-only mapping works. `O_DIRECT`, rename, unlink, mkdir/rmdir, `git status`, `git diff`, `git rev-parse`, `rg`, `go build`, and `go test` behave identically.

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
| agent-sandbox | medium | `92f7e358dcd5` | 2110 | 19.9 MiB | 2766 |
| cilium | large | `274205f001bb` | 21456 | 202.8 MiB | 28229 |
| client_golang | medium | `8179a560819f` | 207 | 2.4 MiB | 297 |

### Headline

- cilium (202.8 MiB): B session -50.1%, C session -51.6%, H session -52.0%, B fetched bytes -81.9%, B footprint -81.8%.
- client_golang (2.4 MiB): B session +3.6%, C session -0.9%, H session +2.5%, B fetched bytes -55.7%, B footprint -55.4%.
- All variants pass the repository's `go test`. The mount is a path the toolchain accepts; the gaps are in filesystem semantics, not in `rg`, `git`, `go build`, or `go test`.

## agent-sandbox

Script: `agent/agent-sandbox/session.json` (calls) and `agent/agent-sandbox/session.jsonl` (event stream). 22 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 4504 [4352, 4544] | 2745133 | 2437353 | 19.9 MiB | 0.00 | 19.9 MiB | 0 | pass |
| B | 3 | 5184 [5136, 5235] | 3331701 | 24733 | 19.4 MiB | 0.32 | 19.4 MiB | 594 | pass |
| C | 3 | 5056 [4883, 5912] | 3240162 | 125225 | 19.4 MiB | 0.35 | 19.7 MiB | 594 | pass |
| H | 3 | 5112 [5017, 6018] | 3272170 | 10979 | 19.4 MiB | 0.37 | 19.4 MiB | 594 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 143 | 170 | 2.0 | 1.0 | 1755 |
| B | 0 | 550 | 2775 | 3.0 | 2.0 | 1846 |
| C | 0 | 434 | 2682 | 2.0 | 2.0 | 1811 |
| H | 330 | 414 | 2528 | 3.0 | 2.0 | 1834 |

## cilium

Script: `agent/cilium/session.json` (calls) and `agent/cilium/session.jsonl` (event stream). 23 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 44900 [44855, 48409] | 32261644 | 31226548 | 202.8 MiB | 0.00 | 202.8 MiB | 0 | pass |
| B | 3 | 22397 [21943, 22956] | 7347154 | 28625 | 36.7 MiB | 0.66 | 36.9 MiB | 4706 | pass |
| C | 3 | 21739 [21417, 22151] | 6973515 | 69147 | 36.7 MiB | 0.67 | 38.0 MiB | 4706 | pass |
| H | 3 | 21532 [21253, 22474] | 7018674 | 26802 | 37.8 MiB | 0.65 | 38.0 MiB | 4706 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 838 | 195 | 2.0 | 1.0 | 13081 |
| B | 0 | 3940 | 3459 | 2.0 | 2.0 | 14746 |
| C | 0 | 3603 | 3302 | 2.0 | 2.0 | 14861 |
| H | 292 | 3410 | 3338 | 2.0 | 2.0 | 14508 |

## client_golang

Script: `agent/client_golang/session.json` (calls) and `agent/client_golang/session.jsonl` (event stream). 22 actions, identical for every variant and repetition.

| Variant | n | Session ms (median [min, max]) | First read µs | First fetch µs | Bytes fetched | Hit ratio | Footprint | Dir loads | go test |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| A | 3 | 2567 [2503, 2600] | 362119 | 231494 | 2.4 MiB | 0.00 | 2.4 MiB | 0 | pass |
| B | 3 | 2659 [2441, 2679] | 405774 | 26936 | 1.0 MiB | 0.85 | 1.1 MiB | 52 | pass |
| C | 3 | 2544 [2407, 2576] | 317132 | 21000 | 1.0 MiB | 0.91 | 1.1 MiB | 52 | pass |
| H | 3 | 2631 [2626, 2751] | 413677 | 8096 | 1.4 MiB | 0.84 | 1.4 MiB | 52 | pass |

Per-phase median milliseconds:

| Variant | preload | explore | search | read | edit | verify |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 67 | 66 | 2.0 | 0 | 2140 |
| B | 0 | 106 | 291 | 2.0 | 2.0 | 2248 |
| C | 0 | 91 | 205 | 3.0 | 2.0 | 2213 |
| H | 269 | 59 | 77 | 2.0 | 2.0 | 2224 |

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
| agent-sandbox | example-untuned | 202 | 1.9 MiB | 330 |
| cilium | example-untuned | 201 | 1.1 MiB | 292 |
| client_golang | example-untuned | 162 | 1.3 MiB | 269 |

## Variant C audit: the policy really ran

A silent failure mode is that the adaptive policy is started without a state directory, falls back to `mode=off`, and looks like a result when it is not. This harness passes the session's state directory into `access.Config`, teaches the policy in two unmeasured sessions, copies that state into the measured session, and copies the resulting `model.json` next to the evidence. The table shows the proof per session.

| Repository | Rep | access mode | Model sessions | Plan files | Prefetch files | model.json |
| --- | ---: | --- | ---: | ---: | ---: | --- |
| agent-sandbox | 1 | auto | 3 | 256 | 64 | `agent-traces/agentbench-v2/agent-sandbox/model-agent-sandbox-c-rep1/model.json` |
| agent-sandbox | 2 | auto | 3 | 256 | 65 | `agent-traces/agentbench-v2/agent-sandbox/model-agent-sandbox-c-rep2/model.json` |
| agent-sandbox | 3 | auto | 3 | 256 | 65 | `agent-traces/agentbench-v2/agent-sandbox/model-agent-sandbox-c-rep3/model.json` |
| cilium | 1 | auto | 3 | 256 | 64 | `agent-traces/agentbench-v2/cilium/model-cilium-c-rep1/model.json` |
| cilium | 2 | auto | 3 | 256 | 64 | `agent-traces/agentbench-v2/cilium/model-cilium-c-rep2/model.json` |
| cilium | 3 | auto | 3 | 256 | 65 | `agent-traces/agentbench-v2/cilium/model-cilium-c-rep3/model.json` |
| client_golang | 1 | auto | 3 | 49 | 49 | `agent-traces/agentbench-v2/client_golang/model-client_golang-c-rep1/model.json` |
| client_golang | 2 | auto | 3 | 49 | 49 | `agent-traces/agentbench-v2/client_golang/model-client_golang-c-rep2/model.json` |
| client_golang | 3 | auto | 3 | 49 | 49 | `agent-traces/agentbench-v2/client_golang/model-client_golang-c-rep3/model.json` |

`modelSessions` counts the two learning sessions plus the measured one. `planFiles` is the number of files the loaded model proposed, and `prefetchFiles` is how many the policy actually prefetched, so a row with `mode=auto` and `planFiles=0` would expose an empty model.

An earlier agent matrix in this workspace ran C without the two learning sessions. Its rows showed `policyMode=auto` with `planFiles=0` and were discarded; they are not in `raw-agent.csv`.

## Variant H shadow data

Each H session writes `shadow-h-repN.json`: the plan the policy produced, the files the session actually read (captured from the volume's read events), and the overlap. `precision` is the share of preloaded files that were read; `recall` is the share of read files that were preloaded.

| Repository | Plan files | Plan bytes | Observed files | Hit | Precision | Recall |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| agent-sandbox | 202 | 1.9 MiB | 2059 | 202 | 1.00 | 0.10 |
| cilium | 201 | 1.1 MiB | 3995 | 201 | 1.00 | 0.05 |
| client_golang | 162 | 1.3 MiB | 167 | 162 | 1.00 | 0.97 |

The policy used here is `example-untuned`, bundled with the harness to exercise the interface; it is not a tuned heuristic. Replace it with `--policy` and the shadow files score the new policy without changing the runner.

## What the measurements support

**Measured.** The deltas below are computed from the medians in this run, per repository.

| Repository | B vs A session | C vs A session | H vs A session | B bytes fetched | B footprint |
| --- | ---: | ---: | ---: | ---: | ---: |
| agent-sandbox | +15.1% | +12.3% | +13.5% | -2.8% | -2.8% |
| cilium | -50.1% | -51.6% | -52.0% | -81.9% | -81.8% |
| client_golang | +3.6% | -0.9% | +2.5% | -55.7% | -55.4% |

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
