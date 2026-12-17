// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package fuseadapter

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

// TestStatfsWithoutSpoolDirFailsClosed is the regression test for statfs
// falling back to the mountpoint when no spool directory is configured.
//
// That fallback made the kernel ask this same mount for its statistics, so one
// statfs call re-entered Node.Statfs without bound. The child process runs the
// call so a regression dies with the child instead of taking the whole test
// binary with it.
func TestStatfsWithoutSpoolDirFailsClosed(t *testing.T) {
	if os.Getenv("WSVFS_STATFS_CHILD") == "1" {
		t.Skip("child process entry point")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestStatfsWithoutSpoolDirChild", "-test.v")
	cmd.Env = append(os.Environ(), "WSVFS_STATFS_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child statfs check failed: %v\n%s", err, out)
	}
}

// TestStatfsWithoutSpoolDirChild runs inside the subprocess.
func TestStatfsWithoutSpoolDirChild(t *testing.T) {
	if os.Getenv("WSVFS_STATFS_CHILD") != "1" {
		t.Skip("only runs as the child of TestStatfsWithoutSpoolDirFailsClosed")
	}
	adapter, err := New(Config{Provider: newFakeProvider(), Mountpoint: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var out fuse.StatfsOut
	if e := (&ops{state: adapter.state}).statfs(&out); e != syscall.ENOSYS {
		t.Fatalf("statfs without a spool directory = %v, want ENOSYS", e)
	}
}
