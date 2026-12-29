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

package ops

import (
	"errors"
	"fmt"
	"syscall"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

func TestResolveRejectsEscapes(t *testing.T) {
	for _, path := range []string{"/etc/passwd", "../x", "a/../../x"} {
		if _, err := Resolve(path); !errors.Is(err, vfs.ErrPathEscapes) {
			t.Errorf("Resolve(%q) = %v, want ErrPathEscapes", path, err)
		}
	}
	for path, want := range map[string]string{"": "", ".": "", "a/./b": "a/b", "a//b/": "a/b"} {
		got, err := Resolve(path)
		if err != nil || got != want {
			t.Errorf("Resolve(%q) = (%q, %v), want %q", path, got, err, want)
		}
	}
}

func TestValidName(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b"} {
		if err := ValidName(name); !errors.Is(err, format.ErrInvalidPath) {
			t.Errorf("ValidName(%q) = %v, want ErrInvalidPath", name, err)
		}
	}
	for _, name := range []string{"a", "README.md", "a b"} {
		if err := ValidName(name); err != nil {
			t.Errorf("ValidName(%q) = %v", name, err)
		}
	}
}

// TestErrnoIsTheOnlyMapping pins the classification the transports share.
// A change here changes what both FUSE and NFS report, which is the point.
func TestErrnoIsTheOnlyMapping(t *testing.T) {
	cases := []struct {
		err  error
		want syscall.Errno
	}{
		{vfs.ErrNotFound, syscall.ENOENT},
		{vfs.ErrNotDir, syscall.ENOTDIR},
		{vfs.ErrIsDir, syscall.EISDIR},
		{vfs.ErrNotEmpty, syscall.ENOTEMPTY},
		{vfs.ErrPathEscapes, syscall.EPERM},
		{vfs.ErrReadOnly, syscall.EROFS},
		{vfs.ErrExists, syscall.EEXIST},
		{vfs.ErrChunkCorrupt, syscall.EIO},
		{vfs.ErrSymlinkLoop, syscall.ELOOP},
		{vfs.ErrUnsupported, syscall.EOPNOTSUPP},
		{fmt.Errorf("stat x: %w", vfs.ErrNotFound), syscall.ENOENT},
		{nil, 0},
	}
	for _, tc := range cases {
		if got := Errno(tc.err); got != tc.want {
			t.Errorf("Errno(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestStatFSWithoutSpoolFailsClosed(t *testing.T) {
	o := New(nil, Config{})
	if _, err := o.StatFS(); !errors.Is(err, ErrNoSpool) {
		t.Fatalf("StatFS without a spool = %v, want ErrNoSpool", err)
	}
}

func TestJoinAndParent(t *testing.T) {
	if got := Join("", "a"); got != "a" {
		t.Errorf("Join(root) = %q", got)
	}
	if got := Join("d", "a"); got != "d/a" {
		t.Errorf("Join = %q", got)
	}
	if got := Parent("a/b/c"); got != "a/b" {
		t.Errorf("Parent = %q", got)
	}
	if got := Base("a/b"); got != "b" {
		t.Errorf("Base = %q", got)
	}
}
