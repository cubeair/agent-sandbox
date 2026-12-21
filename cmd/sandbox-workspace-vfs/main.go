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

// Command sandbox-workspace-vfs builds, inspects, serves, and benchmarks
// workspace snapshots.
//
// It is a user space tool: nothing is mounted, no cluster is contacted, and no
// path is hard coded. Every location comes from a flag or an environment
// variable, in this order:
//
//	--store    WS_VFS_STORE    content-addressed object store
//	--cache    WS_VFS_CACHE    persistent read cache
//	--state    WS_VFS_STATE    access journals and learned models
//	--work     WS_VFS_WORK     scratch directory for benchmark runs
//
// Run "sandbox-workspace-vfs help" for the command list.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Exit codes. A caller scripting the tool can tell a corrupt snapshot from a
// usage mistake without parsing stderr.
const (
	exitOK      = 0
	exitError   = 1
	exitUsage   = 2
	exitCorrupt = 3
	exitChunk   = 4
)

// version is the tool version reported by the version command and recorded in
// snapshot metadata.
const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(exitUsage)
	}
	command := os.Args[1]
	switch command {
	case "help", "-h", "--help":
		usage(os.Stdout)
		return
	case "version", "--version":
		fmt.Printf("sandbox-workspace-vfs %s (format %s)\n", version, format.SnapshotFormat)
		return
	}
	ctx := context.Background()
	var err error
	switch command {
	case "snapshot":
		err = runSnapshot(ctx, os.Args[2:])
	case "verify":
		err = runVerify(ctx, os.Args[2:])
	case "stat", "ls", "cat":
		err = runInspect(ctx, command, os.Args[2:])
	case "restore":
		err = runRestore(ctx, os.Args[2:])
	case "diff":
		err = runDiff(ctx, os.Args[2:])
	case "session":
		err = runSession(ctx, os.Args[2:])
	case "bench":
		err = runBench(ctx, os.Args[2:])
	case "serve":
		err = runServe(ctx, os.Args[2:])
	case "push":
		err = runPush(ctx, os.Args[2:])
	case "pull":
		err = runPull(ctx, os.Args[2:])
	case "gc":
		err = runGC(ctx, os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", command)
		usage(os.Stderr)
		os.Exit(exitUsage)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(exitCodeFor(err))
	}
}

// exitCodeFor maps an error to the documented exit code.
func exitCodeFor(err error) int {
	switch {
	case errors.Is(err, vfs.ErrCorruptManifest), errors.Is(err, format.ErrCorrupt), errors.Is(err, format.ErrUnsupportedFormat):
		return exitCorrupt
	case errors.Is(err, vfs.ErrChunkMissing), errors.Is(err, vfs.ErrChunkCorrupt):
		return exitChunk
	default:
		return exitError
	}
}

// usage prints the command list.
func usage(out io.Writer) {
	fmt.Fprint(out, `sandbox-workspace-vfs - workspace snapshots, on-demand reads, and access policies

Usage:
  sandbox-workspace-vfs <command> [flags]

Commands:
  snapshot   write a snapshot of a directory into the object store
  verify     read every object of a snapshot and check it end to end
  stat       print the metadata of one path inside a snapshot
  ls         list a directory inside a snapshot
  cat        stream a file (or a range) out of a snapshot
  restore    materialize a snapshot into a real directory
  diff       compare two snapshots
  session    run one access trace through a snapshot and report metrics
  bench      generate workloads and traces, run A/B/C, write a report
  serve      serve a store over HTTP as a remote CAS
  push       upload the objects of a snapshot to a remote CAS incrementally
  pull       download a snapshot and its objects from a remote CAS
  gc         delete snapshots and objects not reachable from the kept snapshots
  version    print the version
  help       print this text

Locations come from flags or the WS_VFS_STORE, WS_VFS_CACHE, WS_VFS_STATE, and
WS_VFS_WORK environment variables. Nothing is mounted and no cluster is needed.
`)
}

// globalFlags registers the locations every snapshot command needs.
type globalFlags struct {
	store    string
	cache    string
	state    string
	snapshot string
}

// register adds the global flags to a flag set.
func (g *globalFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&g.store, "store", envDefault("WS_VFS_STORE"), "object store directory (env WS_VFS_STORE)")
	fs.StringVar(&g.cache, "cache", envDefault("WS_VFS_CACHE"), "persistent cache directory (env WS_VFS_CACHE)")
	fs.StringVar(&g.state, "state", envDefault("WS_VFS_STATE"), "access state directory (env WS_VFS_STATE)")
	fs.StringVar(&g.snapshot, "snapshot", "", "snapshot ID")
}

// validate checks the flags a read needs.
func (g *globalFlags) validate(needSnapshot bool) error {
	if g.store == "" {
		return errors.New("--store (or WS_VFS_STORE) is required")
	}
	if needSnapshot && g.snapshot == "" {
		return errors.New("--snapshot is required")
	}
	return nil
}

// snapshotID parses the snapshot flag.
func (g *globalFlags) snapshotID() (format.Digest, error) {
	id := format.Digest(g.snapshot)
	if !id.Valid() {
		return "", fmt.Errorf("snapshot %q is not a SHA-256 digest", g.snapshot)
	}
	return id, nil
}

// envDefault returns the environment value or a fallback.
func envDefault(key string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return ""
}

// stringList is a repeatable flag.
type stringList []string

// String renders the list.
func (l *stringList) String() string { return strings.Join(*l, ",") }

// Set appends one value.
func (l *stringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// printJSON writes an indented JSON value.
func printJSON(value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(data))
	return err
}

// formatTime renders a modification time the way ls -l does, in local time.
func formatTime(t time.Time) string {
	if t.IsZero() || t.Unix() == 0 {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// scratchDir makes a temporary directory under work, which keeps a run's
// intermediate data out of the workspace and inside one place the caller can
// delete.
func scratchDir(work string, pattern string) (string, error) {
	base := work
	if base == "" {
		base = os.TempDir()
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, pattern)
}
