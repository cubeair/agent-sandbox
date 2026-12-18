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

// sandbox-workspace-loader restores a sharded workspace snapshot: it unpacks the
// first-screen shards, signals that the workspace can be used, and then either
// exits (init container) or keeps unpacking the rest (sidecar).
package main

import (
	"flag"
	"fmt"
	"os"

	"sigs.k8s.io/agent-sandbox/internal/workspace"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "sandbox-workspace-loader: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	flags := flag.NewFlagSet("sandbox-workspace-loader", flag.ContinueOnError)
	manifest := flags.String("manifest", "", "manifest.json of the snapshot to restore (required)")
	root := flags.String("root", "", "directory the shards are unpacked into (required)")
	wait := flags.String("wait", string(workspace.WaitFirstScreen),
		"how much to restore before exiting: first-screen or all")
	markerDir := flags.String("marker-dir", "",
		"directory that receives the first-screen-ready and all-ready markers; empty disables them")
	concurrency := flags.Int("concurrency", workspace.DefaultConcurrency,
		"how many remaining shards to unpack at once")
	retries := flags.Int("retries", workspace.DefaultRetries,
		"how many extra attempts a failed shard gets")
	skipFirstScreen := flags.Bool("skip-first-screen", false,
		"restore only the remaining shards, for a sidecar that starts after an init container restored the first screen")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}

	report, err := workspace.Load(workspace.LoadOptions{
		ManifestPath:    *manifest,
		Root:            *root,
		Wait:            workspace.WaitMode(*wait),
		MarkerDir:       *markerDir,
		Concurrency:     *concurrency,
		Retries:         *retries,
		SkipFirstScreen: *skipFirstScreen,
	})
	// The report is printed even when the restore failed: the split between the
	// first-screen time and the total time is what tells a caller whether the
	// agent could have started.
	fmt.Printf("shards=%d first_screen_shards=%d files=%d bytes=%d retries=%d\n",
		report.Shards, report.FirstScreenShards, report.Files, report.Bytes, report.Retries)
	fmt.Printf("first_screen_ms=%d total_ms=%d\n", report.FirstScreenMs, report.TotalMs)
	return err
}
