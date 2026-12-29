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

package vfs

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// FileChange is one file-level difference between two snapshots. Directories
// are never reported: a directory added or removed expands to the files below
// it, matching how a workspace change-tracking layer lists artifacts.
type FileChange struct {
	Path   string `json:"path"`
	Status string `json:"status"` // A (added), M (modified), D (deleted)
}

// DiffFiles compares two snapshots and returns only the files that differ
// (added, modified, deleted). It shares Diff's tree pruning: unchanged
// directories stop the walk at one digest comparison.
func DiffFiles(ctx context.Context, snapshots store.SnapshotStore, objects *store.Cache, base, next format.Digest) ([]FileChange, error) {
	changes := []FileChange{}
	if base == next {
		return changes, nil
	}
	baseSnapshot, err := snapshots.LoadSnapshot(ctx, base)
	if err != nil {
		return nil, fmt.Errorf("load base snapshot: %w", err)
	}
	nextSnapshot, err := snapshots.LoadSnapshot(ctx, next)
	if err != nil {
		return nil, fmt.Errorf("load next snapshot: %w", err)
	}
	if baseSnapshot.ChunkSize != nextSnapshot.ChunkSize || baseSnapshot.SmallFileMax != nextSnapshot.SmallFileMax {
		return nil, fmt.Errorf("%w: snapshots were written with different chunk layouts", ErrUnsupported)
	}
	packs := append(append([]format.Digest{}, baseSnapshot.Packs...), nextSnapshot.Packs...)
	if err := objects.AddPacks(ctx, packs); err != nil {
		return nil, fmt.Errorf("load snapshot packs: %w", err)
	}
	if err := diffFileTrees(ctx, objects, baseSnapshot.Root, nextSnapshot.Root, "", &changes); err != nil {
		return nil, err
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

// diffFileTrees walks two trees like diffTrees but records file-level changes
// only. A type change between a directory and a file expands the directory so
// every file below it is reported on the side it belongs to.
func diffFileTrees(ctx context.Context, objects *store.Cache, base, next format.Digest, prefix string, out *[]FileChange) error {
	if base == next {
		return nil
	}
	baseTree, err := loadTreeObject(ctx, objects, base)
	if err != nil {
		return err
	}
	nextTree, err := loadTreeObject(ctx, objects, next)
	if err != nil {
		return err
	}
	index := func(tree *format.Tree) map[string]format.Entry {
		entries := make(map[string]format.Entry, len(tree.Entries))
		for _, entry := range tree.Entries {
			entries[entry.Name] = entry
		}
		return entries
	}
	baseEntries := index(baseTree)
	nextEntries := index(nextTree)
	names := make([]string, 0, len(baseEntries)+len(nextEntries))
	seen := make(map[string]struct{}, len(baseEntries)+len(nextEntries))
	for name := range baseEntries {
		names = append(names, name)
		seen[name] = struct{}{}
	}
	for name := range nextEntries {
		if _, ok := seen[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	for _, name := range names {
		rel := joinPath(prefix, name)
		before, hadBefore := baseEntries[name]
		after, hasAfter := nextEntries[name]
		switch {
		case hadBefore && !hasAfter:
			if err := collectFiles(ctx, objects, before, rel, "D", out); err != nil {
				return err
			}
		case !hadBefore && hasAfter:
			if err := collectFiles(ctx, objects, after, rel, "A", out); err != nil {
				return err
			}
		case before.Type != after.Type:
			if err := collectFiles(ctx, objects, before, rel, "D", out); err != nil {
				return err
			}
			if err := collectFiles(ctx, objects, after, rel, "A", out); err != nil {
				return err
			}
		default:
			switch before.Type {
			case format.TypeDir:
				if err := diffFileTrees(ctx, objects, before.Digest, after.Digest, rel, out); err != nil {
					return err
				}
			case format.TypeFile:
				if before.Digest != after.Digest {
					*out = append(*out, FileChange{Path: rel, Status: "M"})
				}
			case format.TypeSymlink:
				if before.Target != after.Target {
					*out = append(*out, FileChange{Path: rel, Status: "M"})
				}
			}
		}
	}
	return nil
}

// collectFiles appends a file entry, or every file below a directory entry,
// with the given status.
func collectFiles(ctx context.Context, objects *store.Cache, entry format.Entry, rel, status string, out *[]FileChange) error {
	if entry.Type != format.TypeDir {
		*out = append(*out, FileChange{Path: rel, Status: status})
		return nil
	}
	tree, err := loadTreeObject(ctx, objects, entry.Digest)
	if err != nil {
		return err
	}
	for _, child := range tree.Entries {
		if err := collectFiles(ctx, objects, child, joinPath(rel, child.Name), status, out); err != nil {
			return err
		}
	}
	return nil
}

// DiffResult lists how one snapshot differs from another.
type DiffResult struct {
	Added         []string `json:"added"`
	Removed       []string `json:"removed"`
	Modified      []string `json:"modified"`
	TypeChanged   []string `json:"typeChanged"`
	AddedBytes    int64    `json:"addedBytes"`
	RemovedBytes  int64    `json:"removedBytes"`
	ModifiedBytes int64    `json:"modifiedBytes"`
}

// Diff compares two snapshots.
//
// Two directories with the same digest have identical subtrees, so the walk
// prunes there and never reads a chunk: a diff costs one object read per
// directory that differs, no matter how much file content changed.
func Diff(ctx context.Context, snapshots store.SnapshotStore, objects *store.Cache, base, next format.Digest) (DiffResult, error) {
	result := DiffResult{}
	baseSnapshot, err := snapshots.LoadSnapshot(ctx, base)
	if err != nil {
		return result, fmt.Errorf("load base snapshot: %w", err)
	}
	nextSnapshot, err := snapshots.LoadSnapshot(ctx, next)
	if err != nil {
		return result, fmt.Errorf("load next snapshot: %w", err)
	}
	if baseSnapshot.ChunkSize != nextSnapshot.ChunkSize || baseSnapshot.SmallFileMax != nextSnapshot.SmallFileMax {
		return result, fmt.Errorf("%w: snapshots were written with different chunk layouts", ErrUnsupported)
	}
	packs := append(append([]format.Digest{}, baseSnapshot.Packs...), nextSnapshot.Packs...)
	if err := objects.AddPacks(ctx, packs); err != nil {
		return result, fmt.Errorf("load snapshot packs: %w", err)
	}
	if err := diffTrees(ctx, objects, baseSnapshot.Root, nextSnapshot.Root, "", &result); err != nil {
		return result, err
	}
	slices.Sort(result.Added)
	slices.Sort(result.Removed)
	slices.Sort(result.Modified)
	slices.Sort(result.TypeChanged)
	return result, nil
}

// diffTrees compares two tree objects and recurses where both sides have a
// directory.
func diffTrees(ctx context.Context, objects *store.Cache, base, next format.Digest, prefix string, out *DiffResult) error {
	if base == next {
		return nil
	}
	baseTree, err := loadTreeObject(ctx, objects, base)
	if err != nil {
		return err
	}
	nextTree, err := loadTreeObject(ctx, objects, next)
	if err != nil {
		return err
	}
	index := func(tree *format.Tree) map[string]format.Entry {
		out := make(map[string]format.Entry, len(tree.Entries))
		for _, entry := range tree.Entries {
			out[entry.Name] = entry
		}
		return out
	}
	baseEntries := index(baseTree)
	nextEntries := index(nextTree)
	names := make([]string, 0, len(baseEntries)+len(nextEntries))
	seen := make(map[string]struct{}, len(baseEntries)+len(nextEntries))
	for name := range baseEntries {
		names = append(names, name)
		seen[name] = struct{}{}
	}
	for name := range nextEntries {
		if _, ok := seen[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	for _, name := range names {
		rel := joinPath(prefix, name)
		before, hadBefore := baseEntries[name]
		after, hasAfter := nextEntries[name]
		switch {
		case hadBefore && !hasAfter:
			if err := collect(ctx, objects, before, rel, out, false); err != nil {
				return err
			}
		case !hadBefore && hasAfter:
			if err := collect(ctx, objects, after, rel, out, true); err != nil {
				return err
			}
		case before.Type != after.Type:
			out.TypeChanged = append(out.TypeChanged, rel)
			if err := collect(ctx, objects, before, rel, out, false); err != nil {
				return err
			}
			if err := collect(ctx, objects, after, rel, out, true); err != nil {
				return err
			}
		default:
			switch before.Type {
			case format.TypeDir:
				if err := diffTrees(ctx, objects, before.Digest, after.Digest, rel, out); err != nil {
					return err
				}
			case format.TypeFile:
				if before.Digest != after.Digest {
					out.Modified = append(out.Modified, rel)
					if before.Size > after.Size {
						out.ModifiedBytes += before.Size
					} else {
						out.ModifiedBytes += after.Size
					}
				}
			case format.TypeSymlink:
				if before.Target != after.Target {
					out.Modified = append(out.Modified, rel)
				}
			}
		}
	}
	return nil
}

// collect lists every path of a subtree that exists on one side only.
func collect(ctx context.Context, objects *store.Cache, entry format.Entry, rel string, out *DiffResult, added bool) error {
	list := &out.Added
	if !added {
		list = &out.Removed
	}
	*list = append(*list, rel)
	switch entry.Type {
	case format.TypeDir:
		tree, err := loadTreeObject(ctx, objects, entry.Digest)
		if err != nil {
			return err
		}
		for _, child := range tree.Entries {
			if err := collect(ctx, objects, child, joinPath(rel, child.Name), out, added); err != nil {
				return err
			}
		}
	case format.TypeFile:
		if added {
			out.AddedBytes += entry.Size
		} else {
			out.RemovedBytes += entry.Size
		}
	}
	return nil
}

// loadTreeObject reads and validates one tree object.
func loadTreeObject(ctx context.Context, objects *store.Cache, digest format.Digest) (*format.Tree, error) {
	data, _, err := objects.Get(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("%w: tree %s: %w", ErrCorruptManifest, digest, err)
	}
	tree, err := format.DecodeTree(data)
	if err != nil {
		return nil, fmt.Errorf("%w: tree %s: %w", ErrCorruptManifest, digest, err)
	}
	return tree, nil
}
