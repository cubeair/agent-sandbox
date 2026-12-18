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
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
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
	// ReadOnly opens the volume without a write path, so mutations return EROFS.
	ReadOnly bool `json:"readOnly"`
	// SnapshotAfter writes the session tree as a new snapshot when the command
	// finishes, which lets a later mount verify persistence.
	SnapshotAfter bool `json:"snapshotAfter"`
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
	// SnapshotID is the snapshot written when SnapshotAfter is set.
	SnapshotID string `json:"snapshotID,omitempty"`
	Error      string `json:"error,omitempty"`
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
		PolicyMode: access.Mode(cfg.PolicyMode), ReadOnly: cfg.ReadOnly,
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
	if cfg.SnapshotAfter {
		snapped, err := opened.volume.Snapshot(ctx)
		if err != nil {
			return fmt.Errorf("snapshot after command: %w", err)
		}
		result.SnapshotID = string(snapped.ID)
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
// the source tree, then checks filesystem semantics across a snapshot.
func cmdToolcheck(args []string) error {
	fs := flag.NewFlagSet("toolcheck", flag.ContinueOnError)
	common := addCommon(fs)
	repo := fs.String("repo", "client_golang", "repository to check")
	runID := fs.String("run-id", "", "run identifier")
	timeoutSec := fs.Int("timeout", 1800, "command timeout in seconds")
	mountTool := fs.String("mount-tool", "mountcheck", "mount helper built from the fuseadapter package")
	pocTreeFlag := fs.String("poc-tree", "", "tree of the PoC source under test (default: git tree of --repo-root)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	repoRoot, specs, err := common.resolve()
	if err != nil {
		return err
	}
	pocTree := *pocTreeFlag
	if pocTree == "" {
		pocTree = treeOf(repoRoot)
	}
	pocCommit := commitOf(repoRoot)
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
	scriptDir := filepath.Join(common.dataDir, "toolcheck")
	if err := mkdirAll(scriptDir); err != nil {
		return err
	}
	script := filepath.Join(scriptDir, "toolcheck.sh")
	if err := writeText(script, toolcheckScript); err != nil {
		return err
	}
	metaSet := filepath.Join(scriptDir, "metadata_set.py")
	metaVerify := filepath.Join(scriptDir, "metadata_verify.py")
	errnoProbe := filepath.Join(scriptDir, "errno_probe.py")
	for path, body := range map[string]string{metaSet: metadataSetScript, metaVerify: metadataVerifyScript, errnoProbe: errnoProbeScript} {
		if err := writeText(path, body); err != nil {
			return err
		}
	}
	verifyScript := filepath.Join(scriptDir, "verify.sh")
	readOnlyScript := filepath.Join(scriptDir, "readonly.sh")
	if err := writeText(verifyScript, "python3 "+metaVerify+"\n"); err != nil {
		return err
	}
	if err := writeText(readOnlyScript, "python3 "+errnoProbe+"\n"); err != nil {
		return err
	}
	mmapProbe := filepath.Join(scriptDir, "mmap_probe.py")
	if err := writeText(mmapProbe, mmapProbeScript); err != nil {
		return err
	}
	baselineScript := filepath.Join(scriptDir, "toolcheck-baseline.sh")
	if err := writeText(baselineScript, toolcheckScript+"\npython3 "+mmapProbe+"\n"); err != nil {
		return err
	}
	phase1 := filepath.Join(scriptDir, "toolcheck-phase1.sh")
	if err := writeText(phase1, toolcheckScript+"\npython3 "+mmapProbe+"\npython3 "+metaSet+"\n"); err != nil {
		return err
	}
	env := append(taskEnv(spec), "TOOLCHECK_SYMBOL="+spec.Symbol)
	if len(spec.TestPkgs) > 0 {
		env = append(env, "TOOLCHECK_TEST_PKG="+spec.TestPkgs[0])
	}
	baselineOut := filepath.Join(common.resultsDir, "toolcheck", *repo, "baseline.txt")
	if err := mkdirAll(filepath.Dir(baselineOut)); err != nil {
		return err
	}
	out, code, elapsed, err := runCommand(work, time.Duration(*timeoutSec)*time.Second, env, "sh", baselineScript)
	if err != nil {
		return err
	}
	if err := writeText(baselineOut, out); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "toolcheck: baseline exit=%d in %s\n", code, elapsed.Round(time.Millisecond))

	base := filepath.Join(common.dataDir, "toolcheck-runs", *runID, *repo)
	runPhase := func(name, scriptPath, snapshotID string, readOnly, snapshotAfter bool, logName string) (int, string, string, error) {
		dir := filepath.Join(base, name)
		if err := os.RemoveAll(dir); err != nil {
			return 0, "", "", err
		}
		for _, sub := range []string{"mnt", "spool", "cache"} {
			if err := mkdirAll(filepath.Join(dir, sub)); err != nil {
				return 0, "", "", err
			}
		}
		resultPath := filepath.Join(dir, "result.json")
		args := []string{"-Urm", *mountTool,
			"--store", snapshot.StoreDir, "--snapshot", snapshotID,
			"--mount", filepath.Join(dir, "mnt"), "--spool", filepath.Join(dir, "spool"),
			"--cache", filepath.Join(dir, "cache"), "--result", resultPath}
		if readOnly {
			args = append(args, "--read-only")
		}
		if snapshotAfter {
			args = append(args, "--snapshot-after")
		}
		args = append(args, "--", "sh", scriptPath)
		out, code, _, err := runCommand("", time.Duration(*timeoutSec)*time.Second, env, "unshare", args...)
		if err != nil {
			return 0, "", "", err
		}
		if err := writeText(filepath.Join(common.resultsDir, "toolcheck", *repo, logName), out); err != nil {
			return 0, "", "", err
		}
		snapshotOut := ""
		if data, err := os.ReadFile(resultPath); err == nil {
			var parsed struct {
				SnapshotID string `json:"snapshotID"`
			}
			if json.Unmarshal(data, &parsed) == nil {
				snapshotOut = parsed.SnapshotID
			}
		}
		return code, out, snapshotOut, nil
	}

	phase1Code, phase1Out, afterWrite, err := runPhase("phase1", phase1, snapshot.SnapshotID, false, true, "mount.txt")
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "toolcheck: phase1 exit=%d snapshot=%s\n", phase1Code, short(afterWrite))
	if afterWrite == "" {
		return fmt.Errorf("phase1 wrote no snapshot")
	}
	_, phase2Out, _, err := runPhase("phase2", verifyScript, afterWrite, false, false, "phase2-verify.txt")
	if err != nil {
		return err
	}
	_, phase3Out, _, err := runPhase("phase3", readOnlyScript, afterWrite, true, false, "phase3-readonly.txt")
	if err != nil {
		return err
	}

	// Restore the same snapshot into a plain directory. This is the PoC's
	// restore path, not a mount, so it answers a different question: does the
	// snapshot keep the link and the mode when materialized.
	restoreDir := filepath.Join(base, "restore")
	if err := os.RemoveAll(restoreDir); err != nil {
		return err
	}
	local, err := store.OpenLocal(snapshot.StoreDir)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: 256 << 20})
	if err != nil {
		return err
	}
	restored, err := vfs.Restore(context.Background(), local, cache, format.Digest(afterWrite), vfs.RestoreOptions{Target: restoreDir})
	closeErr := cache.Close()
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	if closeErr != nil {
		return closeErr
	}
	restoreOut, restoreCode, _, err := runCommand(restoreDir, time.Minute, nil, "python3", metaVerify)
	if err != nil {
		return err
	}

	regression := compareToolOutput(string(out), stripMetadata(string(phase1Out)))
	first := parseMetaProbe(string(phase1Out))
	second := parseMetaProbe(string(phase2Out))
	third := parseErrnoProbe(string(phase3Out))
	fourth := parseMetaProbe(restoreOut)
	semantics := []toolSemantic{
		symlinkSemantic(first, second, fourth),
		chmodSemantic(first, second, fourth),
		readOnlySemantic(third),
		hardlinkSemantic(second),
		xattrSemantic(second),
	}
	verdictPath := filepath.Join(common.resultsDir, "toolcheck", *repo, "verdict.json")
	if err := writeJSON(verdictPath, map[string]any{
		"runID": *runID, "repo": *repo, "commit": ws.Commit, "tree": pocTree, "pocTree": pocTree, "pocCommit": pocCommit,
		"snapshotID": snapshot.SnapshotID, "snapshotAfterWrite": afterWrite,
		"baselineExit": code, "mountExit": phase1Code,
		"blocks": regression,
		"semantics": semantics, "restoreCode": restoreCode, "restored": restored,
	}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "toolcheck: mount exit=%d; comparison at %s\n", phase1Code, verdictPath)
	for _, block := range regression {
		fmt.Fprintf(os.Stderr, "toolcheck: %-22s equal=%v baselineExit=%d mountExit=%d\n",
			block.Name, block.Equal, block.BaselineExit, block.MountExit)
	}
	for _, item := range semantics {
		fmt.Fprintf(os.Stderr, "toolcheck: %-22s pass=%v observed=%s\n", item.Name, item.Pass, item.Observed)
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
	// The copy carries the upstream .git directory. Drop it so the worktree
	// gets its own single-commit history and a deterministic `git status`.
	if err := os.RemoveAll(filepath.Join(target, ".git")); err != nil {
		return err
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

// toolMeta is the output of the metadata probes.
type toolMeta struct {
	Readlink string
	IsLink   bool
	Mode     string
	Content  string
	Follows  string
	Errno    map[string]string
}

// parseMetaProbe reads the key=value lines the probes print.
func parseMetaProbe(out string) toolMeta {
	meta := toolMeta{Errno: map[string]string{}}
	for _, line := range strings.Split(out, "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch name {
		case "readlink":
			meta.Readlink = value
		case "lstat_islink":
			meta.IsLink = value == "True"
		case "mode":
			meta.Mode = value
		case "content":
			meta.Content = value
		case "link_follows":
			meta.Follows = value
		case "chmod", "hardlink", "xattr", "unlink":
			meta.Errno[name] = value
		}
	}
	return meta
}

// parseErrnoProbe reads the errno lines from the read-only probe.
func parseErrnoProbe(out string) map[string]string {
	result := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		if name == "chmod" || name == "hardlink" || name == "xattr" || name == "unlink" {
			result[name] = value
		}
	}
	return result
}

// stripMetadata drops the probe block so the regression comparison sees the
// same blocks as the baseline script.
func stripMetadata(out string) string {
	if index := strings.Index(out, "=== metadata"); index >= 0 {
		return out[:index]
	}
	return out
}

// treeOf reports the git tree of a worktree, or "" when git is unavailable.
func treeOf(dir string) string {
	out, code, _, err := runCommand(dir, 30*time.Second, nil, "git", "rev-parse", "HEAD^{tree}")
	if err != nil || code != 0 {
		return ""
	}
	return strings.TrimSpace(out)
}

// commitOf returns the short commit of the checkout under test.
func commitOf(dir string) string {
	out, code, _, err := runCommand(dir, 30*time.Second, nil, "git", "rev-parse", "--short=8", "HEAD")
	if err != nil || code != 0 {
		return ""
	}
	return strings.TrimSpace(out)
}

// symlinkSemantic checks create, readlink, Lstat, snapshot, remount, restore.
func symlinkSemantic(first, second, restored toolMeta) toolSemantic {
	pass := first.IsLink && first.Readlink == "meta" &&
		second.IsLink && second.Readlink == "meta" && second.Follows == "mode-data" &&
		restored.IsLink && restored.Readlink == "meta"
	return toolSemantic{
		Name:     "symlink-roundtrip",
		Expected: "link -> meta; Lstat reports a link; survives snapshot, remount, and restore",
		Observed: fmt.Sprintf("mount: readlink=%s lstat_islink=%v; after snapshot: readlink=%s lstat_islink=%v follow=%s; restore: readlink=%s lstat_islink=%v",
			first.Readlink, first.IsLink, second.Readlink, second.IsLink, second.Follows, restored.Readlink, restored.IsLink),
		Pass: pass,
	}
}

// chmodSemantic checks that a mode survives a snapshot and a remount.
func chmodSemantic(first, second, restored toolMeta) toolSemantic {
	pass := first.Mode == "644" && second.Mode == "644" && restored.Mode == "644"
	return toolSemantic{
		Name:     "chmod-persist",
		Expected: "644 survives snapshot, remount, and restore",
		Observed: fmt.Sprintf("mount=%s; after snapshot=%s; restore=%s", first.Mode, second.Mode, restored.Mode),
		Pass:     pass,
	}
}

// readOnlySemantic checks that a read-only volume answers EROFS.
func readOnlySemantic(errno map[string]string) toolSemantic {
	value := errno["chmod"]
	pass := strings.Contains(value, "ERRNO:30")
	return toolSemantic{
		Name:     "readonly-chmod",
		Expected: "EROFS (errno 30) on a read-only volume",
		Observed: value,
		Pass:     pass,
	}
}

// hardlinkSemantic records the hard-link limitation.
func hardlinkSemantic(writable toolMeta) toolSemantic {
	value := writable.Errno["hardlink"]
	pass := strings.Contains(value, "ERRNO:95")
	return toolSemantic{
		Name:     "hardlink",
		Expected: "EOPNOTSUPP (errno 95)",
		Observed: value,
		Pass:     pass,
		Detail:   "hard links are not implemented; the error is explicit",
	}
}

// xattrSemantic records the extended-attribute limitation. It is never a
// compatibility pass: neither transport stores xattrs.
func xattrSemantic(writable toolMeta) toolSemantic {
	value := writable.Errno["xattr"]
	return toolSemantic{
		Name:     "xattr",
		Expected: "ENOTSUP (errno 95), documented limitation",
		Observed: value,
		Pass:     strings.Contains(value, "ERRNO:95") && false,
		Detail:   "neither transport stores extended attributes, so this is a limitation, not compatibility",
	}
}

// metadataSetScript creates the link and changes the mode inside the mount.
const metadataSetScript = `import os, stat
root = '.toolcheck-probe'
os.makedirs(root, exist_ok=True)
target = os.path.join(root, 'meta')
with open(target, 'w') as handle:
    handle.write('mode-data\n')
link = os.path.join(root, 'meta-link')
if os.path.islink(link) or os.path.exists(link):
    os.remove(link)
os.symlink('meta', link)
os.chmod(target, 0o600)
os.chmod(target, 0o644)
print('readlink=%s' % os.readlink(link))
print('lstat_islink=%s' % stat.S_ISLNK(os.lstat(link).st_mode))
print('mode=%o' % stat.S_IMODE(os.stat(target).st_mode))
`

// metadataVerifyScript reads the link and the mode back after a remount.
const metadataVerifyScript = `import os, stat, errno
root = '.toolcheck-probe'
link = os.path.join(root, 'meta-link')
target = os.path.join(root, 'meta')
print('readlink=%s' % os.readlink(link))
print('lstat_islink=%s' % stat.S_ISLNK(os.lstat(link).st_mode))
print('mode=%o' % stat.S_IMODE(os.stat(target).st_mode))
try:
    with open(link) as handle:
        print('link_follows=%s' % handle.read().strip())
except OSError as error:
    print('link_follows=ERRNO:%d' % error.errno)

def probe(name, fn):
    try:
        fn()
        print('%s=OK' % name)
    except OSError as error:
        print('%s=ERRNO:%d:%s' % (name, error.errno, errno.errorcode.get(error.errno, '?')))

probe('hardlink', lambda: os.link(target, os.path.join(root, 'meta-hard')))
probe('xattr', lambda: os.setxattr(target, 'user.bench', b'1'))
`

// errnoProbeScript checks mutations on a read-only volume.
const errnoProbeScript = `import os, errno
root = '.toolcheck-probe'
target = os.path.join(root, 'meta')
link = os.path.join(root, 'meta-link')

def probe(name, fn):
    try:
        fn()
        print('%s=OK' % name)
    except OSError as error:
        print('%s=ERRNO:%d:%s' % (name, error.errno, errno.errorcode.get(error.errno, '?')))

probe('chmod', lambda: os.chmod(target, 0o600))
probe('unlink', lambda: os.unlink(link))
`

// mmapProbeScript reports whether a writable handle can be mapped.
const mmapProbeScript = `import mmap, errno, os
print('=== mmap')
os.makedirs('.toolcheck-probe', exist_ok=True)
target = '.toolcheck-probe/mmap.bin'
with open(target, 'wb') as seed:
    seed.write(b'x')
try:
    with open(target, 'r+b') as handle:
        mapped = mmap.mmap(handle.fileno(), 0)
        print('mmap=OK:%s' % mapped[:1].decode())
        mapped.close()
except OSError as error:
    print('mmap=ERRNO:%d:%s' % (error.errno, errno.errorcode.get(error.errno, '?')))
print('=== exit 0')
`
