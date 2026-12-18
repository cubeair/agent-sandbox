#!/usr/bin/env bash
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Reproduces the real-world benchmark end to end. Everything the run writes
# lives under $DATA (default /workspace/wsvfs-rw); the deliverables (traces,
# CSV, report) live under this module's results/ directory.
#
# Environment overrides:
#   REPS=3 CLASSES=locate,fix,bulk VARIANTS=A,B,C MODES=proc,mount
#   REPOS=agent-sandbox,cilium
#   AGENT_REPOS=agent-sandbox,cilium,client_golang AGENT_VARIANTS=A,B,C,H
#   AGENT_POLICY=/path/to/policy.json (variant H preload rules; defaults to agent-bench/policy-example.json)
#   TOOLCHECK_REPO=client_golang
#   DSH_BIN=<prefix>/node_modules/@deepseek-ai/dsh/lib/bin.js (runs the real
#   DeepSeek Harness against the mount; needs Node >= 22 and a scripted model
#   endpoint, which the harness starts itself)
#   DSH_HOME=<dir> DSH_PERMISSION_MODE=danger-full-access
#   DATA=/workspace/wsvfs-rw RESULTS=<repo>/poc/workspacevfs-rwbench/results
#   POC_ROOT=/path/to/tree/with/poc/workspacevfs (build tree when this harness is
#   outside a checkout that has the PoC, e.g. the delivered repository)
#   SKIP_PREPARE=1 SKIP_VERIFY=1 SKIP_AUDIT=1 SKIP_AGENT=1
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd "$here/../.." && pwd)

# The delivered repository does not carry the PoC packages, so the harness can
# live outside a checkout that has poc/workspacevfs. In that case it builds in
# POC_ROOT, which must contain the PoC sources.
build_dir=$here
if [ ! -d "$repo_root/poc/workspacevfs" ]; then
  POC_ROOT=${POC_ROOT:-/workspace/agent-bench/poc}
  if [ ! -d "$POC_ROOT/poc/workspacevfs" ]; then
    echo "error: found no poc/workspacevfs under $repo_root or $POC_ROOT." >&2
    echo "       Set POC_ROOT to a tree that contains poc/workspacevfs." >&2
    exit 1
  fi
  build_dir=$POC_ROOT/poc/workspacevfs-rwbench
  mkdir -p "$build_dir"
  cp -a "$here"/*.go "$here/go.mod" "$build_dir"/
  cp -a "$here/go.sum" "$build_dir"/ 2>/dev/null || true
  cp -a "$here/agent-bench" "$build_dir"/
  repo_root=$POC_ROOT
  echo "== building in $build_dir (POC_ROOT=$POC_ROOT) =="
fi

export GOCACHE=${GOCACHE:-/workspace/.cache/go-build}
export GOMODCACHE=${GOMODCACHE:-/workspace/.cache/gomod}
export GOFLAGS=${GOFLAGS:--mod=mod}
mkdir -p "$GOCACHE" "$GOMODCACHE"

DATA=${DATA:-/workspace/wsvfs-rw}
RESULTS=${RESULTS:-$here/results}
BIN=${WSVFS_RWBENCH_BIN:-$DATA/bin/rwbench}
REPOS=${REPOS:-agent-sandbox,cilium}
AGENT_REPOS=${AGENT_REPOS:-agent-sandbox,cilium,client_golang}
AGENT_VARIANTS=${AGENT_VARIANTS:-A,B,C,H}
CLASSES=${CLASSES:-locate,fix,bulk}
VARIANTS=${VARIANTS:-A,B,C}
MODES=${MODES:-proc,mount}
REPS=${REPS:-3}
AUDIT_REPO=${AUDIT_REPO:-cilium}
AUDIT_CLASS=${AUDIT_CLASS:-bulk}
AUDIT_CONCURRENCY=${AUDIT_CONCURRENCY:-1,2,4}
RUN_ID=${RUN_ID:-run-$(date -u +%Y%m%dT%H%M%S)}

mkdir -p "$DATA/bin" "$RESULTS"

echo "== build =="
(cd "$build_dir" && go build -o "$BIN" .)

if [ ! -e /dev/fuse ]; then
  echo "== /dev/fuse is missing; creating it (needs sudo) =="
  sudo mknod /dev/fuse c 10 229
  sudo chmod 666 /dev/fuse
fi

if [ -z "${SKIP_PREPARE:-}" ]; then
  echo "== prepare =="
  "$BIN" prepare --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --snapshot-reps 3
fi

if [ -z "${SKIP_VERIFY:-}" ]; then
  echo "== verify =="
  "$BIN" verify --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --repos "$REPOS"
fi

echo "== run ($RUN_ID) =="
"$BIN" run --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --run-id "$RUN_ID" \
  --repos "$REPOS" --classes "$CLASSES" --variants "$VARIANTS" --modes "$MODES" --reps "$REPS"

if [ -z "${SKIP_BOUNDED:-}" ]; then
  echo "== bounded cache: cilium bulk with a 64 MiB quota ($RUN_ID-bounded64) =="
  "$BIN" run --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --run-id "$RUN_ID-bounded64" \
    --repos cilium --classes bulk --variants A,B,C --modes proc --reps "${REPS}" \
    --cache-bytes $((64<<20)) --memory-bytes $((64<<20))
fi

if [ -z "${SKIP_AUDIT:-}" ]; then
  echo "== audit =="
  "$BIN" audit --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" \
    --repo "$AUDIT_REPO" --class "$AUDIT_CLASS" --concurrency "$AUDIT_CONCURRENCY"
  "$BIN" fold --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" \
    --repo "$AUDIT_REPO" --class "$AUDIT_CLASS"
fi

echo "== report =="
"$BIN" report --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --run-id "$RUN_ID"
if [ -z "${SKIP_BOUNDED:-}" ]; then
  "$BIN" report --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" \
    --run-id "$RUN_ID-bounded64" --out "$RESULTS/report-bounded64.md" --summary "$RESULTS/summary-bounded64.csv"
fi

if [ -z "${SKIP_AGENT:-}" ]; then
  echo "== agent benchmark =="
  "$BIN" agent-prepare --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" \
    --repos "$AGENT_REPOS" --seed 20261217
  "$BIN" agent-run --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --run-id "$RUN_ID" \
    --repos "$AGENT_REPOS" --variants "$AGENT_VARIANTS" --reps "$REPS" \
    --policy "${AGENT_POLICY:-$here/agent-bench/policy-example.json}"
  echo "== tool-level comparison =="
  "$BIN" toolcheck --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" \
    --repo "${TOOLCHECK_REPO:-client_golang}" --run-id "$RUN_ID"
  echo "== DeepSeek Harness on the mount =="
  if [ -n "${DSH_BIN:-}" ]; then
    "$BIN" dsh-run --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --run-id "$RUN_ID" \
      --repo "${DSH_REPO:-agent-sandbox}" --dsh-bin "$DSH_BIN" \
      --dsh-home "${DSH_HOME:-$DATA/dsh-home}" --permission-mode "${DSH_PERMISSION_MODE:-danger-full-access}"
  else
    echo "skip: set DSH_BIN to <prefix>/node_modules/@deepseek-ai/dsh/lib/bin.js to run the harness"
  fi
  "$BIN" agent-report --repo-root "$repo_root" --data "$DATA" --results "$RESULTS" --run-id "$RUN_ID"
fi

echo "== done =="
echo "raw:    $RESULTS/raw.csv"
echo "report: $RESULTS/report.md"
if [ -z "${SKIP_AGENT:-}" ]; then
  echo "agent raw:    $RESULTS/raw-agent.csv"
  echo "agent report: $RESULTS/REPORT-agent.md"
fi
