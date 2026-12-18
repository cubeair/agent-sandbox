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
	"encoding/json"
	"fmt"
	"os"
)

// defaultSeed is fixed so every trace and every run is reproducible.
const defaultSeed int64 = 20261217

// extraReposEnv points at a JSON array of additional RepoSpec values. The
// size-spectrum run uses it for generated workspaces; the code path that
// executes a session is unchanged.
const extraReposEnv = "WSVFS_EXTRA_REPOS"

// loadExtraRepos appends the specs named by extraReposEnv. A malformed file is
// reported and ignored so a typo cannot silently shrink the matrix.
func loadExtraRepos(base []RepoSpec) []RepoSpec {
	path := os.Getenv(extraReposEnv)
	if path == "" {
		return base
	}
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "repos: read %s: %v\n", path, err)
		return base
	}
	var extra []RepoSpec
	if err := json.Unmarshal(data, &extra); err != nil {
		fmt.Fprintf(os.Stderr, "repos: parse %s: %v\n", path, err)
		return base
	}
	return append(base, extra...)
}

// repos returns the pinned workspaces.
//
// agent-sandbox is the medium repository: it is extracted from the checkout
// that contains this harness when that checkout is a git repository, and cloned
// otherwise. cilium is the large repository: a Go monorepo whose working tree
// is several hundred megabytes and whose vendor directory makes the task
// runnable offline. client_golang is the third repository: a mid-sized library
// with a complete `go build` and `go test` chain and no vendor directory.
func repos(repoRoot string) []RepoSpec {
	specs := []RepoSpec{
		{
			Name:       "agent-sandbox",
			Kind:       "medium",
			URL:        "https://github.com/cubeair/agent-sandbox.git",
			Ref:        "main",
			LocalGit:   repoRoot,
			Commit:     "92f7e358dcd597397163041082b44fe58c90bcb2",
			Symbol:     "SandboxClaim",
			LocateRoot: "",
			FixDir:     "internal/utils",
			BulkRoot:   "",
			BuildPkgs:  []string{"./internal/utils", "./internal/version"},
			TestPkgs:   []string{"./internal/utils"},
			Vendor:     false,
		},
		{
			Name:       "cilium",
			Kind:       "large",
			URL:        "https://github.com/cilium/cilium.git",
			Ref:        "v1.18.0",
			Symbol:     "Endpoint",
			LocateRoot: "pkg",
			FixDir:     "pkg/option",
			BulkRoot:   "",
			BuildPkgs:  []string{"./pkg/option", "./pkg/defaults"},
			TestPkgs:   []string{"./pkg/option"},
			Vendor:     true,
		},
		{
			Name:       "client_golang",
			Kind:       "medium",
			URL:        "https://github.com/prometheus/client_golang.git",
			Ref:        "v1.23.2",
			Symbol:     "Collector",
			LocateRoot: "prometheus",
			FixDir:     "prometheus",
			BulkRoot:   "prometheus",
			BuildPkgs:  []string{"./prometheus"},
			TestPkgs:   []string{"./prometheus/testutil"},
			Vendor:     false,
		},
	}
	return loadExtraRepos(specs)
}

// specByName returns the repository spec or an error.
func specByName(specs []RepoSpec, name string) (RepoSpec, bool) {
	for _, spec := range specs {
		if spec.Name == name {
			return spec, true
		}
	}
	return RepoSpec{}, false
}
