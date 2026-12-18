#!/usr/bin/env python3
"""Summarize DeepSeek Harness runs recorded by `rwbench dsh-run`.

The harness writes one decompressed session log and one run.json per tier. This
script folds them into one row per run: wall time, tokens, tool calls, model,
and the VFS counters the mount child reported. It reads only local artifacts;
it never contacts the model provider.

Usage:
  python3 summarize_dsh.py --results <results-dir> --run-id <run-id> [--csv out.csv]
"""

from __future__ import annotations

import argparse
import csv
import json
import os
import sys


def read_events(path: str) -> list[dict]:
    events = []
    with open(path, encoding="utf-8") as handle:
        for line in handle:
            line = line.strip()
            if line:
                events.append(json.loads(line))
    return events


def summarize(results: str, run_id: str) -> list[dict]:
    trace_dir = os.path.join(results, "agent-traces", run_id, "dsh")
    rows = []
    for name in sorted(os.listdir(trace_dir)):
        if not name.endswith(".run.json"):
            continue
        repo = name[: -len(".run.json")]
        run = json.load(open(os.path.join(trace_dir, name), encoding="utf-8"))
        session_path = os.path.join(trace_dir, repo + ".session.jsonl")
        events = read_events(session_path) if os.path.exists(session_path) else []
        input_tokens = output_tokens = cache_read = 0
        model = provider = ""
        tool_calls = 0
        tools: list[str] = []
        final_text = ""
        for event in events:
            kind = event.get("type")
            data = event.get("data") or {}
            if kind == "request/header":
                config = (data.get("header") or {}).get("config") or {}
                model = config.get("model", model)
                provider = config.get("provider", provider)
            elif kind == "tool/call":
                tool_calls += 1
                tools.append(data.get("name", ""))
            elif kind == "assistant/message":
                usage = data.get("usage") or {}
                input_tokens += int(usage.get("inputTokens") or 0)
                output_tokens += int(usage.get("outputTokens") or 0)
                cache_read += int(usage.get("cacheReadTokens") or 0)
                for block in (data.get("message") or {}).get("content") or []:
                    if block.get("type") == "text" and block.get("text"):
                        final_text = block["text"]
        rows.append(
            {
                "repo": repo,
                "runID": run_id,
                "model": model,
                "provider": provider,
                "durationMs": run.get("durationMs", 0),
                "mountSetupUs": run.get("mountSetupUs", 0),
                "dirLoads": run.get("dirLoads", 0),
                "bytesFetched": run.get("bytesFetched", 0),
                "diskFootprintBytes": run.get("diskFootprintBytes", 0),
                "toolCalls": tool_calls,
                "tools": ",".join(tools),
                "inputTokens": input_tokens,
                "outputTokens": output_tokens,
                "cacheReadTokens": cache_read,
                "exitCode": run.get("exitCode", -1),
                "finalTextChars": len(final_text),
                "sessionLogBytes": os.path.getsize(session_path) if os.path.exists(session_path) else 0,
            }
        )
    return rows


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--results", required=True)
    parser.add_argument("--run-id", required=True)
    parser.add_argument("--csv", default="")
    args = parser.parse_args()
    rows = summarize(args.results, args.run_id)
    if not rows:
        print(f"no dsh runs for {args.run_id}", file=sys.stderr)
        return 1
    if args.csv:
        with open(args.csv, "w", newline="", encoding="utf-8") as handle:
            writer = csv.DictWriter(handle, fieldnames=list(rows[0].keys()))
            writer.writeheader()
            writer.writerows(rows)
    for row in rows:
        print(
            f"{row['repo']:<14} {row['durationMs']:>6}ms fetch={row['bytesFetched']:>9} "
            f"dirs={row['dirLoads']:>6} tools={row['toolCalls']:>3} "
            f"in={row['inputTokens']:>6} out={row['outputTokens']:>5} exit={row['exitCode']}"
        )
    return 0


if __name__ == "__main__":
    sys.exit(main())
