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

// sandbox-workspace-pack turns a workspace directory into a sharded snapshot:
// manifest.json plus one shard-NNN.tgz per shard, with the files the agent needs
// first packed into the leading shards.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/agent-sandbox/internal/workspace"
)

// globFlags collects a repeatable, comma-separated flag.
type globFlags []string

func (g *globFlags) String() string { return strings.Join(*g, ",") }

func (g *globFlags) Set(value string) error {
	for pattern := range strings.SplitSeq(value, ",") {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			*g = append(*g, pattern)
		}
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "sandbox-workspace-pack: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	flags := flag.NewFlagSet("sandbox-workspace-pack", flag.ContinueOnError)
	source := flags.String("source", "", "workspace directory to pack (required)")
	output := flags.String("output", "", "directory that receives manifest.json and the shards (required)")
	maxShardBytes := flags.Int64("shard-max-bytes", workspace.DefaultMaxShardBytes,
		"cap on the uncompressed bytes of one shard; a single larger file gets a shard of its own")
	var globs globFlags
	flags.Var(&globs, "first-screen-glob",
		"path relative to --source that the agent needs before it can start (repeatable or comma separated, ** supported)")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}

	manifest, err := workspace.Pack(workspace.PackOptions{
		Source:           *source,
		Output:           *output,
		FirstScreenGlobs: globs,
		MaxShardBytes:    *maxShardBytes,
	})
	if err != nil {
		return err
	}

	var firstScreen, shardBytes int
	for _, shard := range manifest.Shards {
		if shard.FirstScreen {
			firstScreen++
		}
		shardBytes += int(shard.Bytes)
		fmt.Printf("shard=%s bytes=%d files=%d first_screen=%t\n",
			shard.Name, shard.Bytes, shard.Files, shard.FirstScreen)
	}
	fmt.Printf("manifest=%s\n", filepath.Join(*output, workspace.ManifestName))
	fmt.Printf("files=%d bytes=%d\n", manifest.FileCount, manifest.TotalBytes)
	fmt.Printf("shards=%d first_screen_shards=%d shard_bytes=%d\n",
		len(manifest.Shards), firstScreen, shardBytes)
	return nil
}
