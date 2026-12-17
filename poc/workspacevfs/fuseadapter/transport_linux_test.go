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

//go:build linux

package fuseadapter

import (
	"context"
	"errors"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fs"
)

type stubServer struct{}

func (stubServer) Unmount() error { return nil }
func (stubServer) Wait()          {}

func TestHelperMissing(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "lookup failure names the helper",
			err:  &exec.Error{Name: "/bin/fusermount", Err: exec.ErrNotFound},
			want: true,
		},
		{
			name: "missing file names the helper",
			err:  &iofs.PathError{Op: "fork/exec", Path: "/bin/fusermount", Err: syscall.ENOENT},
			want: true,
		},
		{
			name: "wrapped as a mount error",
			err:  &mountError{cause: &exec.Error{Name: "/bin/fusermount", Err: exec.ErrNotFound}},
			want: true,
		},
		{
			name: "helper exists but refuses",
			err:  errors.New(`fork/exec /bin/fusermount: permission denied`),
			want: false,
		},
		{
			name: "helper exits non-zero",
			err:  errors.New(`mount failed: /bin/fusermount exited with status 1`),
			want: false,
		},
		{
			name: "missing directory that is not the helper",
			err:  &iofs.PathError{Op: "open", Path: "/mnt/point", Err: syscall.ENOENT},
			want: false,
		},
		{
			name: "generic error",
			err:  errors.New("boom"),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := helperMissing(tc.err); got != tc.want {
				t.Fatalf("helperMissing(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// mountError wraps an error and names fusermount, like go-fuse does.
type mountError struct{ cause error }

func (e *mountError) Error() string { return "mount: /bin/fusermount: " + e.cause.Error() }
func (e *mountError) Unwrap() error { return e.cause }

func withMountStub(t *testing.T, stub func(mountpoint string, root *Node, options *fs.Options) (Server, error)) {
	t.Helper()
	original := mountFS
	mountFS = stub
	t.Cleanup(func() { mountFS = original })
}

func TestMountRetriesDirectWhenHelperIsMissing(t *testing.T) {
	var direct []bool
	withMountStub(t, func(_ string, _ *Node, options *fs.Options) (Server, error) {
		direct = append(direct, options.MountOptions.DirectMount)
		if len(direct) == 1 {
			return nil, &exec.Error{Name: "/bin/fusermount", Err: exec.ErrNotFound}
		}
		return stubServer{}, nil
	})

	cfg := Config{Mountpoint: "/mnt"}.withDefaults()
	if _, err := mountPlatform(cfg, &Node{}); err != nil {
		t.Fatalf("mountPlatform: %v", err)
	}
	if len(direct) != 2 || direct[0] || !direct[1] {
		t.Fatalf("DirectMount attempts = %v, want [false true]", direct)
	}
}

func TestMountKeepsOriginalErrorWhenRetryFails(t *testing.T) {
	withMountStub(t, func(_ string, _ *Node, options *fs.Options) (Server, error) {
		if !options.MountOptions.DirectMount {
			return nil, &exec.Error{Name: "/bin/fusermount", Err: exec.ErrNotFound}
		}
		return nil, errors.New("direct mount denied")
	})

	_, err := mountPlatform(Config{Mountpoint: "/mnt"}.withDefaults(), &Node{})
	if err == nil {
		t.Fatal("mountPlatform succeeded")
	}
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("original cause lost: %v", err)
	}
	if !strings.Contains(err.Error(), "direct mount retry also failed") || !strings.Contains(err.Error(), "direct mount denied") {
		t.Fatalf("retry failure not reported: %v", err)
	}
}

func TestMountDoesNotBypassARefusingHelper(t *testing.T) {
	calls := 0
	withMountStub(t, func(_ string, _ *Node, _ *fs.Options) (Server, error) {
		calls++
		return nil, errors.New("fork/exec /bin/fusermount: permission denied")
	})

	_, err := mountPlatform(Config{Mountpoint: "/mnt"}.withDefaults(), &Node{})
	if err == nil {
		t.Fatal("mountPlatform succeeded")
	}
	if calls != 1 {
		t.Fatalf("mount attempted %d times, want 1", calls)
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("refusal was rewritten: %v", err)
	}
}

// TestMountRunsARefusingHelperOnce drives the real mount path with a fusermount
// on PATH that exits non-zero. It needs no fuse device, because the helper fails
// before the device is opened. The mount must fail after one attempt and report
// the helper's own error, rather than retrying around the refusal.
func TestMountRunsARefusingHelperOnce(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "calls")
	helper := "#!/bin/sh\necho call >> " + counter + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "fusermount"), []byte(helper), 0o755); err != nil {
		t.Fatalf("write fusermount stub: %v", err)
	}
	t.Setenv("PATH", dir)

	adapter, err := New(Config{Provider: newFakeProvider(), Mountpoint: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = adapter.Mount(context.Background())
	if err == nil {
		t.Fatal("mount succeeded with a helper that exits non-zero")
	}
	if strings.Contains(err.Error(), "retry") {
		t.Fatalf("a refusing helper was bypassed: %v", err)
	}
	if !strings.Contains(err.Error(), "fusermount exited") {
		t.Fatalf("the helper's own error was lost: %v", err)
	}
	calls, readErr := os.ReadFile(counter)
	if readErr != nil {
		t.Fatalf("read call counter: %v", readErr)
	}
	if got := strings.Count(string(calls), "call"); got != 1 {
		t.Fatalf("the helper ran %d times, want 1", got)
	}
}

func TestMountReadOnlyPassesTheOption(t *testing.T) {
	var options []string
	withMountStub(t, func(_ string, _ *Node, opts *fs.Options) (Server, error) {
		options = append([]string(nil), opts.MountOptions.Options...)
		return stubServer{}, nil
	})
	if _, err := mountPlatform(Config{Mountpoint: "/mnt", ReadOnly: true}.withDefaults(), &Node{}); err != nil {
		t.Fatalf("mountPlatform: %v", err)
	}
	found := false
	for _, option := range options {
		if option == "ro" {
			found = true
		}
	}
	if !found {
		t.Fatalf("mount options = %v, want ro", options)
	}
}
