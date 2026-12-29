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

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// snapshotFixture writes one file into a local store and returns the store
// directory and the snapshot ID.
func snapshotFixture(t *testing.T, content string) (string, string) {
	t.Helper()
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "a.txt"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	storeDir := t.TempDir()
	local, err := store.OpenLocal(storeDir)
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	built, err := vfs.Build(context.Background(), local, local, source, vfs.BuildOptions{IgnoreMTime: true})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return storeDir, string(built.ID)
}

// captureStdout runs fn with os.Stdout redirected to a temporary file and
// returns what it printed.
func captureStdout(t *testing.T, fn func() error) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	original := os.Stdout
	os.Stdout = file
	defer func() {
		os.Stdout = original
	}()
	cmdErr := fn()
	if err := file.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if cmdErr != nil {
		t.Fatalf("command: %v", cmdErr)
	}
	return string(data)
}

// captureFailedCommand runs fn, expects it to fail, and returns what it printed
// and the error it reported.
func captureFailedCommand(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	original := os.Stdout
	os.Stdout = file
	defer func() {
		os.Stdout = original
	}()
	cmdErr := fn()
	if err := file.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if cmdErr == nil {
		t.Fatalf("command succeeded and printed %q, want an error", data)
	}
	return string(data), cmdErr
}

// TestCatRangeReadsOnlyRequestedLength is the regression test for a cat loop
// that treated an exhausted --length as "read to the end".
func TestCatRangeReadsOnlyRequestedLength(t *testing.T) {
	content := strings.Repeat("0123456789", 10) // 100 bytes
	storeDir, id := snapshotFixture(t, content)
	base := []string{"--store", storeDir, "--snapshot", id, "--path", "a.txt"}

	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "offset and length",
			args: []string{"--offset", "2", "--length", "3"},
			want: content[2:5],
		},
		{
			name: "length only",
			args: []string{"--length", "7"},
			want: content[:7],
		},
		{
			name: "length longer than the file",
			args: []string{"--offset", "95", "--length", "100"},
			want: content[95:],
		},
		{
			name: "zero length reads to the end",
			args: []string{"--length", "0"},
			want: content,
		},
		{
			name: "no range flags",
			args: nil,
			want: content,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append([]string{}, base...), tc.args...)
			got := captureStdout(t, func() error {
				return runInspect(context.Background(), "cat", args)
			})
			if got != tc.want {
				t.Fatalf("cat %v printed %d bytes %q, want %d bytes %q",
					tc.args, len(got), got, len(tc.want), tc.want)
			}
		})
	}
}

// TestCatRejectsOffsetPastEOF checks the CLI signal for an offset typo. A read
// at the end of the file is a successful empty read; anything past it is an
// error, because exit 0 with no output would hide the mistake.
func TestCatRejectsOffsetPastEOF(t *testing.T) {
	content := strings.Repeat("0123456789", 10) // 100 bytes
	storeDir, id := snapshotFixture(t, content)
	base := []string{"--store", storeDir, "--snapshot", id, "--path", "a.txt"}

	args := append(append([]string{}, base...), "--offset", "100", "--length", "5")
	got := captureStdout(t, func() error {
		return runInspect(context.Background(), "cat", args)
	})
	if got != "" {
		t.Fatalf("cat at the end of the file printed %q, want nothing", got)
	}

	args = append(append([]string{}, base...), "--offset", "101", "--length", "5")
	out, err := captureFailedCommand(t, func() error {
		return runInspect(context.Background(), "cat", args)
	})
	if !errors.Is(err, format.ErrInvalidRange) {
		t.Fatalf("cat past the end = %v, want format.ErrInvalidRange", err)
	}
	if out != "" {
		t.Fatalf("cat past the end printed %q before failing", out)
	}

	args = append(append([]string{}, base...), "--offset", "-1")
	if _, err := captureFailedCommand(t, func() error {
		return runInspect(context.Background(), "cat", args)
	}); !errors.Is(err, format.ErrInvalidRange) {
		t.Fatalf("cat with a negative offset = %v, want format.ErrInvalidRange", err)
	}
}

// TestCatEmptyFile checks that an empty file is a successful, empty read.
func TestCatEmptyFile(t *testing.T) {
	storeDir, id := snapshotFixture(t, "")
	got := captureStdout(t, func() error {
		return runInspect(context.Background(), "cat", []string{"--store", storeDir, "--snapshot", id, "--path", "a.txt"})
	})
	if got != "" {
		t.Fatalf("cat of an empty file printed %q", got)
	}
}
