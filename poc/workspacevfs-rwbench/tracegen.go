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
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Trace classes.
const (
	classLocate = "locate"
	classFix    = "fix"
	classBulk   = "bulk"
)

// traceChunk is the read size of the scan phases. It matches what a grep or a
// bulk analyser reads from the page cache, and it is small enough that the VFS
// fetches whole chunks rather than whole files.
const traceChunk int64 = 64 << 10

// generateTraces writes the three task traces for one workspace.
func generateTraces(ctx context.Context, spec RepoSpec, ws WorkspaceInfo, outDir string, seed int64) ([]TraceManifest, error) {
	if err := mkdirAll(outDir); err != nil {
		return nil, err
	}
	manifests := make([]TraceManifest, 0, 3)
	for _, class := range []string{classLocate, classFix, classBulk} {
		manifest, err := generateTrace(ctx, class, spec, ws, outDir, seed)
		if err != nil {
			return nil, fmt.Errorf("%s trace: %w", class, err)
		}
		manifests = append(manifests, manifest)
	}
	return manifests, nil
}

// generateTrace writes one class.
func generateTrace(ctx context.Context, class string, spec RepoSpec, ws WorkspaceInfo, outDir string, seed int64) (TraceManifest, error) {
	writer := &traceBuilder{
		root:   ws.Dir,
		rng:    newRand(seed),
		class:  class,
		seed:   seed,
		repo:   spec.Name,
		commit: ws.Commit,
		files:  make(map[string]struct{}),
	}
	switch class {
	case classLocate:
		if err := writer.buildLocate(ctx, spec); err != nil {
			return TraceManifest{}, err
		}
	case classFix:
		if err := writer.buildFix(ctx, spec); err != nil {
			return TraceManifest{}, err
		}
	case classBulk:
		if err := writer.buildBulk(ctx, spec); err != nil {
			return TraceManifest{}, err
		}
	default:
		return TraceManifest{}, fmt.Errorf("unknown class %q", class)
	}
	return writer.finish(outDir)
}

// traceBuilder accumulates operations and simulated think time.
type traceBuilder struct {
	root   string
	repo   string
	class  string
	commit string
	seed   int64
	rng    *rand.Rand

	ops      []Op
	tsUs     int64
	files    map[string]struct{}
	bytes    int64
	writes   int
	rules    []string
	symbol   string
	rootPath string
	matches  int
	thinkUs  int64
}

// add records one operation and advances the simulated clock by a small
// think time, which is what an agent spends between tool calls.
func (b *traceBuilder) add(op Op) {
	b.tsUs += 5_000 + b.rng.Int63n(45_000)
	op.Seq = len(b.ops) + 1
	op.TsUs = b.tsUs
	b.ops = append(b.ops, op)
	if op.Path != "" {
		b.files[op.Path] = struct{}{}
	}
	if op.Op == "readat" {
		b.bytes += op.Length
	}
	if op.Op == "writeat" {
		b.writes++
	}
}

// statFile records a stat.
func (b *traceBuilder) statFile(rel string) {
	b.add(Op{Op: "stat", Path: rel})
}

// listDir records a directory listing.
func (b *traceBuilder) listDir(rel string) {
	b.add(Op{Op: "list", Path: rel})
}

// readWholeFile records reads that cover a file in traceChunk pieces.
func (b *traceBuilder) readWholeFile(rel string, size int64, note string) {
	if size <= 0 {
		return
	}
	for offset := int64(0); offset < size; offset += traceChunk {
		length := min64(size-offset, traceChunk)
		b.add(Op{Op: "readat", Path: rel, Offset: offset, Length: length, Note: note})
	}
}

// buildLocate models an agent that greps for a symbol and then opens the files
// that matched.
func (b *traceBuilder) buildLocate(ctx context.Context, spec RepoSpec) error {
	b.rules = []string{
		"grep phase reads every candidate .go file in 64 KiB chunks",
		"candidate set excludes vendor/, third_party/, node_modules/, testdata/",
		"candidate set is capped at 2500 files in path order",
		"then stat and read a 4 KiB window around the first match in the 8 files with the most matches",
	}
	b.symbol = spec.Symbol
	b.rootPath = spec.LocateRoot
	if b.rootPath != "" {
		b.rules = append(b.rules, "grep is rooted at "+b.rootPath)
	}
	b.listDir(chooseRoot(spec.LocateRoot))
	files := listFiles(b.root)
	candidates := make([]FileMeta, 0, len(files))
	for _, file := range files {
		if !strings.HasSuffix(file.Path, ".go") {
			continue
		}
		if excludedFromSearch(file.Path) {
			continue
		}
		if spec.LocateRoot != "" && !strings.HasPrefix(file.Path, spec.LocateRoot+"/") {
			continue
		}
		candidates = append(candidates, file)
	}
	capped := false
	if len(candidates) > 2500 {
		candidates = candidates[:2500]
		capped = true
	}
	if capped {
		b.rules = append(b.rules, "candidate cap reached (2500)")
	}
	symbol := []byte(spec.Symbol)
	type match struct {
		path  string
		count int
		first int64
	}
	matches := make([]match, 0, 16)
	for _, file := range candidates {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		content, err := os.ReadFile(filepath.Join(b.root, filepath.FromSlash(file.Path)))
		if err != nil {
			return err
		}
		found := match{path: file.Path}
		for start := 0; start < len(content); {
			index := bytes.Index(content[start:], symbol)
			if index < 0 {
				break
			}
			if found.count == 0 {
				found.first = int64(start + index)
			}
			found.count++
			start += index + len(symbol)
		}
		for offset := 0; offset < len(content); offset += int(traceChunk) {
			end := offset + int(traceChunk)
			if end > len(content) {
				end = len(content)
			}
			b.add(Op{Op: "readat", Path: file.Path, Offset: int64(offset), Length: int64(end - offset), Note: "grep"})
		}
		if found.count > 0 {
			matches = append(matches, found)
		}
	}
	b.matches = len(matches)
	slices.SortFunc(matches, func(a, b2 match) int {
		if a.count != b2.count {
			return b2.count - a.count
		}
		return strings.Compare(a.path, b2.path)
	})
	top := matches
	if len(top) > 8 {
		top = top[:8]
	}
	for _, found := range top {
		b.statFile(found.path)
		offset := found.first - 2048
		if offset < 0 {
			offset = 0
		}
		b.add(Op{Op: "readat", Path: found.path, Offset: offset, Length: 4096, Note: "snippet"})
	}
	return nil
}

// buildFix models an agent that opens three files, appends a no-op comment, and
// then runs the repository's build and test commands. The edit is a real write
// through whatever layer is under test.
func (b *traceBuilder) buildFix(ctx context.Context, spec RepoSpec) error {
	b.rules = []string{
		"pick the first three .go files in path order under the fix directory",
		"read each whole file in 64 KiB chunks, append a comment, read it back",
		"then run the repository build and test packages against the workspace",
	}
	b.rootPath = spec.FixDir
	b.listDir(spec.FixDir)
	files := listFiles(b.root)
	var chosen []FileMeta
	for _, file := range files {
		if !strings.HasPrefix(file.Path, spec.FixDir+"/") {
			continue
		}
		if !strings.HasSuffix(file.Path, ".go") || excludedFromSearch(file.Path) {
			continue
		}
		chosen = append(chosen, file)
		if len(chosen) == 3 {
			break
		}
	}
	if len(chosen) == 0 {
		return fmt.Errorf("no Go files under %s", spec.FixDir)
	}
	for _, file := range chosen {
		b.statFile(file.Path)
		b.readWholeFile(file.Path, file.Size, "open")
		payload := fmt.Sprintf("\n// wsvfs-bench fix %d: no-op edit that exercises the write path.\n", b.seed)
		b.add(Op{Op: "writeat", Path: file.Path, Offset: file.Size, Length: int64(len(payload)), Data: payload, Note: "edit"})
		readBack := int64(len(payload) + 32)
		if readBack > file.Size+int64(len(payload)) {
			readBack = file.Size + int64(len(payload))
		}
		offset := file.Size + int64(len(payload)) - readBack
		if offset < 0 {
			offset = 0
		}
		b.add(Op{Op: "readat", Path: file.Path, Offset: offset, Length: readBack, Note: "verify-edit"})
	}
	return ctx.Err()
}

// buildBulk models a batch analysis that walks a subtree, reads every file, and
// samples the rest of the tree.
func (b *traceBuilder) buildBulk(ctx context.Context, spec RepoSpec) error {
	b.rules = []string{
		"list every directory that directly holds a regular file under the bulk root",
		"read every regular file under the bulk root in 64 KiB chunks",
		"then read a 4 KiB sparse window from 200 files outside the bulk root",
	}
	b.rootPath = spec.BulkRoot
	root := chooseRoot(spec.BulkRoot)
	files := listFiles(b.root)
	dirs := map[string]struct{}{}
	inRoot := make([]FileMeta, 0, len(files))
	outside := make([]FileMeta, 0, len(files))
	for _, file := range files {
		dirs[path.Dir(file.Path)] = struct{}{}
		if spec.BulkRoot != "" && !strings.HasPrefix(file.Path, spec.BulkRoot+"/") {
			outside = append(outside, file)
			continue
		}
		inRoot = append(inRoot, file)
	}
	ordered := make([]string, 0, len(dirs))
	for dir := range dirs {
		if spec.BulkRoot != "" && !strings.HasPrefix(dir+"/", spec.BulkRoot+"/") && dir != spec.BulkRoot {
			continue
		}
		ordered = append(ordered, dir)
	}
	slices.Sort(ordered)
	b.listDir(root)
	for _, dir := range ordered {
		if dir == "." {
			continue
		}
		b.listDir(dir)
	}
	for _, file := range inRoot {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		b.statFile(file.Path)
		b.readWholeFile(file.Path, file.Size, "bulk")
	}
	if len(outside) > 0 {
		rng := newRand(b.seed + 7)
		perm := rng.Perm(len(outside))
		samples := 200
		if len(perm) < samples {
			samples = len(perm)
		}
		slices.SortFunc(outside, func(a, c FileMeta) int { return strings.Compare(a.Path, c.Path) })
		for i := 0; i < samples; i++ {
			file := outside[perm[i]]
			if file.Size <= 0 {
				continue
			}
			length := min64(file.Size, 4096)
			offset := int64(0)
			if file.Size > length {
				offset = rng.Int63n(file.Size - length)
			}
			b.add(Op{Op: "readat", Path: file.Path, Offset: offset, Length: length, Note: "sample"})
		}
	}
	return ctx.Err()
}

// finish writes the trace and its manifest.
func (b *traceBuilder) finish(outDir string) (TraceManifest, error) {
	tracePath := filepath.Join(outDir, b.class+".jsonl")
	file, err := os.Create(tracePath)
	if err != nil {
		return TraceManifest{}, err
	}
	writer := bufio.NewWriterSize(file, 128<<10)
	encoder := json.NewEncoder(writer)
	for _, op := range b.ops {
		if err := encoder.Encode(op); err != nil {
			file.Close()
			return TraceManifest{}, err
		}
	}
	if err := writer.Flush(); err != nil {
		file.Close()
		return TraceManifest{}, err
	}
	if err := file.Close(); err != nil {
		return TraceManifest{}, err
	}
	manifest := TraceManifest{
		Repo:         b.repo,
		Commit:       b.commit,
		Class:        b.class,
		Seed:         b.seed,
		Path:         tracePath,
		Ops:          len(b.ops),
		Files:        len(b.files),
		Bytes:        b.bytes,
		Writes:       b.writes,
		Rules:        b.rules,
		Symbol:       b.symbol,
		Root:         b.rootPath,
		Matches:      b.matches,
		ThinkTotalUs: b.tsUs,
	}
	if err := writeJSON(strings.TrimSuffix(tracePath, ".jsonl")+".json", manifest); err != nil {
		return TraceManifest{}, err
	}
	return manifest, nil
}

// readTrace parses a trace file.
func readTrace(path string) ([]Op, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var ops []Op
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 256<<10), 32<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		op := Op{}
		if err := json.Unmarshal(line, &op); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		ops = append(ops, op)
	}
	return ops, scanner.Err()
}

// excludedFromSearch filters generated and third-party trees out of the locate
// and fix candidate sets. The bulk trace deliberately keeps them.
func excludedFromSearch(rel string) bool {
	for _, prefix := range []string{"vendor/", "third_party/", "node_modules/", "site/public/", "site/resources/"} {
		if strings.HasPrefix(rel, prefix) || strings.Contains(rel, "/"+prefix) {
			return true
		}
	}
	return strings.Contains(rel, "/testdata/")
}

// chooseRoot maps an empty subtree to the filesystem root notation the traces
// use (the empty path is the root directory).
func chooseRoot(subtree string) string {
	if subtree == "" {
		return ""
	}
	return subtree
}

// min64 returns the smaller value.
func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
