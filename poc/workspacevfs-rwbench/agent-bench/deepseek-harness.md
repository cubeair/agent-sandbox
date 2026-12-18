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
