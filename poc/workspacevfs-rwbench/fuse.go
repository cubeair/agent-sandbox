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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// fuseConfig is everything the child process needs. It is passed as a file so
// the command line stays short and the child can report a JSON result back.
type fuseConfig struct {
	RunID       string   `json:"runID"`
	Repo        string   `json:"repo"`
	Commit      string   `json:"commit"`
	SnapshotID  string   `json:"snapshotID"`
	StoreDir    string   `json:"storeDir"`
	SourceDir   string   `json:"sourceDir"`
	Variant     string   `json:"variant"`
	Class       string   `json:"class"`
	Rep         int      `json:"rep"`
	Session     int      `json:"session"`
	TracePath   string   `json:"tracePath"`
	WorkDir     string   `json:"workDir"`
	CacheDir    string   `json:"cacheDir"`
	StateDir    string   `json:"stateDir"`
	SpoolDir    string   `json:"spoolDir"`
	MountPoint  string   `json:"mountPoint"`
	ResultPath  string   `json:"resultPath"`
	CacheBytes  int64    `json:"cacheBytes"`
	MemoryBytes int64    `json:"memoryBytes"`
	Concurrency int      `json:"concurrency"`
	PolicyMode  string   `json:"policyMode"`
	RunTask     bool     `json:"runTask"`
	TimeoutSec  int      `json:"timeoutSec"`
	Spec        RepoSpec `json:"spec"`
	// AgentSession, when set, replaces the trace replay with the agent session
	// stored at that path. PolicyPath selects variant H's planner.
	AgentSession string `json:"agentSession"`
	PolicyPath   string `json:"policyPath"`
	Trajectory   string `json:"trajectory"`
}

// runFuseSession runs one trace through a real FUSE mount. A session is retried
// once if the child dies: the FUSE server in go-fuse can retire all of its
// request readers under heavy readahead, which leaves the mount hanging without
// an error, so the parent enforces liveness by retrying a fresh session.
func runFuseSession(ctx context.Context, cfg fuseConfig) (SessionResult, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		result, err := runFuseOnce(ctx, cfg)
		if err == nil {
			if attempt > 1 {
				result.Notes += fmt.Sprintf("; retried after a failed mount session (%v)", lastErr)
			}
			return result, nil
		}
		lastErr = err
		fmt.Fprintf(os.Stderr, "fuse: attempt %d failed: %v\n", attempt, err)
		for _, dir := range []string{cfg.CacheDir, cfg.SpoolDir, cfg.MountPoint} {
			_ = os.RemoveAll(dir)
		}
		_ = os.Remove(cfg.ResultPath)
	}
	return SessionResult{}, lastErr
}

// runFuseOnce runs one session child process inside a user namespace.
func runFuseOnce(ctx context.Context, cfg fuseConfig) (SessionResult, error) {
	if err := mkdirAll(filepath.Dir(cfg.ResultPath)); err != nil {
		return SessionResult{}, err
	}
	configPath := filepath.Join(cfg.WorkDir, "fuse-config.json")
	if err := writeJSON(configPath, cfg); err != nil {
		return SessionResult{}, err
	}
	_ = os.Remove(cfg.ResultPath)
	exe, err := os.Executable()
	if err != nil {
		return SessionResult{}, err
	}
	args := []string{"-Urm", exe, "__fuse", "--config", configPath}
	timeout := 10 * time.Minute
	if cfg.TimeoutSec > 0 {
		timeout = time.Duration(cfg.TimeoutSec) * time.Second
	}
	out, code, elapsed, err := runCommandGroup(cfg.WorkDir, timeout, "unshare", args...)
	if err != nil {
		return SessionResult{}, err
	}
	if code != 0 {
		return SessionResult{}, fmt.Errorf("fuse child exited %d after %s: %s", code, elapsed.Round(time.Millisecond), tail(out, 1200))
	}
	data, err := os.ReadFile(cfg.ResultPath)
	if err != nil {
		return SessionResult{}, fmt.Errorf("fuse child wrote no result: %w (output %s)", err, tail(out, 800))
	}
	result := SessionResult{}
	if err := json.Unmarshal(data, &result); err != nil {
		return SessionResult{}, fmt.Errorf("decode fuse result: %w", err)
	}
	return result, nil
}

// runFuseChild mounts the snapshot, replays the trace through the mount, runs
// the repository task against it, and writes the measured session.
func runFuseChild(ctx context.Context, cfg fuseConfig) error {
	start := time.Now()
	// go-fuse caps concurrent FUSE request readers at min(GOMAXPROCS, 16) and a
	// reader retires when the cap is reached. With the cap at the CPU count,
	// brief bursts of concurrent kernel requests can retire every reader and
	// leave the mount waiting forever. Raise the cap for the mount process only.
	runtime.GOMAXPROCS(16)
	cfg.debugf("start")
	installDebugDump(cfg)
	var ops []Op
	if cfg.AgentSession == "" {
		var err error
		ops, err = readTrace(cfg.TracePath)
		if err != nil {
			return err
		}
	}
	if err := mkdirAll(cfg.MountPoint); err != nil {
		return err
	}
	opened, err := openPolicyView(ctx, procOptions{
		RunID: cfg.RunID, Repo: cfg.Repo, Commit: cfg.Commit, SnapshotID: cfg.SnapshotID,
		StoreDir: cfg.StoreDir, SourceDir: cfg.SourceDir, Variant: cfg.Variant, Class: cfg.Class,
		Rep: cfg.Rep, Session: cfg.Session, WorkDir: cfg.WorkDir, CacheDir: cfg.CacheDir,
		StateDir: cfg.StateDir, SpoolDir: cfg.SpoolDir, CacheBytes: cfg.CacheBytes,
		MemoryBytes: cfg.MemoryBytes, Concurrency: cfg.Concurrency,
		PolicyMode: access.Mode(cfg.PolicyMode), Spec: cfg.Spec,
	}, mustLocal(cfg.StoreDir), format.Digest(cfg.SnapshotID))
	if err != nil {
		return err
	}
	defer opened.close()
	sampler := startPeakSampler(opened.cache)
	cfg.debugf("view open")

	mounted, err := mountPolicyView(cfg.MountPoint, opened, cfg.WorkDir, start)
	if err != nil {
		return err
	}
	mountSetupUs := mounted.setupUs
	server := mounted.server
	unmounting := mounted.unmounting
	cfg.debugf("mounted after %dµs", mountSetupUs)

	if cfg.AgentSession != "" {
		script, err := readAgentScript(cfg.AgentSession)
		if err != nil {
			return err
		}
		result, err := runAgentInMount(ctx, cfg, script, opened, start)
		if err != nil {
			return err
		}
		result.MountSetupUs = mountSetupUs
		unmounting.Store(true)
		if err := server.Unmount(); err != nil {
			return fmt.Errorf("unmount %s: %w", cfg.MountPoint, err)
		}
		cfg.debugf("agent session done, unmounted")
		if err := writeJSON(cfg.ResultPath, result); err != nil {
			return err
		}
		if result.Mismatches > 0 || result.ReadErrors > 0 {
			return fmt.Errorf("content check failed: %d mismatches, %d read errors", result.Mismatches, result.ReadErrors)
		}
		return nil
	}

	result := SessionResult{
		RunID: cfg.RunID, Repo: cfg.Repo, Commit: cfg.Commit, SnapshotID: cfg.SnapshotID,
		Variant: cfg.Variant, Mode: "mount", Class: cfg.Class, Rep: cfg.Rep, Session: cfg.Session,
		MountSetupUs: mountSetupUs,
	}
	volume := newOSView(cfg.MountPoint)
	exec := newTraceExecutor(ops, cfg.SourceDir, volume, start)
	exec.attach(opened.session, opened.cache)
	progress := &atomic.Int64{}
	progress.Store(time.Now().UnixNano())
	watchdog := &atomic.Bool{}
	watchdog.Store(true)
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if !watchdog.Load() {
				continue
			}
			idle := time.Since(time.Unix(0, progress.Load()))
			if idle > 60*time.Second {
				fmt.Fprintf(os.Stderr, "fuse session stalled for %s; restarting it\n", idle.Round(time.Second))
				os.Exit(4)
			}
		}
	}()
	exec.onOp = func(index int, op Op, elapsed time.Duration) {
		progress.Store(time.Now().UnixNano())
	}
	if cfg.debugEnabled() {
		inner := exec.onOp
		exec.onBegin = func(index int, op Op) {
			if index%100 == 0 {
				cfg.debugf("begin op %d/%d %s %s off=%d len=%d", index+1, len(ops), op.Op, op.Path, op.Offset, op.Length)
			}
		}
		exec.onOp = func(index int, op Op, elapsed time.Duration) {
			inner(index, op, elapsed)
			if elapsed > 200*time.Millisecond {
				cfg.debugf("slow op %d/%d %s %s took=%s", index+1, len(ops), op.Op, op.Path, elapsed.Round(time.Millisecond))
			}
		}
	}
	runErr := exec.run(ctx)
	watchdog.Store(false)
	cfg.debugf("trace done err=%v", runErr)
	volume.Close()
	cfg.debugf("view closed")
	result.Ops = int64(len(ops))
	result.Reads = exec.reads
	result.Writes = exec.writes
	result.BytesRequested = exec.bytesRequested
	result.ReadErrors = exec.readErrors
	result.Mismatches = exec.mismatches
	result.FirstReadUs = exec.firstReadUs
	if exec.firstReadUs > 0 {
		result.FirstReadAfterMountUs = exec.firstReadUs - mountSetupUs
	}
	result.ReadP50Us = percentile(exec.latencies, 0.50)
	result.ReadP90Us = percentile(exec.latencies, 0.90)
	result.ReadP99Us = percentile(exec.latencies, 0.99)
	result.ReadMaxUs = percentile(exec.latencies, 1)
	result.SessionMs = time.Since(start).Milliseconds()
	result.DirLoads = opened.volume.DirLoads()
	result.DiskPeakBytes = sampler.finish()

	if cfg.RunTask {
		taskStart := time.Now()
		task := runTask(ctx, cfg.MountPoint, cfg.Spec)
		result.TaskMs = time.Since(taskStart).Milliseconds()
		result.TaskResult = task.result
		result.TaskDetail = tail(task.detail, 600)
	}
	unmounting.Store(true)
	if err := server.Unmount(); err != nil {
		return fmt.Errorf("unmount %s: %w", cfg.MountPoint, err)
	}
	cfg.debugf("unmounted")
	closeStart := time.Now()
	metrics, err := opened.session.Close(ctx)
	result.FoldMs = time.Since(closeStart).Milliseconds()
	if err != nil {
		return err
	}
	cfg.debugf("session closed")
	result.Hits = metrics.Hits
	result.HitRatio = metrics.HitRatio
	result.PrefetchFiles = metrics.PrefetchFiles
	result.PrefetchBytes = metrics.PrefetchBytes
	result.PrefetchWasted = metrics.PrefetchWasted
	result.PrefetchDropped = metrics.PrefetchDropped
	result.PlanFiles = metrics.PlanFiles
	result.ModelSessions = metrics.ModelSessions
	result.BytesFetched = opened.cache.Stats().FetchedBytes
	stats := opened.cache.Stats()
	result.FetchedObjects = stats.FetchedObjects
	result.L1Hits = stats.L1Hits
	result.L2Hits = stats.L2Hits
	result.CacheMisses = stats.Misses
	result.CacheBytes = stats.L2Bytes
	result.SpoolBytes = dirSize(cfg.SpoolDir)
	if peak := result.CacheBytes + result.SpoolBytes; peak > result.DiskPeakBytes {
		result.DiskPeakBytes = peak
	}
	sessionID := fmt.Sprintf("%s-%s-%s-r%d-s%d", cfg.RunID, cfg.Variant, cfg.Class, cfg.Rep, cfg.Session)
	if size, ok := journalBytesFor(cfg.StateDir, sessionID); ok {
		result.JournalBytes, result.JournalSource = size, "measured"
	} else if cfg.Variant == variantOnDemand {
		result.JournalSource = "none-mode-off"
	} else {
		result.JournalSource = "missing"
	}
	result.DiskFootprintBytes = result.DiskPeakBytes + result.JournalBytes
	result.Notes = "blocks measured through the kernel FUSE mount"
	if cfg.RunTask {
		result.Notes += "; cache and fetch counters include the task's reads, latencies do not"
	}
	if err := writeJSON(cfg.ResultPath, result); err != nil {
		return err
	}
	if runErr != nil {
		return runErr
	}
	if result.Mismatches > 0 || result.ReadErrors > 0 {
		return fmt.Errorf("content check failed: %d mismatches, %d read errors", result.Mismatches, result.ReadErrors)
	}
	return nil
}

// mountedView is one live FUSE mount.
type mountedView struct {
	server     *fuse.Server
	setupUs    int64
	unmounting *atomic.Bool
}

// Unmount stops the server without tripping the liveness watchdog.
func (m *mountedView) Unmount() error {
	m.unmounting.Store(true)
	return m.server.Unmount()
}

// mountPolicyView mounts an opened view and returns the live mount. start is
// the child's start time, so setupUs can include opening the view.
func mountPolicyView(mountPoint string, opened *procView, workDir string, start time.Time) (*mountedView, error) {
	root := &fuseNode{backend: &fuseBackend{volume: opened.volume, mount: mountPoint}}
	timeout := time.Second
	mountOpts := &fs.Options{
		MountOptions: fuse.MountOptions{
			DirectMount:   true,
			FsName:        "wsvfs",
			Name:          "wsvfs",
			MaxWrite:      1 << 20,
			MaxReadAhead:  128 << 10,
			DisableXAttrs: true,
			// go-fuse retires request readers when the reader count reaches its
			// cap; under bursts of kernel requests every reader can retire and
			// leave the mount waiting for a reply. A single reader keeps the
			// connection live. Requests are still handled one at a time, so the
			// mount row measures a serialized FUSE server and the report says so.
			SingleThreaded: true,
		},
		EntryTimeout: &timeout,
		AttrTimeout:  &timeout,
	}
	if logFile, err := os.Create(filepath.Join(workDir, "fuse.log")); err == nil {
		defer logFile.Close()
		mountOpts.MountOptions.Logger = log.New(logFile, "", log.LstdFlags|log.Lmicroseconds)
	}
	server, err := fs.Mount(mountPoint, root, mountOpts)
	if err != nil {
		return nil, fmt.Errorf("mount %s: %w", mountPoint, err)
	}
	if err := server.WaitMount(); err != nil {
		return nil, fmt.Errorf("wait mount: %w", err)
	}
	unmounting := &atomic.Bool{}
	go func() {
		server.Wait()
		if unmounting.Load() {
			return
		}
		fmt.Fprintln(os.Stderr, "fuse server exited while the session was running")
		os.Exit(3)
	}()
	return &mountedView{server: server, setupUs: time.Since(start).Microseconds(), unmounting: unmounting}, nil
}

// debugEnabled reports whether the child should write phase logs.
func (cfg fuseConfig) debugEnabled() bool { return os.Getenv("WSVFS_RWBENCH_DEBUG") != "" }

// debugf appends one phase line to the session's debug log.
func (cfg fuseConfig) debugf(format string, args ...any) {
	if !cfg.debugEnabled() {
		return
	}
	file, err := os.OpenFile(filepath.Join(cfg.WorkDir, "debug.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintf(file, "%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, args...))
}

// installDebugDump writes all goroutine stacks when the child receives
// SIGUSR1, so a stalled FUSE session can be inspected without killing it.
func installDebugDump(cfg fuseConfig) {
	if !cfg.debugEnabled() {
		return
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	go func() {
		for range signals {
			writeGoroutineDump(cfg)
		}
	}()
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			writeGoroutineDump(cfg)
		}
	}()
}

// writeGoroutineDump writes all stacks to the session directory.
func writeGoroutineDump(cfg fuseConfig) {
	buf := make([]byte, 16<<20)
	n := runtime.Stack(buf, true)
	file, err := os.OpenFile(filepath.Join(cfg.WorkDir, "goroutines.txt"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	_, _ = file.Write(buf[:n])
	file.Close()
}

// runCommandGroup runs a command in its own process group and kills the whole
// group on timeout. unshare does not forward signals, so killing only the
// unshare process would orphan the mount-namespace child.
func runCommandGroup(dir string, timeout time.Duration, name string, args ...string) (string, int, time.Duration, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	elapsed := time.Since(start)
	code := 0
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
			err = nil
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = -1
			err = fmt.Errorf("%s timed out after %s", name, timeout)
		}
	}
	return out.String(), code, elapsed, err
}

// mustLocal opens a local store or panics, because a failure means the run is
// misconfigured rather than unlucky.
func mustLocal(dir string) *store.Local {
	local, err := store.OpenLocal(dir)
	if err != nil {
		panic(err)
	}
	return local
}
