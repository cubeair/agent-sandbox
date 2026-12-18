#!/bin/sh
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

# Runs one fixed battery of real tools in the current directory and prints a
# labelled transcript. The harness runs the same script on the source tree and
# on a mounted snapshot, then compares the transcripts block by block.
#
# Every block starts with "=== <name>" and ends with "=== exit <code>". Output
# that contains timing or absolute paths is normalised here, so a mismatch in
# the verdict means a real behavioural difference, not scheduling noise.

set -u

symbol=${TOOLCHECK_SYMBOL:-Collector}
testpkg=${TOOLCHECK_TEST_PKG:-./prometheus}

run() {
  name=$1
  shift
  printf '=== %s\n' "$name"
  "$@" 2>&1
  printf '=== exit %d\n' "$?"
}

run_shell() {
  name=$1
  script=$2
  printf '=== %s\n' "$name"
  sh -c "$script" 2>&1
  printf '=== exit %d\n' "$?"
}

run git-status git status --porcelain
run git-diff git diff
run git-rev git rev-parse HEAD
run_shell rg-symbol "rg -n -F '$symbol' prometheus | sort | head -20"
run_shell rg-files "rg --files prometheus | wc -l"
run build go build -buildvcs=false ./prometheus
run_shell test "go test -count=1 -buildvcs=false $testpkg 2>&1 | sed -e 's/[0-9][0-9.]*s$/TIME/' -e 's/^ok  .*/ok  PKG TIME/'"

# Semantics probes. A probe prints the raw errno text so the report can list
# what the mount does not support.
probe_dir=".toolcheck-probe"
rm -rf "$probe_dir" 2>/dev/null
mkdir -p "$probe_dir" 2>/dev/null
run_shell mkdir "mkdir -p $probe_dir/a && echo ok"
run_shell rename "mv $probe_dir/a $probe_dir/b && echo ok"
run_shell symlink-create "ln -s b $probe_dir/link && readlink $probe_dir/link"
run_shell hardlink "printf x > $probe_dir/f && ln $probe_dir/f $probe_dir/h && echo ok"
run_shell chmod "chmod 600 $probe_dir/f && stat -c %a $probe_dir/f"
run_shell truncate "truncate -s 8 $probe_dir/f && stat -c %s $probe_dir/f"
run_shell xattr "python3 -c 'import os; os.setxattr(\"$probe_dir/f\", \"user.bench\", b\"1\"); print(os.getxattr(\"$probe_dir/f\", \"user.bench\"))' 2>&1"
run_shell o_direct "dd if=$probe_dir/f of=/dev/null bs=1 count=1 iflag=direct 2>&1 | sed -e 's/, [0-9.]* s, .*//'"
run_shell mmap "python3 -c 'import mmap,os; f=open(\"$probe_dir/f\",\"r+b\"); m=mmap.mmap(f.fileno(),0); print(m[:1].decode()); m.close()' 2>&1"
run_shell unlink "rm -f $probe_dir/f $probe_dir/h $probe_dir/link && echo ok"
run_shell rmdir "rmdir $probe_dir/b 2>/dev/null || rm -rf $probe_dir/b; rmdir $probe_dir 2>/dev/null || rm -rf $probe_dir; echo ok"
