#!/usr/bin/env python3
"""Run the size-spectrum task through DeepSeek Harness on every tier.

Each tier is one `rwbench dsh-run` invocation against its snapshot. `--mode
mock` starts the bundled scripted endpoint, and `--mode real` points the
harness at the real Messages endpoint using DEEPSEEK_API_KEY from the
environment. The key is passed through the child environment only; this script
never writes it to disk.

Usage:
  python3 run_dsh.py --mode mock --results <results> --data <data> \
      --poc <poc-checkout> --dsh-bin <.../lib/bin.js> --run-id <id>
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import time

TIERS = ["client_golang", "agent-sandbox", "synth-64m", "cilium", "synth-512m"]


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--mode", choices=("mock", "real"), required=True)
    parser.add_argument("--results", required=True)
    parser.add_argument("--data", required=True)
    parser.add_argument("--poc", required=True)
    parser.add_argument("--dsh-bin", required=True)
    parser.add_argument("--run-id", required=True)
    parser.add_argument("--rwbench", default="/workspace/rwbench")
    parser.add_argument("--node-bin", default="/workspace/node-v26.15.1-linux-x64/bin")
    parser.add_argument("--repos", default=",".join(TIERS))
    parser.add_argument("--timeout", type=int, default=900)
    args = parser.parse_args()

    tasks = json.load(open(os.path.join(args.results, "dsh-tasks.json"), encoding="utf-8"))
    env = dict(os.environ)
    env["PATH"] = args.node_bin + ":" + env.get("PATH", "")
    env.setdefault("GOMODCACHE", "/workspace/go-mod")
    env.setdefault("GOCACHE", "/workspace/go-build")
    # Do not force -mod=mod: cilium carries a vendor directory, and the Go
    # toolchain selects it automatically. Forcing module mode made the mock run
    # download dependencies from the network, which is not part of the task.
    env.pop("GOFLAGS", None)
    if args.mode == "real":
        if not env.get("DEEPSEEK_API_KEY"):
            print("DEEPSEEK_API_KEY is not set", file=sys.stderr)
            return 2
        env["DEEPSEEK_BASE_URL"] = "https://api.deepseek.com/anthropic"

    log_dir = os.path.join(args.results, "dsh-logs")
    os.makedirs(log_dir, exist_ok=True)
    for repo in [name for name in args.repos.split(",") if name]:
        home = f"/workspace/dsh-homes/{args.run_id}-{repo}"
        subprocess.run(["rm", "-rf", home], check=True)
        command = [
            args.rwbench,
            "dsh-run",
            "--repo-root",
            args.poc,
            "--data",
            args.data,
            "--results",
            args.results,
            "--repo",
            repo,
            "--run-id",
            args.run_id,
            "--dsh-bin",
            args.dsh_bin,
            "--dsh-home",
            home,
            "--task",
            tasks[repo],
            "--timeout",
            str(args.timeout),
        ]
        if args.mode == "mock":
            command += [
                "--mock-script",
                os.path.join(args.results, "dsh-mock", repo + ".json"),
            ]
        else:
            command += ["--llm-base-url", env["DEEPSEEK_BASE_URL"]]
        log_path = os.path.join(log_dir, f"{args.run_id}-{repo}.log")
        start = time.time()
        with open(log_path, "w", encoding="utf-8") as log:
            try:
                result = subprocess.run(
                    command,
                    env=env,
                    stdout=log,
                    stderr=subprocess.STDOUT,
                    timeout=args.timeout + 300,
                )
                code = result.returncode
            except subprocess.TimeoutExpired:
                code = 124
        elapsed = time.time() - start
        print(f"{repo:<14} exit={code} wall={elapsed:.1f}s log={log_path}", flush=True)
        if code != 0:
            return code
    return 0


if __name__ == "__main__":
    sys.exit(main())
