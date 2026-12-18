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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// Agent session phases, in execution order.
const (
	phaseExplore = "explore"
	phaseSearch  = "search"
	phaseRead    = "read"
	phaseEdit    = "edit"
	phaseVerify  = "verify"
	phasePreload = "preload"
)

// agentPhases lists the scripted phases in order.
func agentPhases() []string {
	return []string{phaseExplore, phaseSearch, phaseRead, phaseEdit, phaseVerify}
}

// agentMatch is one match the generator found while preparing the session.
type agentMatch struct {
	Path string
	Line int
}

// generateAgentSession derives the session script for one workspace.
//
// The generated sequence is fixed for a commit and a seed: the search runs once
// here, on the source tree, so every variant and repetition replays the same
// paths, offsets, and commands. The script is the artifact the runner executes;
// the JSONL event stream next to it is the same session in the DeepSeek Harness
// session-log shape.
func generateAgentSession(ctx context.Context, spec RepoSpec, ws WorkspaceInfo, outDir string, seed int64) (AgentScript, error) {
	if err := mkdirAll(outDir); err != nil {
		return AgentScript{}, err
	}
	symbol := spec.Symbol
	searchRoot := spec.LocateRoot
	if searchRoot == "" {
		searchRoot = "."
	}
	matches, command, err := prepareSearch(ctx, ws.Dir, symbol, searchRoot)
	if err != nil {
		return AgentScript{}, err
	}
	if len(matches) == 0 {
		return AgentScript{}, fmt.Errorf("%s: no matches for %q under %s", spec.Name, symbol, searchRoot)
	}
	// Rank files by match count, then path, so the read set is stable.
	counts := make(map[string]int, len(matches))
	firstLine := make(map[string]int, len(matches))
	for _, match := range matches {
		counts[match.Path]++
		if _, ok := firstLine[match.Path]; !ok {
			firstLine[match.Path] = match.Line
		}
	}
	type ranked struct {
		path  string
		count int
	}
	ranking := make([]ranked, 0, len(counts))
	for path, count := range counts {
		ranking = append(ranking, ranked{path: path, count: count})
	}
	slices.SortFunc(ranking, func(a, b ranked) int {
		if a.count != b.count {
			return b.count - a.count
		}
		return strings.Compare(a.path, b.path)
	})
	build := &agentBuilder{spec: spec, seed: seed}
	build.rules = []string{
		"the script is generated once per commit and seed and replayed byte for byte",
		"search runs the real ripgrep binary over " + searchRoot,
		"read opens the 8 files with the most matches, 4 KiB around the first match",
		"edit appends a no-op comment to 2 files under " + spec.FixDir + " and reads it back",
		"verify searches for the marker with ripgrep, then runs go build and go test",
	}

	// Explore: directory shape, README, and Go file count.
	build.add(AgentAction{Phase: phaseExplore, Tool: "bash", Note: "tree shape",
		Command: "find . -maxdepth 2 -type d -not -path '*/.*' | sort | head -30"})
	if _, err := os.Stat(filepath.Join(ws.Dir, "README.md")); err == nil {
		build.add(AgentAction{Phase: phaseExplore, Tool: "bash", Note: "project overview",
			Command: "head -60 README.md"})
	}
	build.add(AgentAction{Phase: phaseExplore, Tool: "bash", Note: "Go file count",
		Command: "find . -type f -name '*.go' | wc -l"})

	// Search: the same command the generator ran, then a per-file match count.
	build.add(AgentAction{Phase: phaseSearch, Tool: "grep", Note: "locate the symbol",
		Command: command + " | head -60", Expect: symbol})
	build.add(AgentAction{Phase: phaseSearch, Tool: "bash", Note: "which files match most",
		Command: fmt.Sprintf("rg -c -F %s %s | sort -t: -k2,2nr | head -10",
			shellQuote(symbol), shellQuote(searchRoot))})

	// Read: snippets around the first match of the top files.
	readFiles := make([]string, 0, 8)
	for _, entry := range ranking {
		if len(readFiles) == 8 {
			break
		}
		content, err := os.ReadFile(filepath.Join(ws.Dir, filepath.FromSlash(entry.path)))
		if err != nil || len(content) == 0 {
			continue
		}
		offset := lineStartOffset(content, firstLine[entry.path]) - 512
		if offset < 0 {
			offset = 0
		}
		length := min64(int64(len(content))-offset, 4096)
		if length <= 0 {
			continue
		}
		build.add(AgentAction{Phase: phaseRead, Tool: "read", Path: entry.path, Offset: offset,
			Length: length, Note: "snippet around the first match"})
		readFiles = append(readFiles, entry.path)
	}
	if len(readFiles) == 0 {
		return AgentScript{}, fmt.Errorf("%s: no readable match files", spec.Name)
	}

	// Edit: two files under the fix directory.
	edits := chooseEditTargets(ws, spec, readFiles)
	if len(edits) == 0 {
		return AgentScript{}, fmt.Errorf("%s: no editable Go files under %s", spec.Name, spec.FixDir)
	}
	marker := fmt.Sprintf("wsvfs-agentbench edit %d", seed)
	payload := "\n// " + marker + "\n"
	for _, path := range edits {
		size, err := fileSize(ws.Dir, path)
		if err != nil {
			return AgentScript{}, err
		}
		for offset := int64(0); offset < size; offset += traceChunk {
			length := min64(size-offset, traceChunk)
			build.add(AgentAction{Phase: phaseEdit, Tool: "read", Path: path, Offset: offset,
				Length: length, Note: "open before edit"})
		}
		build.add(AgentAction{Phase: phaseEdit, Tool: "writeat", Path: path, Offset: size,
			Length: int64(len(payload)), Data: payload, Note: "append the marker"})
		build.add(AgentAction{Phase: phaseEdit, Tool: "read", Path: path, Offset: size,
			Length: int64(len(payload)), Note: "read the edit back"})
	}

	// Verify: a real search must see the edit, then build and test the module.
	build.add(AgentAction{Phase: phaseVerify, Tool: "bash", Note: "the edit is visible to a real search",
		Command: fmt.Sprintf("rg -n -F %s %s", shellQuote(marker), strings.Join(quoteAll(edits), " ")),
		Expect:  marker, TimeoutSec: 300})
	if len(spec.BuildPkgs) > 0 {
		build.add(AgentAction{Phase: phaseVerify, Tool: "bash", Note: "repository build", TimeoutSec: 900,
			Command: "go build -buildvcs=false " + strings.Join(spec.BuildPkgs, " ")})
	}
	if len(spec.TestPkgs) > 0 {
		build.add(AgentAction{Phase: phaseVerify, Tool: "bash", Note: "repository tests", TimeoutSec: 1200,
			Command: "go test -count=1 -buildvcs=false " + strings.Join(spec.TestPkgs, " ")})
	}

	script := AgentScript{
		Repo: spec.Name, Commit: ws.Commit, Seed: seed, Symbol: symbol,
		Rules: build.rules, Actions: build.actions, Phases: agentPhases(),
		FilesPath: filepath.Join(outDir, "files.jsonl"),
	}
	manifestPath := filepath.Join(outDir, "session.json")
	script.Path = manifestPath
	if err := writePlanFiles(script.FilesPath, ws.Dir); err != nil {
		return AgentScript{}, err
	}
	if err := writeJSON(manifestPath, script); err != nil {
		return AgentScript{}, err
	}
	if err := writeAgentLog(strings.TrimSuffix(manifestPath, ".json")+".jsonl", script); err != nil {
		return AgentScript{}, err
	}
	return script, nil
}

// prepareSearch runs ripgrep on the source tree and returns the matches plus the
// exact command the session will replay.
func prepareSearch(ctx context.Context, root, symbol, searchRoot string) ([]agentMatch, string, error) {
	if _, err := exec.LookPath("rg"); err != nil {
		return nil, "", errors.New("ripgrep (rg) is not installed; the agent benchmark needs it for the search phase")
	}
	args := []string{"-n", "--no-heading", "-m", "1", "-F", symbol}
	if searchRoot != "." {
		args = append(args, searchRoot)
	}
	out, code, elapsed, err := runCommand(root, 10*time.Minute, nil, "rg", args...)
	if err != nil {
		return nil, "", err
	}
	if code != 0 {
		return nil, "", fmt.Errorf("rg %q under %s exited %d: %s", symbol, searchRoot, code, tail(out, 400))
	}
	fmt.Fprintf(os.Stderr, "agent: search %q under %s matched in %s\n", symbol, searchRoot, elapsed.Round(time.Millisecond))
	var matches []agentMatch
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) < 2 {
			continue
		}
		path := strings.TrimPrefix(parts[0], "./")
		number, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		matches = append(matches, agentMatch{Path: path, Line: number})
	}
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuoteIfNeeded(arg))
	}
	return matches, "rg " + strings.Join(quoted, " "), nil
}

// agentBuilder accumulates actions in execution order.
type agentBuilder struct {
	spec    RepoSpec
	seed    int64
	actions []AgentAction
	rules   []string
}

// add appends one action and assigns its sequence number.
func (b *agentBuilder) add(action AgentAction) {
	action.Seq = len(b.actions) + 1
	b.actions = append(b.actions, action)
}

// chooseEditTargets picks the files the edit phase changes. It prefers files
// the search already read, then fills from the fix directory in path order.
func chooseEditTargets(ws WorkspaceInfo, spec RepoSpec, readFiles []string) []string {
	var chosen []string
	for _, path := range readFiles {
		if strings.HasPrefix(path, spec.FixDir+"/") && strings.HasSuffix(path, ".go") {
			chosen = append(chosen, path)
			if len(chosen) == 2 {
				return chosen
			}
		}
	}
	for _, file := range listFiles(ws.Dir) {
		if len(chosen) == 2 {
			break
		}
		if !strings.HasPrefix(file.Path, spec.FixDir+"/") || !strings.HasSuffix(file.Path, ".go") {
			continue
		}
		if excludedFromSearch(file.Path) || containsString(chosen, file.Path) {
			continue
		}
		chosen = append(chosen, file.Path)
	}
	return chosen
}

// lineStartOffset returns the byte offset where a 1-based line begins.
func lineStartOffset(content []byte, line int) int64 {
	if line <= 1 {
		return 0
	}
	current := 1
	for index, value := range content {
		if value != '\n' {
			continue
		}
		current++
		if current == line {
			return int64(index + 1)
		}
	}
	return int64(len(content))
}

// fileSize returns the size of one workspace file.
func fileSize(root, rel string) (int64, error) {
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// shellQuote quotes one argument for sh.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// shellQuoteIfNeeded quotes an argument unless it is a plain word.
func shellQuoteIfNeeded(value string) string {
	if value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == '/' || r == '=' || r == ':' || r == '*' ||
			r == '?' || r == '[' || r == ']' || r == ',')
	}) < 0 {
		return value
	}
	return shellQuote(value)
}

// quoteAll quotes every value.
func quoteAll(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, shellQuote(value))
	}
	return out
}

// writePlanFiles writes the path and size of every workspace file, one JSON
// object per line. A planner reads this instead of walking the snapshot.
func writePlanFiles(path, root string) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	writer := bufio.NewWriterSize(file, 256<<10)
	encoder := json.NewEncoder(writer)
	for _, meta := range listFiles(root) {
		if err := encoder.Encode(map[string]any{"path": meta.Path, "size": meta.Size}); err != nil {
			file.Close()
			return err
		}
	}
	if err := writer.Flush(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// writeAgentLog writes the session as an append-only event stream: a session
// opens one turn per phase, each turn issues its tool calls, and every call is
// paired with a result the runner appends later.
func writeAgentLog(path string, script AgentScript) error {
	writer, err := newTrajectoryWriter(path)
	if err != nil {
		return err
	}
	defer writer.close()
	writer.emit(AgentEvent{Event: "session/start", Arguments: mustJSON(map[string]any{
		"repo": script.Repo, "commit": script.Commit, "seed": script.Seed, "symbol": script.Symbol,
		"files": script.FilesPath,
	})})
	turn := 0
	for _, phase := range script.Phases {
		actions := make([]AgentAction, 0, 8)
		for _, action := range script.Actions {
			if action.Phase == phase {
				actions = append(actions, action)
			}
		}
		if len(actions) == 0 {
			continue
		}
		turn++
		writer.emit(AgentEvent{Event: "turn/start", Turn: turn, Phase: phase})
		for _, action := range actions {
			writer.emit(AgentEvent{Event: "tool/call", Turn: turn, Phase: phase,
				CallID: fmt.Sprintf("c%d", action.Seq), Name: action.Tool, Arguments: mustJSON(action)})
		}
		writer.emit(AgentEvent{Event: "turn/end", Turn: turn, Phase: phase})
	}
	writer.emit(AgentEvent{Event: "session/end"})
	return writer.error()
}

// trajectoryWriter appends events to a JSONL file.
type trajectoryWriter struct {
	file *os.File
	enc  *json.Encoder
	seq  int
	err  error
}

// newTrajectoryWriter creates the file.
func newTrajectoryWriter(path string) (*trajectoryWriter, error) {
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return nil, err
	}
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &trajectoryWriter{file: file, enc: json.NewEncoder(file)}, nil
}

// emit writes one event.
func (w *trajectoryWriter) emit(event AgentEvent) {
	if w.err != nil {
		return
	}
	w.seq++
	event.Seq = w.seq
	if err := w.enc.Encode(event); err != nil {
		w.err = err
	}
}

// error returns the first write error.
func (w *trajectoryWriter) error() error { return w.err }

// close closes the file.
func (w *trajectoryWriter) close() {
	if w.file != nil {
		w.file.Close()
	}
}

// mustJSON marshals a value or returns null.
func mustJSON(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage("null")
	}
	return data
}

// readAgentScript loads a generated session.
func readAgentScript(path string) (AgentScript, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return AgentScript{}, err
	}
	script := AgentScript{}
	if err := json.Unmarshal(data, &script); err != nil {
		return AgentScript{}, err
	}
	if len(script.Actions) == 0 {
		return AgentScript{}, fmt.Errorf("%s has no actions", path)
	}
	return script, nil
}

// agentSessionConfig is everything one agent session needs.
type agentSessionConfig struct {
	RunID      string
	Repo       string
	Commit     string
	SnapshotID string
	Variant    string
	Mode       string
	Rep        int
	Script     AgentScript
	SourceDir  string
	// Root is the directory the tools run in: a restored tree or a FUSE mount.
	Root       string
	Spec       RepoSpec
	Cache      *store.Cache
	Volume     *vfs.FS
	Session    *access.Session
	Started    time.Time
	Trajectory string
}

// agentRunner replays one script against one view.
type agentRunner struct {
	cfg       agentSessionConfig
	view      view
	result    SessionResult
	written   map[string]bool
	sourceBuf map[string][]byte
	phases    map[string]*PhaseStat
	traj      *trajectoryWriter
	latencies []int64
	firstRead int64
	actions   int64
	phaseName string
	phaseAt   time.Time
	failures  int64
}

// runAgentSession executes the script and returns the measured session.
func runAgentSession(ctx context.Context, cfg agentSessionConfig, v view) (SessionResult, error) {
	runner := &agentRunner{
		cfg: cfg, view: v, written: make(map[string]bool), sourceBuf: make(map[string][]byte),
		phases: make(map[string]*PhaseStat),
		result: SessionResult{
			RunID: cfg.RunID, Repo: cfg.Repo, Commit: cfg.Commit, SnapshotID: cfg.SnapshotID,
			Variant: cfg.Variant, Mode: cfg.Mode, Class: "agent", Rep: cfg.Rep,
		},
	}
	traj, err := newTrajectoryWriter(cfg.Trajectory)
	if err != nil {
		return runner.result, err
	}
	runner.traj = traj
	defer traj.close()
	runner.traj.emit(AgentEvent{Event: "session/start", Arguments: mustJSON(map[string]any{
		"repo": cfg.Repo, "commit": cfg.Commit, "variant": cfg.Variant, "rep": cfg.Rep,
	})})

	for _, action := range cfg.Script.Actions {
		if action.Phase != runner.phaseName {
			runner.closePhase()
			runner.phaseName = action.Phase
			runner.phaseAt = time.Now()
			runner.traj.emit(AgentEvent{Event: "turn/start", Phase: action.Phase})
		}
		ok, detail := runner.exec(ctx, action)
		runner.actions++
		stat := runner.phase()
		stat.Actions++
		callID := fmt.Sprintf("c%d", action.Seq)
		runner.traj.emit(AgentEvent{Event: "tool/call", Phase: action.Phase,
			CallID: callID, Name: action.Tool, Arguments: mustJSON(action)})
		runner.traj.emit(AgentEvent{Event: "tool/result", Phase: action.Phase,
			CallID: callID, OK: &ok, Detail: tail(detail, 240)})
		if !ok {
			runner.failures++
			stat.Failed++
		}
		if action.Note == "repository tests" {
			if ok {
				runner.result.TaskResult = "pass"
				runner.result.TaskDetail = tail(detail, 400)
			} else {
				runner.result.TaskResult = "fail"
				runner.result.TaskDetail = tail(detail, 400)
			}
		}
	}
	runner.closePhase()
	runner.traj.emit(AgentEvent{Event: "session/end"})
	if err := runner.traj.error(); err != nil {
		return runner.result, err
	}
	result := runner.result
	result.Actions = runner.actions
	result.Ops = runner.actions
	result.FirstReadUs = runner.firstRead
	result.ReadP50Us = percentile(runner.latencies, 0.50)
	result.ReadP90Us = percentile(runner.latencies, 0.90)
	result.ReadP99Us = percentile(runner.latencies, 0.99)
	result.ReadMaxUs = percentile(runner.latencies, 1)
	result.Phases = make(map[string]PhaseStat, len(runner.phases))
	for name, stat := range runner.phases {
		result.Phases[name] = *stat
	}
	if result.TaskResult == "" {
		if stat, ok := runner.phases[phaseVerify]; ok && stat.Actions > 0 {
			result.TaskResult = "unknown"
		}
	}
	if runner.failures > 0 {
		result.Notes = fmt.Sprintf("%d of %d scripted actions failed", runner.failures, runner.actions)
	}
	return result, nil
}

// phase returns the running phase counters.
func (r *agentRunner) phase() *PhaseStat {
	stat, ok := r.phases[r.phaseName]
	if !ok {
		stat = &PhaseStat{}
		r.phases[r.phaseName] = stat
	}
	return stat
}

// closePhase accounts the elapsed time of the running phase.
func (r *agentRunner) closePhase() {
	if r.phaseName == "" || r.phaseAt.IsZero() {
		return
	}
	stat := r.phase()
	stat.Ms = time.Since(r.phaseAt).Milliseconds()
	r.traj.emit(AgentEvent{Event: "turn/end", Phase: r.phaseName})
	r.phaseName = ""
}

// exec runs one scripted action.
func (r *agentRunner) exec(ctx context.Context, action AgentAction) (bool, string) {
	switch action.Tool {
	case "bash", "grep":
		timeout := time.Duration(action.TimeoutSec) * time.Second
		if timeout <= 0 {
			timeout = 2 * time.Minute
		}
		out, code, elapsed, err := runCommand(r.cfg.Root, timeout, taskEnv(r.cfg.Spec), "sh", "-c", action.Command)
		if err != nil {
			return false, err.Error()
		}
		ok := code == 0 && (action.Expect == "" || strings.Contains(out, action.Expect))
		detail := fmt.Sprintf("exit %d in %s: %s", code, elapsed.Round(time.Millisecond), tail(out, 240))
		if !ok && action.Expect != "" && code == 0 {
			detail += " (result did not contain the expected text)"
		}
		return ok, detail
	case "read":
		size, err := r.view.Stat(ctx, action.Path)
		if err != nil {
			return false, err.Error()
		}
		length := min64(action.Length, size-action.Offset)
		if length <= 0 {
			return false, fmt.Sprintf("read window outside %s (size %d)", action.Path, size)
		}
		began := time.Now()
		data, err := r.view.ReadAt(ctx, action.Path, action.Offset, length)
		latency := time.Since(began)
		if err != nil {
			r.result.ReadErrors++
			return false, err.Error()
		}
		r.result.Reads++
		r.result.BytesRequested += int64(len(data))
		r.phase().Reads++
		r.phase().BytesRequested += int64(len(data))
		r.latencies = append(r.latencies, latency.Microseconds())
		if r.firstRead == 0 && len(data) > 0 {
			r.firstRead = time.Since(r.cfg.Started).Microseconds()
		}
		if err := r.checkRead(action, data); err != nil {
			r.result.Mismatches++
			return false, err.Error()
		}
		return true, fmt.Sprintf("%d bytes at %d in %s", len(data), action.Offset, latency.Round(time.Microsecond))
	case "writeat":
		if err := r.view.WriteAt(ctx, action.Path, action.Offset, []byte(action.Data)); err != nil {
			return false, err.Error()
		}
		r.result.Writes++
		r.written[action.Path] = true
		return true, fmt.Sprintf("%d bytes at %d", len(action.Data), action.Offset)
	default:
		return false, "unknown tool " + action.Tool
	}
}

// checkRead compares a read with the source tree. Edits are checked by reading
// the marker back, so a written file is skipped here.
func (r *agentRunner) checkRead(action AgentAction, got []byte) error {
	if r.written[action.Path] || len(got) == 0 {
		return nil
	}
	content, ok := r.sourceBuf[action.Path]
	if !ok {
		data, err := os.ReadFile(filepath.Join(r.cfg.SourceDir, filepath.FromSlash(action.Path)))
		if err != nil {
			return err
		}
		content = data
		r.sourceBuf[action.Path] = data
	}
	end := action.Offset + int64(len(got))
	if end > int64(len(content)) {
		return fmt.Errorf("read %s [%d,%d) is outside the source file", action.Path, action.Offset, end)
	}
	if !bytes.Equal(got, content[action.Offset:end]) {
		return fmt.Errorf("read %s [%d,%d) differs from the source", action.Path, action.Offset, end)
	}
	return nil
}

// writeShadowReport records the plan, the observed read set, and their overlap.
func writeShadowReport(dir string, cfg fuseConfig, plan Plan, tap *pathTap, result SessionResult) error {
	observed := tap.snapshot()
	planned := make(map[string]bool, len(plan.Items))
	for _, item := range plan.Items {
		planned[item.Path] = true
	}
	hit := make([]string, 0, len(plan.Items))
	missed := make([]string, 0, len(plan.Items))
	for _, item := range plan.Items {
		if containsString(observed, item.Path) {
			hit = append(hit, item.Path)
		} else {
			missed = append(missed, item.Path)
		}
	}
	unplanned := make([]string, 0, len(observed))
	for _, path := range observed {
		if !planned[path] {
			unplanned = append(unplanned, path)
		}
	}
	precision, recall := 0.0, 0.0
	if len(plan.Items) > 0 {
		precision = float64(len(hit)) / float64(len(plan.Items))
	}
	if len(observed) > 0 {
		recall = float64(len(hit)) / float64(len(observed))
	}
	path := filepath.Join(dir, fmt.Sprintf("shadow-%s-rep%d.json", strings.ToLower(cfg.Variant), cfg.Rep))
	return writeJSON(path, map[string]any{
		"runID": cfg.RunID, "repo": cfg.Repo, "variant": cfg.Variant, "rep": cfg.Rep,
		"policy": plan.Planner, "planFiles": len(plan.Items), "planBytes": plan.Bytes,
		"observedFiles": len(observed), "observedBytes": result.BytesRequested,
		"hitFiles": len(hit), "missedFiles": len(missed), "unplannedFiles": len(unplanned),
		"precision": precision, "recall": recall,
		"planned":   plan.Items, "hit": hit, "missed": missed, "unplanned": unplanned,
		"fetchedBytes": result.BytesFetched, "hitRatio": result.HitRatio,
	})
}

// copyModelArtifact copies the policy model next to the session evidence, so a
// reader can check that variant C ran with a real model instead of silently
// falling back to mode off. It returns the copied path, or "" when the state
// directory holds no model.
func copyModelArtifact(stateDir, targetDir, repo, variant string, rep int) (string, error) {
	matches, err := filepath.Glob(filepath.Join(stateDir, "ws-*", "snap-*", "model.json"))
	if err != nil || len(matches) == 0 {
		return "", nil
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		return "", err
	}
	dir := filepath.Join(targetDir, fmt.Sprintf("model-%s-%s-rep%d", repo, strings.ToLower(variant), rep))
	if err := mkdirAll(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "model.json")
	if err := writeText(path, string(data)); err != nil {
		return "", err
	}
	return path, nil
}

// ensureAgentLearned teaches the adaptive policy in two unmeasured sessions
// with the same script, then copies the learned state into the measured
// session's state directory. Without this step variant C starts with an empty
// model on every run and cannot plan anything.
func ensureAgentLearned(ctx context.Context, common *commonFlags, flags agentRunFlags, dirs agentDirs, script AgentScript, prepared preparedRepo) error {
	learnRoot := filepath.Join(common.dataDir, "agent-runs", flags.runID, dirs.repo, "agent", fmt.Sprintf("rep%d", dirs.rep), "learn")
	stateDir := filepath.Join(learnRoot, "state")
	marker := filepath.Join(learnRoot, ".done")
	if _, err := os.Stat(marker); err != nil {
		if err := os.RemoveAll(learnRoot); err != nil {
			return err
		}
		for i := 1; i <= 2; i++ {
			work := filepath.Join(learnRoot, fmt.Sprintf("warmup-%d", i))
			if err := mkdirAll(work); err != nil {
				return err
			}
			session := agentDirs{
				base: work, cacheDir: filepath.Join(work, "cache"), stateDir: stateDir,
				spoolDir: filepath.Join(work, "spool"), mountPoint: filepath.Join(work, "mnt"),
				resultPath: filepath.Join(work, "result.json"),
				trajectory: filepath.Join(learnRoot, fmt.Sprintf("warmup-%d.jsonl", i)),
				repo: dirs.repo, variant: variantAdaptive, rep: -i,
			}
			if _, err := runFuseAgent(ctx, session, script, prepared, flags); err != nil {
				return fmt.Errorf("learning session %d: %w", i, err)
			}
			cleanupAgentDirs(session)
		}
		if err := writeText(marker, fmt.Sprintf("two learning sessions for %s rep %d\n", dirs.repo, dirs.rep)); err != nil {
			return err
		}
	}
	if err := mkdirAll(dirs.stateDir); err != nil {
		return err
	}
	out, code, _, err := runCommand("", time.Minute, nil, "cp", "-a", stateDir+"/.", dirs.stateDir+"/")
	if err != nil || code != 0 {
		return fmt.Errorf("copy learned state: %v %s", err, tail(out, 300))
	}
	return nil
}

// runAgentProc runs variant A: restore the snapshot, then run the session on the
// restored directory.
func runAgentProc(ctx context.Context, dirs agentDirs, script AgentScript, prepared preparedRepo, flags agentRunFlags) (SessionResult, error) {
	start := time.Now()
	opened, err := openProcView(ctx, procOptions{
		RunID: flags.runID, Repo: dirs.repo, Commit: prepared.WS.Commit, SnapshotID: prepared.Snap.SnapshotID,
		StoreDir: prepared.Snap.StoreDir, SourceDir: prepared.WS.Dir, Variant: variantFull, Class: "agent",
		Rep: dirs.rep, Session: 1, WorkDir: dirs.base, CacheDir: dirs.cacheDir, StateDir: dirs.stateDir,
		SpoolDir: dirs.spoolDir, CacheBytes: flags.cacheBytes, MemoryBytes: flags.memoryBytes,
		Concurrency: flags.concurrency, PolicyMode: access.ModeOff, Spec: prepared.Spec,
	})
	if err != nil {
		return SessionResult{}, err
	}
	defer opened.close()
	setupUs := time.Since(start).Microseconds()
	volume := newOSView(opened.restoreDir)
	defer volume.Close()
	result, err := runAgentSession(ctx, agentSessionConfig{
		RunID: flags.runID, Repo: dirs.repo, Commit: prepared.WS.Commit, SnapshotID: prepared.Snap.SnapshotID,
		Variant: variantFull, Mode: "proc", Rep: dirs.rep, Script: script, SourceDir: prepared.WS.Dir,
		Root: opened.restoreDir, Spec: prepared.Spec, Started: start, Trajectory: dirs.trajectory,
	}, volume)
	if err != nil {
		return result, err
	}
	result.RestoreMs = opened.restoreMs
	result.RestoreBytes = opened.restoreBytes
	result.FirstFetchUs = setupUs
	result.SessionMs = time.Since(start).Milliseconds()
	result.DiskPeakBytes = dirSize(opened.restoreDir)
	result.SpoolBytes = result.DiskPeakBytes
	result.DiskFootprintBytes = result.DiskPeakBytes
	result.BytesFetched = opened.restoreBytes
	result.JournalSource = "none"
	result.Policy = "full-restore"
	failures := result.Notes
	result.Notes = "variant A restores the snapshot into a directory and runs the same script there"
	if failures != "" {
		result.Notes += "; " + failures
	}
	return result, nil
}

// agentDirs is where one agent session writes.
type agentDirs struct {
	base       string
	cacheDir   string
	stateDir   string
	spoolDir   string
	mountPoint string
	resultPath string
	trajectory string
	repo       string
	variant    string
	rep        int
}

// agentRunFlags are the agent matrix controls.
type agentRunFlags struct {
	runID       string
	reps        int
	cacheBytes  int64
	memoryBytes int64
	concurrency int
	policyPath  string
	dropCaches  bool
}

// cmdAgentPrepare materializes the repositories, builds one snapshot each, and
// generates the session scripts.
func cmdAgentPrepare(args []string) error {
	fs := flag.NewFlagSet("agent-prepare", flag.ContinueOnError)
	common := addCommon(fs)
	reposFlag := fs.String("repos", "agent-sandbox,cilium,client_golang", "comma separated repository names")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, specs, err := common.resolve(); err != nil {
		return err
	} else {
		ctx := context.Background()
		value, err := loadStateIfPresent(common.resultsDir)
		if err != nil {
			return err
		}
		value.Snapshots = dropMissingSnapshots(value.Snapshots)
		for _, name := range parseList(*reposFlag) {
			spec, ok := specByName(specs, name)
			if !ok {
				return fmt.Errorf("unknown repository %q", name)
			}
			ws, err := prepareWorkspace(ctx, spec, common.dataDir)
			if err != nil {
				return err
			}
			replaceWorkspace(&value, ws)
			snaps := snapshotsFor(value, name)
			if len(snaps) == 0 {
				snap, err := buildSnapshot(ctx, spec, ws, common.dataDir, 1)
				if err != nil {
					return err
				}
				value.Snapshots = append(value.Snapshots, snap)
				snaps = []SnapshotInfo{snap}
				fmt.Fprintf(os.Stderr, "snapshot: %s id=%s objects=%d bytes=%d build=%dms\n",
					name, snap.SnapshotID, snap.Objects, snap.NewBytes, snap.BuildMs)
			}
			if err := verifyWorkspaceContent(ctx, ws, snaps[0], 64<<20); err != nil {
				return err
			}
			script, err := generateAgentSession(ctx, spec, ws, filepath.Join(common.resultsDir, "agent", name), common.seed)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "agent: %s session with %d actions, %d phases, script %s\n",
				name, len(script.Actions), len(script.Phases), script.Path)
			if err := prewarmAgentTask(ctx, spec, ws); err != nil {
				return err
			}
		}
		if err := writeJSON(filepath.Join(common.resultsDir, "state.json"), value); err != nil {
			return err
		}
		if err := writeText(filepath.Join(common.resultsDir, "deepseek-harness.md"), deepseekReceipt); err != nil {
			return err
		}
	}
	return nil
}

// prewarmAgentTask compiles and tests the repository once in the source
// workspace. Without the test pass the first measured `go test` would also
// compile the test binary, which is toolchain work rather than session work.
func prewarmAgentTask(ctx context.Context, spec RepoSpec, ws WorkspaceInfo) error {
	env := taskEnv(spec)
	if len(spec.BuildPkgs) > 0 {
		args := append([]string{"build", "-buildvcs=false"}, spec.BuildPkgs...)
		out, code, elapsed, err := runCommand(ws.Dir, 20*time.Minute, env, "go", args...)
		if err != nil || code != 0 {
			return fmt.Errorf("prewarm build %s: %v %s", spec.Name, err, tail(out, 800))
		}
		fmt.Fprintf(os.Stderr, "prewarm: %s build in %s\n", spec.Name, elapsed.Round(time.Millisecond))
	}
	if len(spec.TestPkgs) > 0 {
		args := append([]string{"test", "-count=1", "-buildvcs=false"}, spec.TestPkgs...)
		out, code, elapsed, err := runCommand(ws.Dir, 30*time.Minute, env, "go", args...)
		if err != nil || code != 0 {
			return fmt.Errorf("prewarm test %s: %v %s", spec.Name, err, tail(out, 1200))
		}
		fmt.Fprintf(os.Stderr, "prewarm: %s test in %s\n", spec.Name, elapsed.Round(time.Millisecond))
	}
	return nil
}

// cmdAgentRun runs the agent matrix.
func cmdAgentRun(args []string) error {
	fs := flag.NewFlagSet("agent-run", flag.ContinueOnError)
	common := addCommon(fs)
	reposFlag := fs.String("repos", "agent-sandbox,cilium,client_golang", "comma separated repository names")
	variantsFlag := fs.String("variants", "A,B,C,H", "comma separated variants; H needs --policy to preload")
	reps := fs.Int("reps", 3, "repetitions per variant")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "persistent cache quota")
	memoryBytes := fs.Int64("memory-bytes", 256<<20, "in-process cache size")
	concurrency := fs.Int("concurrency", 2, "prefetch workers for variant C")
	policyPath := fs.String("policy", "", "JSON preload policy for variant H (default: no preload)")
	runID := fs.String("run-id", "", "run identifier (default: current time)")
	dropCaches := fs.Bool("drop-caches", false, "drop the OS page cache before each repetition (needs passwordless sudo)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, specs, err := common.resolve()
	if err != nil {
		return err
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	if _, err := plannerFor(*policyPath); err != nil {
		return err
	}
	flags := agentRunFlags{
		runID: *runID, reps: *reps, cacheBytes: *cacheBytes, memoryBytes: *memoryBytes,
		concurrency: *concurrency, policyPath: *policyPath, dropCaches: *dropCaches,
	}
	if flags.runID == "" {
		flags.runID = time.Now().UTC().Format("20060102T150405Z")
	}
	ctx := context.Background()
	rawPath := filepath.Join(common.resultsDir, "raw-agent.csv")
	fmt.Fprintf(os.Stderr, "agent-run: id=%s raw=%s\n", flags.runID, rawPath)
	for _, repo := range parseList(*reposFlag) {
		spec, ok := specByName(specs, repo)
		if !ok {
			return fmt.Errorf("unknown repository %q", repo)
		}
		ws, snap, err := lookupRepo(stateValue, repo)
		if err != nil {
			return err
		}
		prepared := preparedRepo{Spec: spec, WS: ws, Snap: snap}
		script, err := readAgentScript(filepath.Join(common.resultsDir, "agent", repo, "session.json"))
		if err != nil {
			return err
		}
		for rep := 1; rep <= flags.reps; rep++ {
			if flags.dropCaches {
				dropPageCache()
			}
			order := parseList(*variantsFlag)
			if rep%2 == 0 {
				order = reversed(order)
			}
			for _, variant := range order {
				if err := runAgentOne(ctx, common, flags, prepared, script, repo, variant, rep); err != nil {
					return fmt.Errorf("%s %s rep %d: %w", repo, variant, rep, err)
				}
			}
		}
	}
	return writeJSON(filepath.Join(common.resultsDir, "agent-run-meta-"+flags.runID+".json"), map[string]any{
		"runID": flags.runID, "startedAt": time.Now().UTC(), "version": version,
		"seed": common.seed, "reps": flags.reps, "policy": flags.policyPath,
		"cacheBytes": flags.cacheBytes, "memoryBytes": flags.memoryBytes,
		"concurrency": flags.concurrency, "command": joinArgs(os.Args),
	})
}

// runAgentOne prepares one session directory and runs it.
func runAgentOne(ctx context.Context, common *commonFlags, flags agentRunFlags, prepared preparedRepo, script AgentScript, repo, variant string, rep int) error {
	dirs := prepareAgentDirs(common, flags.runID, repo, variant, rep)
	if err := mkdirAll(dirs.base); err != nil {
		return err
	}
	defer cleanupAgentDirs(dirs)
	if variant == variantAdaptive {
		// Variant C must start with the model the policy learned, not with an
		// empty state directory. Two unmeasured sessions teach it.
		if err := ensureAgentLearned(ctx, common, flags, dirs, script, prepared); err != nil {
			return err
		}
	}
	var result SessionResult
	var err error
	switch variant {
	case variantFull:
		result, err = runAgentProc(ctx, dirs, script, prepared, flags)
	case variantOnDemand, variantAdaptive, variantHeuristic:
		result, err = runFuseAgent(ctx, dirs, script, prepared, flags)
	default:
		return fmt.Errorf("unknown variant %q", variant)
	}
	if err != nil {
		return err
	}
	if err := appendAgentRaw(filepath.Join(common.resultsDir, "raw-agent.csv"), result); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "agent: %-14s %-2s rep %d first=%7dµs session=%6dms fetch=%9d hit=%.2f dirs=%5d foot=%9d task=%s\n",
		repo, variant, rep, result.FirstReadUs, result.SessionMs, result.BytesFetched,
		result.HitRatio, result.DirLoads, result.DiskFootprintBytes, result.TaskResult)
	return nil
}

// prepareAgentDirs creates a clean directory for one session and keeps its
// trajectory.
func prepareAgentDirs(common *commonFlags, runID, repo, variant string, rep int) agentDirs {
	base := filepath.Join(common.dataDir, "agent-runs", runID, repo, "agent", fmt.Sprintf("rep%d", rep), strings.ToLower(variant))
	dirs := agentDirs{
		base: base, cacheDir: filepath.Join(base, "cache"), stateDir: filepath.Join(base, "state"),
		spoolDir: filepath.Join(base, "spool"), mountPoint: filepath.Join(base, "mnt"),
		resultPath: filepath.Join(base, "result.json"),
		trajectory: filepath.Join(common.resultsDir, "agent-traces", runID, repo,
			fmt.Sprintf("%s-rep%d.jsonl", strings.ToLower(variant), rep)),
		repo: repo, variant: variant, rep: rep,
	}
	for _, dir := range []string{dirs.cacheDir, dirs.stateDir, dirs.spoolDir, dirs.mountPoint} {
		_ = os.RemoveAll(dir)
	}
	return dirs
}

// cleanupAgentDirs removes the scratch tree of a finished session.
func cleanupAgentDirs(dirs agentDirs) {
	_ = os.RemoveAll(filepath.Join(dirs.base, "restore"))
	_ = os.RemoveAll(dirs.spoolDir)
	_ = os.RemoveAll(dirs.cacheDir)
}

// runFuseAgent mounts the snapshot in a child process and runs the session
// there, so tools see a real POSIX path.
func runFuseAgent(ctx context.Context, dirs agentDirs, script AgentScript, prepared preparedRepo, flags agentRunFlags) (SessionResult, error) {
	return runFuseSession(ctx, fuseConfig{
		RunID: flags.runID, Repo: dirs.repo, Commit: prepared.WS.Commit, SnapshotID: prepared.Snap.SnapshotID,
		StoreDir: prepared.Snap.StoreDir, SourceDir: prepared.WS.Dir, Variant: dirs.variant, Class: "agent",
		Rep: dirs.rep, Session: 1, WorkDir: dirs.base, CacheDir: dirs.cacheDir, StateDir: dirs.stateDir,
		SpoolDir: dirs.spoolDir, MountPoint: dirs.mountPoint, ResultPath: dirs.resultPath,
		CacheBytes: flags.cacheBytes, MemoryBytes: flags.memoryBytes, Concurrency: flags.concurrency,
		PolicyMode: string(policyForVariant(dirs.variant)), RunTask: false, Spec: prepared.Spec,
		TimeoutSec: 1800, AgentSession: script.Path, PolicyPath: flags.policyPath,
		Trajectory: dirs.trajectory,
	})
}

// policyForVariant maps a variant to the adaptive policy mode.
func policyForVariant(variant string) access.Mode {
	if variant == variantAdaptive {
		return access.ModeAuto
	}
	return access.ModeOff
}

// runAgentInMount runs the session through a mounted view. The caller owns the
// mount and passes the session start, so the measured session includes mount
// setup and preload.
func runAgentInMount(ctx context.Context, cfg fuseConfig, script AgentScript, opened *procView, start time.Time) (SessionResult, error) {
	sampler := startPeakSampler(opened.cache)
	fetch := startFirstFetchSampler(opened.cache, start)
	defer fetch.finish()
	volume := newOSView(cfg.MountPoint)
	defer volume.Close()
	tap := newPathTap()
	activeTap = tap
	defer func() { activeTap = nil }()

	var plan Plan
	var planner Planner
	if cfg.Variant == variantHeuristic {
		var err error
		planner, err = plannerFor(cfg.PolicyPath)
		if err != nil {
			return SessionResult{}, err
		}
	}
	preloadStart := time.Now()
	preloadMs := int64(0)
	if planner != nil {
		files, err := readPlanFiles(script.FilesPath)
		if err != nil {
			return SessionResult{}, err
		}
		plan, err = planner.Plan(ctx, PlanInput{
			Repo: cfg.Repo, Commit: cfg.Commit, SnapshotID: cfg.SnapshotID,
			Session: fmt.Sprintf("%s-%s-r%d", cfg.RunID, cfg.Variant, cfg.Rep), Files: files,
		})
		if err != nil {
			return SessionResult{}, err
		}
		if err := writeJSON(filepath.Join(cfg.WorkDir, "plan.json"), plan); err != nil {
			return SessionResult{}, err
		}
		vfsView := newVFSView(opened.volume)
		for _, item := range plan.Items {
			length := min64(item.Length, item.Size-item.Offset)
			if length <= 0 {
				continue
			}
			if _, err := vfsView.ReadAt(ctx, item.Path, item.Offset, length); err != nil {
				return SessionResult{}, fmt.Errorf("preload %s: %w", item.Path, err)
			}
		}
		_ = vfsView.Close()
		preloadMs = time.Since(preloadStart).Milliseconds()
	}

	result, err := runAgentSession(ctx, agentSessionConfig{
		RunID: cfg.RunID, Repo: cfg.Repo, Commit: cfg.Commit, SnapshotID: cfg.SnapshotID,
		Variant: cfg.Variant, Mode: "mount", Rep: cfg.Rep, Script: script, SourceDir: cfg.SourceDir,
		Root: cfg.MountPoint, Spec: cfg.Spec, Cache: opened.cache, Volume: opened.volume,
		Session: opened.session, Started: start, Trajectory: cfg.Trajectory,
	}, volume)
	if err != nil {
		return result, err
	}
	result.PreloadMs = preloadMs
	result.PreloadFiles = int64(plan.Files)
	result.PreloadBytes = plan.Bytes
	result.Policy = plan.Planner
	if plan.Files > 0 {
		result.Phases[phasePreload] = PhaseStat{
			Ms: preloadMs, Actions: int64(plan.Files), Reads: int64(plan.Files), BytesRequested: plan.Bytes,
		}
	}
	result.SessionMs = time.Since(start).Milliseconds()
	result.FirstFetchUs = fetch.finish()
	result.DirLoads = opened.volume.DirLoads()
	result.DiskPeakBytes = sampler.finish()
	closeStart := time.Now()
	metrics, err := opened.session.Close(ctx)
	result.FoldMs = time.Since(closeStart).Milliseconds()
	if err != nil {
		return result, err
	}
	result.Hits = metrics.Hits
	result.HitRatio = metrics.HitRatio
	result.PolicyMode = metrics.Mode
	result.PrefetchFiles = metrics.PrefetchFiles
	result.PrefetchBytes = metrics.PrefetchBytes
	result.PrefetchWasted = metrics.PrefetchWasted
	result.PrefetchDropped = metrics.PrefetchDropped
	result.PlanFiles = metrics.PlanFiles
	result.ModelSessions = metrics.ModelSessions
	stats := opened.cache.Stats()
	result.BytesFetched = stats.FetchedBytes
	result.FetchedObjects = stats.FetchedObjects
	result.L1Hits = stats.L1Hits
	result.L2Hits = stats.L2Hits
	result.CacheMisses = stats.Misses
	result.CacheBytes = stats.L2Bytes
	result.SpoolBytes = dirSize(cfg.SpoolDir)
	if peak := result.CacheBytes + result.SpoolBytes; peak > result.DiskPeakBytes {
		result.DiskPeakBytes = peak
	}
	sessionID := fmt.Sprintf("%s-%s-agent-r%d-s1", cfg.RunID, cfg.Variant, cfg.Rep)
	if size, ok := journalBytesFor(cfg.StateDir, sessionID); ok {
		result.JournalBytes, result.JournalSource = size, "measured"
	} else if cfg.Variant == variantOnDemand || cfg.Variant == variantHeuristic {
		result.JournalSource = "none-mode-off"
	} else {
		result.JournalSource = "missing"
	}
	result.DiskFootprintBytes = result.DiskPeakBytes + result.JournalBytes
	if result.Policy == "" {
		result.Policy = "none"
	}
	if modelFile, err := copyModelArtifact(cfg.StateDir, filepath.Dir(cfg.Trajectory), cfg.Repo, cfg.Variant, cfg.Rep); err == nil {
		result.ModelFile = modelFile
	}
	// Variant H also emits a shadow record: what the planner asked for, what
	// the session actually read, and the overlap. The algorithm side uses it to
	// score a heuristic without rerunning the session.
	if cfg.Variant == variantHeuristic {
		if err := writeShadowReport(filepath.Dir(cfg.Trajectory), cfg, plan, tap, result); err != nil {
			return result, err
		}
	}
	note := "tools ran through a kernel FUSE mount; cache counters include their reads"
	if result.Notes != "" {
		note += "; " + result.Notes
	}
	result.Notes = note
	return result, nil
}

// Variant name for the cold-start heuristic.
const variantHeuristic = "H"

// loadStateIfPresent reads the prepare output, or returns an empty state.
func loadStateIfPresent(resultsDir string) (state, error) {
	data, err := os.ReadFile(filepath.Join(resultsDir, "state.json"))
	if os.IsNotExist(err) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	value := state{}
	if err := json.Unmarshal(data, &value); err != nil {
		return state{}, err
	}
	return value, nil
}

// replaceWorkspace updates or appends one prepared workspace.
func replaceWorkspace(value *state, ws WorkspaceInfo) {
	for i := range value.Workspaces {
		if value.Workspaces[i].Name == ws.Name {
			value.Workspaces[i] = ws
			return
		}
	}
	value.Workspaces = append(value.Workspaces, ws)
}

// snapshotsFor returns the stored snapshots of one repository.
func snapshotsFor(value state, repo string) []SnapshotInfo {
	var out []SnapshotInfo
	for _, snap := range value.Snapshots {
		if snap.Repo == repo {
			out = append(out, snap)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rep < out[j].Rep })
	return out
}

// dropMissingSnapshots removes snapshot entries whose store no longer exists.
// Prepare may run in a new data directory, and a stale entry would point the
// runner at an empty store.
func dropMissingSnapshots(snapshots []SnapshotInfo) []SnapshotInfo {
	out := make([]SnapshotInfo, 0, len(snapshots))
	for _, snap := range snapshots {
		if _, err := os.Stat(snap.StoreDir); err == nil {
			out = append(out, snap)
		}
	}
	return out
}

// firstFetchSampler records when the cache fetched its first byte.
type firstFetchSampler struct {
	cache *store.Cache
	base  int64
	at    atomic.Int64
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
	start time.Time
}

// startFirstFetchSampler starts polling the fetch counter.
func startFirstFetchSampler(cache *store.Cache, start time.Time) *firstFetchSampler {
	sampler := &firstFetchSampler{cache: cache, stop: make(chan struct{}), done: make(chan struct{}), start: start}
	if cache != nil {
		sampler.base = cache.Stats().FetchedBytes
	}
	go func() {
		defer close(sampler.done)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			if cache != nil && cache.Stats().FetchedBytes > sampler.base && sampler.at.Load() == 0 {
				sampler.at.Store(time.Since(start).Microseconds())
			}
			select {
			case <-sampler.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return sampler
}

// finish stops the sampler and returns the first fetch time. It is safe to
// call more than once.
func (s *firstFetchSampler) finish() int64 {
	s.once.Do(func() { close(s.stop) })
	<-s.done
	if s.at.Load() == 0 && s.cache != nil && s.cache.Stats().FetchedBytes > s.base {
		return time.Since(s.start).Microseconds()
	}
	return s.at.Load()
}
