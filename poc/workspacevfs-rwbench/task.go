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
	"fmt"
	"strings"
	"time"
)

// taskOutcome is what the build and test commands reported.
type taskOutcome struct {
	result string
	detail string
}

// runTask builds and tests the repository in dir. The commands are the
// repository's own, so a failing build is a real task failure rather than a
// benchmark artefact.
func runTask(ctx context.Context, dir string, spec RepoSpec) taskOutcome {
	env := taskEnv(spec)
	if len(spec.BuildPkgs) > 0 {
		args := append([]string{"build", "-buildvcs=false"}, spec.BuildPkgs...)
		out, code, elapsed, err := runCommand(dir, 20*time.Minute, env, "go", args...)
		if err != nil {
			return taskOutcome{result: "error", detail: err.Error()}
		}
		if code != 0 {
			return taskOutcome{result: "fail", detail: fmt.Sprintf("go build exited %d in %s: %s", code, elapsed.Round(time.Millisecond), tail(out, 600))}
		}
	}
	if len(spec.TestPkgs) > 0 {
		args := append([]string{"test", "-count=1", "-buildvcs=false"}, spec.TestPkgs...)
		out, code, elapsed, err := runCommand(dir, 20*time.Minute, env, "go", args...)
		if err != nil {
			return taskOutcome{result: "error", detail: err.Error()}
		}
		if code != 0 {
			return taskOutcome{result: "fail", detail: fmt.Sprintf("go test exited %d in %s: %s", code, elapsed.Round(time.Millisecond), tail(out, 600))}
		}
		return taskOutcome{result: "pass", detail: fmt.Sprintf("go test in %s", elapsed.Round(time.Millisecond))}
	}
	return taskOutcome{result: "pass", detail: "go build"}
}

// taskEnv pins the module mode so the task never reaches the network when the
// repository vendors its dependencies. It also pins the Go caches, because the
// default cache lives on a virtiofs mount where a large module walk stalls.
func taskEnv(spec RepoSpec) []string {
	env := []string{
		"GO111MODULE=on",
		"GOCACHE=" + envOr("GOCACHE", "/workspace/.cache/go-build"),
		"GOMODCACHE=" + envOr("GOMODCACHE", "/workspace/.cache/gomod"),
	}
	if spec.Vendor {
		env = append(env, "GOFLAGS=-mod=vendor")
	} else {
		env = append(env, "GOFLAGS=-mod=mod")
	}
	return env
}

// describeTask renders the commands in the report.
func describeTask(spec RepoSpec) string {
	parts := make([]string, 0, 2)
	if len(spec.BuildPkgs) > 0 {
		parts = append(parts, "go build "+strings.Join(spec.BuildPkgs, " "))
	}
	if len(spec.TestPkgs) > 0 {
		parts = append(parts, "go test "+strings.Join(spec.TestPkgs, " "))
	}
	return strings.Join(parts, "; ")
}
