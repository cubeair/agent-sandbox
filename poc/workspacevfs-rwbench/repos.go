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

// defaultSeed is fixed so every trace and every run is reproducible.
const defaultSeed int64 = 20261217

// repos returns the two pinned workspaces.
//
// agent-sandbox is the medium repository: it is extracted from the checkout
// that contains this harness at the commit the PoC branched from. cilium is
// the large repository: a Go monorepo whose working tree is several hundred
// megabytes and whose vendor directory makes the fix task runnable offline.
func repos(repoRoot string) []RepoSpec {
	return []RepoSpec{
		{
			Name:       "agent-sandbox",
			Kind:       "medium",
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
	}
}
