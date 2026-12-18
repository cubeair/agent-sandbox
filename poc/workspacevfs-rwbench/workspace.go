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
	"context"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// prepareWorkspace materializes one repository at its pinned commit. The tar
// stream from git archive carries the commit's timestamps, so the tree is
// identical on every run and no .git directory ends up in the workspace.
func prepareWorkspace(ctx context.Context, spec RepoSpec, dataDir string) (WorkspaceInfo, error) {
	info := WorkspaceInfo{Name: spec.Name, Kind: spec.Kind, URL: spec.URL, Ref: spec.Ref, Commit: spec.Commit}
	dir := filepath.Join(dataDir, "workspaces", spec.Name)
	info.Dir = dir
	manifestPath := filepath.Join(dataDir, "workspaces", spec.Name+".json")

	if existing, err := readWorkspaceInfo(manifestPath); err == nil {
		if spec.Commit == "" || existing.Commit == spec.Commit {
			if _, err := os.Stat(dir); err == nil {
				return existing, nil
			}
		}
	}

	source, commit, err := resolveSource(ctx, spec, dataDir)
	if err != nil {
		return info, err
	}
	info.Commit = commit
	if err := os.RemoveAll(dir); err != nil {
		return info, fmt.Errorf("clear workspace %s: %w", dir, err)
	}
	if err := mkdirAll(dir); err != nil {
		return info, err
	}
	fmt.Fprintf(os.Stderr, "prepare: extracting %s@%s into %s\n", spec.Name, commit, dir)
	if err := extractArchive(ctx, source, commit, dir); err != nil {
		return info, err
	}
	counts, err := countTree(dir)
	if err != nil {
		return info, err
	}
	info.Files, info.Dirs, info.Symlinks, info.Bytes = counts.files, counts.dirs, counts.symlinks, counts.bytes
	if err := writeJSON(manifestPath, info); err != nil {
		return info, err
	}
	return info, nil
}

// resolveSource returns a git directory that contains the pinned commit and the
// commit hash to extract.
func resolveSource(ctx context.Context, spec RepoSpec, dataDir string) (string, string, error) {
	if spec.LocalGit != "" {
		// The harness can be built outside the repository (a synthetic module
		// with only the PoC packages), so a local checkout may have no .git.
		if _, err := os.Stat(filepath.Join(spec.LocalGit, ".git")); err == nil {
			commit := spec.Commit
			if commit == "" {
				out, _, _, err := runCommand(spec.LocalGit, time.Minute, nil, "git", "rev-parse", "HEAD")
				if err != nil {
					return "", "", fmt.Errorf("resolve local commit: %w", err)
				}
				commit = string(trimSpace(out))
			}
			if commit != "" {
				return spec.LocalGit, commit, nil
			}
		}
	}
	if spec.URL == "" || spec.Ref == "" {
		return "", "", fmt.Errorf("repository %s needs a URL and a ref", spec.Name)
	}
	cache := filepath.Join(dataDir, "cache", spec.Name)
	if _, err := os.Stat(filepath.Join(cache, "HEAD")); err != nil {
		if err := mkdirAll(filepath.Dir(cache)); err != nil {
			return "", "", err
		}
		fmt.Fprintf(os.Stderr, "prepare: cloning %s at %s\n", spec.URL, spec.Ref)
		out, code, _, err := runCommand("", 60*time.Minute, nil, "git", "clone", "--depth", "1", "--branch", spec.Ref, spec.URL, cache)
		if err != nil {
			return "", "", fmt.Errorf("clone %s: %w", spec.URL, err)
		}
		if code != 0 {
			return "", "", fmt.Errorf("clone %s failed: %s", spec.URL, tail(out, 800))
		}
	}
	if spec.Commit != "" {
		// A shallow clone of a branch or tag only carries that tip. Fetch the
		// pinned commit explicitly when the clone does not already have it.
		if _, code, _, _ := runCommand(cache, 10*time.Minute, nil, "git", "cat-file", "-e", spec.Commit+"^{commit}"); code != 0 {
			fmt.Fprintf(os.Stderr, "prepare: fetching %s at %s\n", spec.Name, spec.Commit)
			out, code, _, err := runCommand(cache, 60*time.Minute, nil, "git", "fetch", "--depth", "1", "origin", spec.Commit)
			if err != nil || code != 0 {
				return "", "", fmt.Errorf("fetch %s %s: %v %s", spec.Name, spec.Commit, err, tail(out, 600))
			}
		}
		return cache, spec.Commit, nil
	}
	out, code, _, err := runCommand(cache, 30*time.Minute, nil, "git", "rev-parse", "HEAD")
	if err != nil || code != 0 {
		return "", "", fmt.Errorf("resolve %s HEAD: %v %s", spec.Name, err, tail(out, 400))
	}
	return cache, string(trimSpace(out)), nil
}

// extractArchive writes the commit's tree into dir through tar.
func extractArchive(ctx context.Context, gitDir, commit, dir string) error {
	archive := exec.CommandContext(ctx, "git", "-C", gitDir, "archive", "--format=tar", commit)
	untar := exec.CommandContext(ctx, "tar", "-x", "-C", dir)
	pipe, err := archive.StdoutPipe()
	if err != nil {
		return err
	}
	var archiveErr bytes.Buffer
	archive.Stderr = &archiveErr
	untar.Stdin = pipe
	var untarErr, gitErr error
	if err := untar.Start(); err != nil {
		return err
	}
	if err := archive.Run(); err != nil {
		gitErr = fmt.Errorf("git -C %s archive %s: %w: %s", gitDir, commit, err, strings.TrimSpace(archiveErr.String()))
	}
	if err := untar.Wait(); err != nil {
		untarErr = err
	}
	if gitErr != nil {
		return gitErr
	}
	if untarErr != nil {
		return fmt.Errorf("untar: %w", untarErr)
	}
	return nil
}

type treeCounts struct {
	files, dirs, symlinks, bytes int64
}

// countTree measures a prepared workspace.
func countTree(root string) (treeCounts, error) {
	var counts treeCounts
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			counts.dirs++
		case info.Mode()&os.ModeSymlink != 0:
			counts.symlinks++
		default:
			counts.files++
			counts.bytes += info.Size()
		}
		return nil
	})
	return counts, err
}

// buildSnapshot writes a fresh snapshot of the workspace and reports what it
// cost. Every repetition builds into its own store, so the reported build time
// is a cold build rather than an incremental one.
func buildSnapshot(ctx context.Context, spec RepoSpec, ws WorkspaceInfo, dataDir string, rep int) (SnapshotInfo, error) {
	storeDir := filepath.Join(dataDir, "stores", fmt.Sprintf("%s-r%d", spec.Name, rep))
	if err := os.RemoveAll(storeDir); err != nil {
		return SnapshotInfo{}, err
	}
	if err := mkdirAll(storeDir); err != nil {
		return SnapshotInfo{}, err
	}
	local, err := store.OpenLocal(storeDir)
	if err != nil {
		return SnapshotInfo{}, err
	}
	fmt.Fprintf(os.Stderr, "snapshot: building %s rep %d\n", spec.Name, rep)
	build, err := vfs.Build(ctx, local, local, ws.Dir, vfs.BuildOptions{
		Layout:      format.DefaultLayout(),
		IgnoreMTime: false,
		Source:      ws.Dir,
		ToolVersion: "wsvfs-rwbench",
	})
	if err != nil {
		return SnapshotInfo{}, err
	}
	return SnapshotInfo{
		Repo:       spec.Name,
		Commit:     ws.Commit,
		SnapshotID: string(build.ID),
		StoreDir:   storeDir,
		Objects:    int64(build.NewObjects),
		NewBytes:   build.NewBytes,
		BuildMs:    build.Duration.Milliseconds(),
		Files:      ws.Files,
		Bytes:      ws.Bytes,
		Rep:        rep,
	}, nil
}

// verifyWorkspaceContent checks that the snapshot serves a file byte for byte.
// It runs once per prepared workspace and fails the run when the virtual tree
// is not a faithful copy.
func verifyWorkspaceContent(ctx context.Context, ws WorkspaceInfo, snap SnapshotInfo, cacheBytes int64) error {
	local, err := store.OpenLocal(snap.StoreDir)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: 64 << 20})
	if err != nil {
		return err
	}
	defer cache.Close()
	volume, err := vfs.Open(ctx, vfs.Options{Snapshots: local, Objects: cache, ID: format.Digest(snap.SnapshotID), ReadOnly: true})
	if err != nil {
		return err
	}
	defer volume.Close()
	checked := 0
	for _, path := range samplePaths(ws.Dir, 40, defaultSeed) {
		source, err := os.ReadFile(filepath.Join(ws.Dir, filepath.FromSlash(path)))
		if err != nil {
			return err
		}
		handle, err := volume.Open(ctx, path, os.O_RDONLY, 0)
		if err != nil {
			return fmt.Errorf("open %s through the snapshot: %w", path, err)
		}
		got := make([]byte, len(source))
		n, err := handle.ReadAt(got, 0)
		handle.Close()
		if err != nil && n != len(source) {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if string(got[:n]) != string(source) {
			return fmt.Errorf("snapshot content of %s differs from the source", path)
		}
		checked++
	}
	fmt.Fprintf(os.Stderr, "verify: %s served %d sampled files correctly\n", ws.Name, checked)
	return nil
}

// samplePaths picks a deterministic spread of regular files.
func samplePaths(root string, count int, seed int64) []string {
	files := listFiles(root)
	if len(files) <= count {
		out := make([]string, 0, len(files))
		for _, file := range files {
			out = append(out, file.Path)
		}
		return out
	}
	rng := newRand(seed)
	perm := rng.Perm(len(files))
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, files[perm[i]].Path)
	}
	return out
}

// listFiles returns the regular files below root in path order.
func listFiles(root string) []FileMeta {
	var files []FileMeta
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		files = append(files, FileMeta{Path: relSlash(root, path), Size: info.Size(), Mode: info.Mode()})
		return nil
	})
	sortFiles(files)
	return files
}

// FileMeta is one regular file of a workspace.
type FileMeta struct {
	Path string
	Size int64
	Mode os.FileMode
}

// readWorkspaceInfo loads a workspace manifest.
func readWorkspaceInfo(path string) (WorkspaceInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	info := WorkspaceInfo{}
	if err := json.Unmarshal(data, &info); err != nil {
		return WorkspaceInfo{}, err
	}
	return info, nil
}

// writeJSON writes one indented JSON document atomically.
func writeJSON(path string, value any) error {
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// writeFileAtomic writes bytes to path.
func writeFileAtomic(path string, data []byte) error {
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// trimSpace trims ASCII whitespace without importing strings twice.
func trimSpace(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r' || s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	for len(s) > 0 && (s[0] == '\n' || s[0] == '\r' || s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	return s
}
