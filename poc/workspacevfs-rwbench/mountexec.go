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
	_ "embed"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// toolcheckScript is the command battery both paths run.
//
//go:embed agent-bench/toolcheck.sh
var toolcheckScript string

//go:embed agent-bench/mock_llm.py
var mockLLMScript string

//go:embed agent-bench/dsh-script.json
var defaultDshScript string

// mountExecConfig describes one command that must run with the snapshot mounted.
type mountExecConfig struct {
	RunID      string   `json:"runID"`
	Repo       string   `json:"repo"`
	Commit     string   `json:"commit"`
	SnapshotID string   `json:"snapshotID"`
	StoreDir   string   `json:"storeDir"`
	WorkDir    string   `json:"workDir"`
	CacheDir   string   `json:"cacheDir"`
	StateDir   string   `json:"stateDir"`
	SpoolDir   string   `json:"spoolDir"`
	MountPoint string   `json:"mountPoint"`
	ResultPath string   `json:"resultPath"`
	LogPath    string   `json:"logPath"`
	Command    []string `json:"command"`
	Env        []string `json:"env"`
	CacheBytes int64    `json:"cacheBytes"`
	MemoryBytes int64   `json:"memoryBytes"`
	PolicyMode string   `json:"policyMode"`
	TimeoutSec int      `json:"timeoutSec"`
}

// mountExecResult reports what the command did.
type mountExecResult struct {
	ExitCode       int    `json:"exitCode"`
	DurationMs     int64  `json:"durationMs"`
	MountSetupUs   int64  `json:"mountSetupUs"`
	LogPath        string `json:"logPath"`
	DirLoads       int64  `json:"dirLoads"`
	BytesFetched   int64  `json:"bytesFetched"`
	DiskPeakBytes  int64  `json:"diskPeakBytes"`
	JournalBytes   int64  `json:"journalBytes"`
	DiskFootprint  int64  `json:"diskFootprintBytes"`
	Error          string `json:"error,omitempty"`
}

// cmdMountExec is the in-namespace entry point that mounts and then runs a
// command. It exists so a real tool (the DeepSeek Harness, the toolcheck
// script) can run against the virtual file system through a POSIX path.
func cmdMountExec(args []string) error {
	fs := flag.NewFlagSet("__mount-exec", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to the mount-exec config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	data, err := os.ReadFile(*configPath)
	if err != nil {
		return err
	}
	cfg := mountExecConfig{}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	return runMountExec(context.Background(), cfg)
}

// redactSecrets moves credential values into this process's environment and
// returns the environment with a marker in their place. The child inherits the
// real values, so the evidence directory never holds a key.
func redactSecrets(env []string) []string {
	out := make([]string, len(env))
	for i, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !looksSecret(name) {
			out[i] = entry
			continue
		}
		_ = os.Setenv(name, value)
		out[i] = name + "=" + inheritMarker
	}
	return out
}

// inheritMarker tells the child to read the value from its environment.
const inheritMarker = "@inherit"

// looksSecret reports whether an environment variable holds a credential.
func looksSecret(name string) bool {
	upper := strings.ToUpper(name)
	for _, token := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD"} {
		if strings.Contains(upper, token) {
			return true
		}
	}
	return false
}

// expandInherited replaces the marker with the inherited value.
func expandInherited(env []string) []string {
	out := make([]string, len(env))
	for i, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok && value == inheritMarker {
			out[i] = name + "=" + os.Getenv(name)
			continue
		}
		out[i] = entry
	}
	return out
}

// runMountExec mounts the snapshot, runs the command, and records the result.
func runMountExec(ctx context.Context, cfg mountExecConfig) error {
	start := time.Now()
	opened, err := openPolicyView(ctx, procOptions{
		RunID: cfg.RunID, Repo: cfg.Repo, Commit: cfg.Commit, SnapshotID: cfg.SnapshotID,
		StoreDir: cfg.StoreDir, Variant: variantOnDemand, Class: "toolcheck", Session: 1,
		WorkDir: cfg.WorkDir, CacheDir: cfg.CacheDir, StateDir: cfg.StateDir, SpoolDir: cfg.SpoolDir,
		CacheBytes: cfg.CacheBytes, MemoryBytes: cfg.MemoryBytes, Concurrency: 1,
		PolicyMode: access.Mode(cfg.PolicyMode),
	}, mustLocal(cfg.StoreDir), format.Digest(cfg.SnapshotID))
	if err != nil {
		return err
	}
	defer opened.close()
	sampler := startPeakSampler(opened.cache)
	if err := mkdirAll(cfg.MountPoint); err != nil {
		return err
	}
	mounted, err := mountPolicyView(cfg.MountPoint, opened, cfg.WorkDir, start)
	if err != nil {
		return err
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	out, code, elapsed, runErr := runCommand(cfg.MountPoint, timeout, expandInherited(cfg.Env), cfg.Command[0], cfg.Command[1:]...)
	if err := writeText(cfg.LogPath, out); err != nil {
		return err
	}
	if err := mounted.Unmount(); err != nil {
		return err
	}
	result := mountExecResult{
		ExitCode: code, DurationMs: elapsed.Milliseconds(), MountSetupUs: mounted.setupUs,
		LogPath: cfg.LogPath, DirLoads: opened.volume.DirLoads(),
		DiskPeakBytes: sampler.finish(),
	}
	if runErr != nil {
		result.Error = runErr.Error()
	}
	stats := opened.cache.Stats()
	result.BytesFetched = stats.FetchedBytes
	sessionID := fmt.Sprintf("%s-toolcheck-s1", cfg.RunID)
	if size, ok := journalBytesFor(cfg.StateDir, sessionID); ok {
		result.JournalBytes = size
	}
	result.DiskFootprint = result.DiskPeakBytes + result.JournalBytes
	return writeJSON(cfg.ResultPath, result)
}

// runMountCommand runs one command through a fresh mount in a child process.
func runMountCommand(ctx context.Context, cfg mountExecConfig) (mountExecResult, error) {
	if err := mkdirAll(cfg.WorkDir); err != nil {
		return mountExecResult{}, err
	}
	configPath := filepath.Join(cfg.WorkDir, "mount-exec.json")
	// Never write a credential to disk. Secret values move into this process's
	// environment, which the child inherits, and the file holds a marker.
	onDisk := cfg
	onDisk.Env = redactSecrets(cfg.Env)
	if err := writeJSON(configPath, onDisk); err != nil {
		return mountExecResult{}, err
	}
	defer func() {
		for _, entry := range cfg.Env {
			if name, _, ok := strings.Cut(entry, "="); ok && looksSecret(name) {
				_ = os.Unsetenv(name)
			}
		}
	}()
	_ = os.Remove(cfg.ResultPath)
	exe, err := os.Executable()
	if err != nil {
		return mountExecResult{}, err
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	out, code, elapsed, err := runCommandGroup(cfg.WorkDir, timeout+2*time.Minute,
		"unshare", "-Urm", exe, "__mount-exec", "--config", configPath)
	if err != nil {
		return mountExecResult{}, err
	}
	if code != 0 {
		return mountExecResult{}, fmt.Errorf("mount-exec child exited %d after %s: %s", code, elapsed.Round(time.Millisecond), tail(out, 1200))
	}
	data, err := os.ReadFile(cfg.ResultPath)
	if err != nil {
		return mountExecResult{}, fmt.Errorf("mount-exec wrote no result: %w (%s)", err, tail(out, 800))
	}
	result := mountExecResult{}
	if err := json.Unmarshal(data, &result); err != nil {
		return mountExecResult{}, err
	}
	return result, nil
}

// cmdDSHOnVFS runs the real DeepSeek Harness against a mounted snapshot.
func cmdDSHOnVFS(args []string) error {
	fs := flag.NewFlagSet("dsh-run", flag.ContinueOnError)
	common := addCommon(fs)
	repo := fs.String("repo", "agent-sandbox", "repository to mount")
	task := fs.String("task", "Inspect the repository, find SandboxClaim, and report what it does.", "prompt for the harness")
	dshBin := fs.String("dsh-bin", "", "path to the dsh CLI entry (lib/bin.js)")
	dshHome := fs.String("dsh-home", "", "DSH_HOME for the run")
	baseURL := fs.String("llm-base-url", "", "Messages-compatible endpoint; empty starts the bundled scripted mock server")
	mockScript := fs.String("mock-script", "", "JSON script for the mock model (default: bundled dsh-script.json)")
	runID := fs.String("run-id", "", "run identifier")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "persistent cache quota")
	memoryBytes := fs.Int64("memory-bytes", 256<<20, "in-memory cache size")
	timeoutSec := fs.Int("timeout", 1200, "session timeout in seconds")
	mockLog := fs.String("mock-log", "", "mock model request log to copy next to the evidence")
	permissionMode := fs.String("permission-mode", "danger-full-access",
		"harness permission preset; the container has no bubblewrap or Landlock, so workspace-write cannot run bash")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, specs, err := common.resolve()
	if err != nil {
		return err
	}
	if _, ok := specByName(specs, *repo); !ok {
		return fmt.Errorf("unknown repository %q", *repo)
	}
	if *dshBin == "" {
		return fmt.Errorf("--dsh-bin is required (the dsh CLI entry, for example <prefix>/node_modules/@deepseek-ai/dsh/lib/bin.js)")
	}
	if *dshHome == "" {
		return fmt.Errorf("--dsh-home is required")
	}
	if *runID == "" {
		*runID = time.Now().UTC().Format("20060102T150405Z")
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	ws, snap, err := lookupRepo(stateValue, *repo)
	if err != nil {
		return err
	}
	base := filepath.Join(common.dataDir, "dsh-runs", *runID, *repo)
	if err := mkdirAll(base); err != nil {
		return err
	}
	endpoint := *baseURL
	if endpoint == "" {
		port, err := freePort()
		if err != nil {
			return err
		}
		mockPath := filepath.Join(base, "mock_llm.py")
		if err := writeText(mockPath, mockLLMScript); err != nil {
			return err
		}
		script := defaultDshScript
		if *mockScript != "" {
			data, err := os.ReadFile(*mockScript)
			if err != nil {
				return err
			}
			script = string(data)
		}
		scriptPath := filepath.Join(base, "mock-script.json")
		if err := writeText(scriptPath, script); err != nil {
			return err
		}
		logPath := filepath.Join(base, "mock-requests.json")
		if *mockLog == "" {
			*mockLog = logPath
		}
		mockLogFile, err := os.Create(filepath.Join(base, "mock.log"))
		if err != nil {
			return err
		}
		defer mockLogFile.Close()
		mock := exec.Command("python3", mockPath, "--port", strconv.Itoa(port), "--script", scriptPath, "--log", logPath)
		mock.Stdout = mockLogFile
		mock.Stderr = mockLogFile
		if err := mock.Start(); err != nil {
			return fmt.Errorf("start mock model server: %w", err)
		}
		defer func() {
			_ = mock.Process.Kill()
			_, _ = mock.Process.Wait()
		}()
		if err := waitPort(port, 15*time.Second); err != nil {
			return fmt.Errorf("mock model server did not start: %w", err)
		}
		endpoint = fmt.Sprintf("http://127.0.0.1:%d/v1", port)
		fmt.Fprintf(os.Stderr, "dsh-run: scripted model at %s\n", endpoint)
	}
	apiKey := os.Getenv("DEEPSEEK_API_KEY")
	if apiKey == "" {
		apiKey = "mock-key"
	}
	dirs := mountExecConfig{
		RunID: *runID, Repo: *repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID, StoreDir: snap.StoreDir,
		WorkDir: base, CacheDir: filepath.Join(base, "cache"), StateDir: filepath.Join(base, "state"),
		SpoolDir: filepath.Join(base, "spool"), MountPoint: filepath.Join(base, "mnt"),
		ResultPath: filepath.Join(base, "result.json"), LogPath: filepath.Join(base, "session.log"),
		CacheBytes: *cacheBytes, MemoryBytes: *memoryBytes, PolicyMode: string(access.ModeOff),
		TimeoutSec: *timeoutSec,
		Command:    []string{"node", *dshBin, "headless", "--permission-mode", *permissionMode, *task},
		Env: []string{
			"DSH_HOME=" + *dshHome,
			"DEEPSEEK_BASE_URL=" + endpoint,
			"DEEPSEEK_API_KEY=" + apiKey,
			"NO_PROXY=localhost,127.0.0.1", "no_proxy=localhost,127.0.0.1",
		},
	}
	start := time.Now()
	result, err := runMountCommand(context.Background(), dirs)
	if err != nil {
		return err
	}
	outDir := filepath.Join(common.resultsDir, "agent-traces", *runID, "dsh")
	if err := mkdirAll(outDir); err != nil {
		return err
	}
	sessionPath, err := newestSessionLog(*dshHome, start)
	if err != nil {
		return err
	}
	decompressed := filepath.Join(outDir, *repo+".session.jsonl")
	if err := decompressZstd(sessionPath, decompressed); err != nil {
		return err
	}
	if *mockLog != "" {
		if data, err := os.ReadFile(*mockLog); err == nil {
			_ = writeText(filepath.Join(outDir, *repo+".mock-requests.json"), string(data))
		}
	}
	if err := writeJSON(filepath.Join(outDir, *repo+".run.json"), map[string]any{
		"runID": *runID, "repo": *repo, "commit": ws.Commit, "snapshotID": snap.SnapshotID,
		"task": *task, "exitCode": result.ExitCode, "durationMs": result.DurationMs,
		"mountSetupUs": result.MountSetupUs, "dirLoads": result.DirLoads,
		"bytesFetched": result.BytesFetched, "diskFootprintBytes": result.DiskFootprint,
		"sessionLog": sessionPath, "decompressed": decompressed, "log": result.LogPath,
	}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "dsh-run: exit=%d in %dms, session log %s\n", result.ExitCode, result.DurationMs, sessionPath)
	if result.ExitCode != 0 {
		return fmt.Errorf("dsh exited %d; see %s", result.ExitCode, result.LogPath)
	}
	return nil
}

// freePort returns a port the kernel just handed out. The mock server binds it
// a moment later; the race is acceptable for a local, single-tenant harness.
func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// waitPort blocks until the port accepts connections.
func waitPort(port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	address := fmt.Sprintf("127.0.0.1:%d", port)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err == nil {
			conn.Close()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("no listener on %s after %s", address, timeout)
}

// newestSessionLog returns the newest session log under a DSH home.
func newestSessionLog(home string, after time.Time) (string, error) {
	pattern := filepath.Join(home, "sessions", "*", "*", "session*.jsonl*")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", err
	}
	sort.Slice(matches, func(i, j int) bool {
		left, _ := os.Stat(matches[i])
		right, _ := os.Stat(matches[j])
		if left == nil || right == nil {
			return matches[i] < matches[j]
		}
		return left.ModTime().After(right.ModTime())
	})
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil || info.ModTime().Before(after.Add(-time.Minute)) {
			continue
		}
		return match, nil
	}
	return "", fmt.Errorf("no session log under %s", filepath.Join(home, "sessions"))
}

// decompressZstd writes a plain JSONL copy of a session log.
func decompressZstd(source, target string) error {
	if !strings.HasSuffix(source, ".zstd") {
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		return writeText(target, string(data))
	}
	out, code, _, err := runCommand(filepath.Dir(target), 5*time.Minute, nil, "zstd", "-dc", source)
	if err != nil || code != 0 {
		return fmt.Errorf("zstd -dc %s: %v", source, err)
	}
	return writeText(target, out)
}

// cmdToolcheck compares real tool output on a mount with the same tool output on
// the source tree.
func cmdToolcheck(args []string) error {
	fs := flag.NewFlagSet("toolcheck", flag.ContinueOnError)
	common := addCommon(fs)
	repo := fs.String("repo", "client_golang", "repository to check")
	runID := fs.String("run-id", "", "run identifier")
	timeoutSec := fs.Int("timeout", 1800, "command timeout in seconds")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, specs, err := common.resolve()
	if err != nil {
		return err
	}
	spec, ok := specByName(specs, *repo)
	if !ok {
		return fmt.Errorf("unknown repository %q", *repo)
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	ws, _, err := lookupRepo(stateValue, *repo)
	if err != nil {
		return err
	}
	if *runID == "" {
		*runID = time.Now().UTC().Format("20060102T150405Z")
	}
	work := filepath.Join(common.dataDir, "toolcheck", *repo)
	if err := prepareGitWorktree(ws.Dir, work); err != nil {
		return err
	}
	snapshot, err := buildSnapshot(context.Background(), RepoSpec{Name: "toolcheck-" + *repo}, WorkspaceInfo{
		Name: "toolcheck-" + *repo, Dir: work, Commit: ws.Commit, Files: ws.Files, Bytes: ws.Bytes,
	}, common.dataDir, 1)
	if err != nil {
		return err
	}
	script, err := filepath.Abs(filepath.Join(common.dataDir, "toolcheck", "toolcheck.sh"))
	if err != nil {
		return err
	}
	if err := writeText(script, toolcheckScript); err != nil {
		return err
	}
	env := append(taskEnv(spec), "TOOLCHECK_SYMBOL="+spec.Symbol)
	if len(spec.TestPkgs) > 0 {
		env = append(env, "TOOLCHECK_TEST_PKG="+spec.TestPkgs[0])
	}
	baselineOut := filepath.Join(common.resultsDir, "toolcheck", *repo, "baseline.txt")
	mountOut := filepath.Join(common.resultsDir, "toolcheck", *repo, "mount.txt")
	if err := mkdirAll(filepath.Dir(baselineOut)); err != nil {
		return err
	}
	out, code, elapsed, err := runCommand(work, time.Duration(*timeoutSec)*time.Second, env, "sh", script)
	if err != nil {
		return err
	}
	if err := writeText(baselineOut, out); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "toolcheck: baseline exit=%d in %s\n", code, elapsed.Round(time.Millisecond))
	base := filepath.Join(common.dataDir, "toolcheck-runs", *runID, *repo)
	mountLog := filepath.Join(base, "mount.raw.log")
	result, err := runMountCommand(context.Background(), mountExecConfig{
		RunID: *runID, Repo: *repo, Commit: ws.Commit, SnapshotID: snapshot.SnapshotID, StoreDir: snapshot.StoreDir,
		WorkDir: base, CacheDir: filepath.Join(base, "cache"), StateDir: filepath.Join(base, "state"),
		SpoolDir: filepath.Join(base, "spool"), MountPoint: filepath.Join(base, "mnt"),
		ResultPath: filepath.Join(base, "result.json"), LogPath: mountLog,
		CacheBytes: 512 << 20, MemoryBytes: 256 << 20, PolicyMode: string(access.ModeOff), TimeoutSec: *timeoutSec,
		Command: []string{"sh", script}, Env: env,
	})
	if err != nil {
		return err
	}
	mounted, err := os.ReadFile(mountLog)
	if err != nil {
		return err
	}
	if err := writeText(mountOut, string(mounted)); err != nil {
		return err
	}
	verdict := compareToolOutput(string(out), string(mounted))
	verdictPath := filepath.Join(common.resultsDir, "toolcheck", *repo, "verdict.json")
	if err := writeJSON(verdictPath, map[string]any{
		"runID": *runID, "repo": *repo, "commit": ws.Commit, "snapshotID": snapshot.SnapshotID,
		"baselineExit": code, "mountExit": result.ExitCode,
		"mountSetupUs": result.MountSetupUs, "bytesFetched": result.BytesFetched,
		"diskFootprintBytes": result.DiskFootprint, "blocks": verdict,
	}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "toolcheck: mount exit=%d; comparison at %s\n", result.ExitCode, verdictPath)
	for _, block := range verdict {
		fmt.Fprintf(os.Stderr, "toolcheck: %-22s equal=%v baselineExit=%d mountExit=%d\n",
			block.Name, block.Equal, block.BaselineExit, block.MountExit)
	}
	return nil
}

// toolBlock is the comparison of one command between the two paths.
type toolBlock struct {
	Name         string `json:"name"`
	Equal        bool   `json:"equal"`
	BaselineExit int    `json:"baselineExit"`
	MountExit    int    `json:"mountExit"`
	BaselineHash string `json:"baselineHash"`
	MountHash    string `json:"mountHash"`
	BaselineBytes int   `json:"baselineBytes"`
	MountBytes   int    `json:"mountBytes"`
	Diff         string `json:"diff,omitempty"`
}

// prepareGitWorktree copies the workspace and initializes a git repository
// with a fixed identity, so git commands have a real index to read.
func prepareGitWorktree(source, target string) error {
	if _, err := os.Stat(filepath.Join(target, ".git")); err == nil {
		return nil
	}
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := mkdirAll(filepath.Dir(target)); err != nil {
		return err
	}
	if out, code, _, err := runCommand("", 10*time.Minute, nil, "cp", "-a", source, target); err != nil || code != 0 {
		return fmt.Errorf("copy workspace: %v %s", err, tail(out, 400))
	}
	env := []string{
		"GIT_AUTHOR_NAME=benchmark", "GIT_AUTHOR_EMAIL=benchmark@example.com",
		"GIT_COMMITTER_NAME=benchmark", "GIT_COMMITTER_EMAIL=benchmark@example.com",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	}
	for _, command := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "-A"},
		{"commit", "-q", "-m", "benchmark baseline"},
	} {
		out, code, _, err := runCommand(target, 10*time.Minute, env, "git", command...)
		if err != nil || code != 0 {
			return fmt.Errorf("git %s: %v %s", strings.Join(command, " "), err, tail(out, 400))
		}
	}
	return nil
}

// compareToolOutput splits both logs into labelled blocks and compares them.
func compareToolOutput(baseline, mounted string) []toolBlock {
	left := splitToolBlocks(baseline)
	right := splitToolBlocks(mounted)
	names := make([]string, 0, len(left))
	for name := range left {
		names = append(names, name)
	}
	for name := range right {
		if _, ok := left[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]toolBlock, 0, len(names))
	for _, name := range names {
		lb, lok := left[name]
		rb, rok := right[name]
		block := toolBlock{
			Name: name, BaselineExit: lb.exit, MountExit: rb.exit,
			BaselineHash: hashText(lb.body), MountHash: hashText(rb.body),
			BaselineBytes: len(lb.body), MountBytes: len(rb.body),
		}
		block.Equal = lok && rok && lb.exit == rb.exit && lb.body == rb.body
		if !block.Equal {
			block.Diff = firstDifference(lb.body, rb.body)
		}
		out = append(out, block)
	}
	return out
}

// toolSection is one labelled command output.
type toolSection struct {
	body string
	exit int
}

// splitToolBlocks parses the script's "=== name" / "=== exit N" framing.
func splitToolBlocks(log string) map[string]toolSection {
	blocks := make(map[string]toolSection)
	lines := strings.Split(log, "\n")
	name := ""
	var body strings.Builder
	flush := func() {
		if name == "" {
			return
		}
		section := blocks[name]
		section.body = strings.TrimRight(body.String(), "\n")
		blocks[name] = section
		body.Reset()
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "=== ") {
			if rest, ok := strings.CutPrefix(line, "=== exit "); ok {
				// The body belongs to the block named above, so flush it before
				// clearing the name.
				flush()
				section := blocks[name]
				section.exit = atoi(strings.TrimSpace(rest))
				blocks[name] = section
				name = ""
				continue
			}
			flush()
			name = strings.TrimSpace(strings.TrimPrefix(line, "=== "))
			continue
		}
		if name != "" {
			body.WriteString(line)
			body.WriteString("\n")
		}
	}
	flush()
	return blocks
}

// firstDifference returns a short description of where two outputs differ.
func firstDifference(left, right string) string {
	leftLines := strings.Split(left, "\n")
	rightLines := strings.Split(right, "\n")
	for index := 0; index < len(leftLines) && index < len(rightLines); index++ {
		if leftLines[index] != rightLines[index] {
			return fmt.Sprintf("line %d: baseline=%q mount=%q", index+1, truncate(leftLines[index], 120), truncate(rightLines[index], 120))
		}
	}
	if len(leftLines) != len(rightLines) {
		return fmt.Sprintf("line count differs: baseline=%d mount=%d", len(leftLines), len(rightLines))
	}
	return ""
}

// truncate shortens a string for a log line.
func truncate(value string, size int) string {
	if len(value) <= size {
		return value
	}
	return value[:size] + "..."
}

// hashText returns a stable digest of one block.
func hashText(value string) string {
	return format.Digest(fmt.Sprintf("%d:%s", len(value), value)).String()
}

// toolSemantic is one filesystem behaviour checked across phases.
type toolSemantic struct {
	Name     string `json:"name"`
	Expected string `json:"expected"`
	Observed string `json:"observed"`
	Pass     bool   `json:"pass"`
	Detail   string `json:"detail,omitempty"`
}
