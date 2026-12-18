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

// Command workspacevfs-rwbench measures the workspace VFS PoC against real
// repositories and real agent task shapes.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// version is written into reports so two runs can be compared.
const version = "rwbench-1"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "prepare":
		err = cmdPrepare(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "audit":
		err = cmdAudit(os.Args[2:])
	case "fold":
		err = cmdFold(os.Args[2:])
	case "report":
		err = cmdReport(os.Args[2:])
	case "agent-prepare":
		err = cmdAgentPrepare(os.Args[2:])
	case "agent-run":
		err = cmdAgentRun(os.Args[2:])
	case "agent-report":
		err = cmdAgentReport(os.Args[2:])
	case "toolcheck":
		err = cmdToolcheck(os.Args[2:])
	case "dsh-run":
		err = cmdDSHOnVFS(os.Args[2:])
	case "__mount-exec":
		err = cmdMountExec(os.Args[2:])
	case "__fuse":
		err = cmdFuseChild(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "rwbench: %v\n", err)
		os.Exit(1)
	}
}

// usage prints the commands.
func usage() {
	fmt.Fprintf(os.Stderr, `workspacevfs-rwbench %s

commands:
  prepare   extract the pinned repositories, build snapshots, generate traces
  run       run the variant matrix and append raw.csv
  verify    read sampled files through every variant and compare with the source
  audit     collect CPU profiles and the prefetch interference sweep
  fold      measure the access-session close (journal fold) cost
  report    aggregate raw.csv into report.md
  agent-prepare  extract the repositories, build snapshots, generate agent sessions
  agent-run      run the agent matrix (A full restore, B on-demand, C adaptive, H preload)
  agent-report   aggregate raw-agent.csv into REPORT-agent.md
  toolcheck      compare real tool output on a mount with the source tree
  dsh-run        run the real DeepSeek Harness against a mounted snapshot
  __mount-exec   internal: mount a snapshot inside a user namespace and run a command
  __fuse    internal: mount the snapshot inside a user namespace and run one session

common flags: --data, --results, --repo-root
`, version)
}

// commonFlags are shared by every command.
type commonFlags struct {
	dataDir    string
	resultsDir string
	repoRoot   string
	seed       int64
}

// addCommon registers the shared flags.
func addCommon(fs *flag.FlagSet) *commonFlags {
	common := &commonFlags{}
	fs.StringVar(&common.dataDir, "data", envOr("WSVFS_RWBENCH_DATA", "/workspace/wsvfs-rw"), "scratch root for workspaces, stores, and run state")
	fs.StringVar(&common.resultsDir, "results", envOr("WSVFS_RWBENCH_RESULTS", defaultResultsDir()), "directory for traces, CSV files, and the report")
	fs.StringVar(&common.repoRoot, "repo-root", "", "agent-sandbox checkout (default: two levels above this binary's module)")
	fs.Int64Var(&common.seed, "seed", defaultSeed, "trace seed")
	return common
}

// resolve fills in the repository root and makes the scratch paths absolute so
// child processes started in another working directory can reach them.
func (c *commonFlags) resolve() (string, []RepoSpec, error) {
	root := c.repoRoot
	if root == "" {
		root = envOr("WSVFS_RWBENCH_REPO_ROOT", "")
	}
	if root == "" {
		root = defaultRepoRoot()
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", nil, err
	}
	if _, err := os.Stat(filepath.Join(abs, "go.mod")); err != nil {
		return "", nil, fmt.Errorf("repository root %s has no go.mod: %w", abs, err)
	}
	c.repoRoot = abs
	if c.dataDir, err = filepath.Abs(c.dataDir); err != nil {
		return "", nil, err
	}
	if c.resultsDir, err = filepath.Abs(c.resultsDir); err != nil {
		return "", nil, err
	}
	return abs, repos(abs), nil
}

// defaultRepoRoot finds the checkout that contains this module.
func defaultRepoRoot() string {
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for i := 0; i < 6; i++ {
			if isRepoRoot(dir) {
				return dir
			}
			dir = filepath.Dir(dir)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	for i := 0; i < 6; i++ {
		if isRepoRoot(cwd) {
			return cwd
		}
		cwd = filepath.Dir(cwd)
	}
	return "."
}

// isRepoRoot reports whether dir is the agent-sandbox checkout rather than the
// benchmark module nested inside it.
func isRepoRoot(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "poc", "workspacevfs")); err != nil {
		return false
	}
	return true
}

// defaultResultsDir puts results next to the harness source.
func defaultResultsDir() string {
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if filepath.Base(dir) == "bin" {
			return filepath.Join(filepath.Dir(dir), "results")
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return filepath.Join(wd, "results")
	}
	return "results"
}

// envOr returns an environment value or a fallback.
func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// state bundles what the commands share on disk.
type state struct {
	Workspaces []WorkspaceInfo `json:"workspaces"`
	Snapshots  []SnapshotInfo  `json:"snapshots"`
	Traces     []TraceManifest `json:"traces"`
}

// loadState reads the prepare output.
func loadState(resultsDir string) (state, error) {
	data, err := os.ReadFile(filepath.Join(resultsDir, "state.json"))
	if err != nil {
		return state{}, fmt.Errorf("read state (run prepare first): %w", err)
	}
	value := state{}
	if err := json.Unmarshal(data, &value); err != nil {
		return state{}, err
	}
	return value, nil
}

// cmdPrepare extracts the workspaces, builds snapshots, and generates traces.
func cmdPrepare(args []string) error {
	fs := flag.NewFlagSet("prepare", flag.ContinueOnError)
	common := addCommon(fs)
	snapshotReps := fs.Int("snapshot-reps", 3, "cold snapshot builds per repository")
	if err := fs.Parse(args); err != nil {
		return err
	}
	repoRoot, specs, err := common.resolve()
	if err != nil {
		return err
	}
	ctx := context.Background()
	value := state{}
	for _, spec := range specs {
		ws, err := prepareWorkspace(ctx, spec, common.dataDir)
		if err != nil {
			return err
		}
		value.Workspaces = append(value.Workspaces, ws)
		for rep := 1; rep <= *snapshotReps; rep++ {
			snap, err := buildSnapshot(ctx, spec, ws, common.dataDir, rep)
			if err != nil {
				return err
			}
			value.Snapshots = append(value.Snapshots, snap)
			fmt.Fprintf(os.Stderr, "snapshot: %s rep %d id=%s objects=%d bytes=%d build=%dms\n",
				spec.Name, rep, snap.SnapshotID, snap.Objects, snap.NewBytes, snap.BuildMs)
		}
		first := value.Snapshots[len(value.Snapshots)-*snapshotReps]
		if err := verifyWorkspaceContent(ctx, ws, first, 256<<20); err != nil {
			return err
		}
		traceDir := filepath.Join(common.resultsDir, "traces", spec.Name)
		manifests, err := generateTraces(ctx, spec, ws, traceDir, common.seed)
		if err != nil {
			return err
		}
		value.Traces = append(value.Traces, manifests...)
		for _, manifest := range manifests {
			fmt.Fprintf(os.Stderr, "trace: %s %s ops=%d files=%d bytes=%d writes=%d\n",
				spec.Name, manifest.Class, manifest.Ops, manifest.Files, manifest.Bytes, manifest.Writes)
		}
		if err := prewarmTask(ctx, spec, ws); err != nil {
			return err
		}
		_ = repoRoot
	}
	if err := writeJSON(filepath.Join(common.resultsDir, "state.json"), value); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "prepare: wrote %s\n", filepath.Join(common.resultsDir, "state.json"))
	return nil
}

// prewarmTask compiles the task packages once in the source workspace so the
// measured task runs do not include a first-time module download or a cold
// standard-library build. The report records this.
func prewarmTask(ctx context.Context, spec RepoSpec, ws WorkspaceInfo) error {
	for _, pkg := range spec.BuildPkgs {
		args := []string{"build", "-buildvcs=false", pkg}
		out, code, elapsed, err := runCommand(ws.Dir, 20*time.Minute, taskEnv(spec), "go", args...)
		if err != nil || code != 0 {
			return fmt.Errorf("prewarm %s %s: %v %s", spec.Name, pkg, err, tail(out, 600))
		}
		fmt.Fprintf(os.Stderr, "prewarm: %s %s in %s\n", spec.Name, pkg, elapsed.Round(time.Millisecond))
	}
	return nil
}

// cmdFuseChild is the in-namespace entry point.
func cmdFuseChild(args []string) error {
	fs := flag.NewFlagSet("__fuse", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to the fuse config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	data, err := os.ReadFile(*configPath)
	if err != nil {
		return err
	}
	cfg := fuseConfig{}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	return runFuseChild(context.Background(), cfg)
}

// parseList splits a comma-separated flag and trims spaces.
func parseList(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
