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
	"runtime"
	"sync"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// lookupGroup is the set of paths in one directory that a batch has to resolve.
type lookupGroup struct {
	dir   string
	names []string
	slots []int
}

// LookupBatch reports size, digest, and existence for many paths at once.
//
// Resolving a path decodes every directory on it that the tree has not loaded
// yet, and a plan asks about hundreds of hot files at session start. Grouping
// the paths by parent directory turns that into one resolve and one decode per
// directory instead of one per file, and the groups run concurrently so a
// hundred uncached tree objects are not decoded one after another.
func (f *FS) LookupBatch(paths []string) ([]int64, []string, []bool, error) {
	sizes := make([]int64, len(paths))
	hashes := make([]string, len(paths))
	ok := make([]bool, len(paths))

	// The order of the groups is kept so the work is deterministic even though
	// the results are independent.
	groups := make(map[string]*lookupGroup, len(paths))
	order := make([]*lookupGroup, 0, len(paths))
	for i, path := range paths {
		rel, err := Normalize(path)
		if err != nil {
			continue
		}
		dir := parentPath(rel)
		group, exists := groups[dir]
		if !exists {
			group = &lookupGroup{dir: dir}
			groups[dir] = group
			order = append(order, group)
		}
		group.names = append(group.names, basePath(rel))
		group.slots = append(group.slots, i)
	}

	workers := max(min(runtime.GOMAXPROCS(0), 8), 1)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, group := range order {
		wg.Add(1)
		sem <- struct{}{}
		go func(group *lookupGroup) {
			defer wg.Done()
			defer func() { <-sem }()
			f.lookupGroup(context.Background(), group, sizes, hashes, ok)
		}(group)
	}
	wg.Wait()
	return sizes, hashes, ok, nil
}

// lookupGroup resolves one directory and reports the requested children in it.
// A missing directory, a name that is not there, and a name that is not a file
// all leave their slots unset, which is what a per-path Lookup reports too.
func (f *FS) lookupGroup(ctx context.Context, group *lookupGroup, sizes []int64, hashes []string, ok []bool) {
	dir, err := f.resolve(ctx, group.dir)
	if err != nil || dir.kind != KindDir {
		return
	}
	// resolve loads the directories it walks through, not the one it ends on, so
	// the target directory still has to be decoded before its children exist.
	if err := f.loadDir(ctx, dir); err != nil {
		return
	}
	// One lock for the whole directory: every name is looked up in the same map,
	// so taking the read lock per name would cost more than the lookups.
	children := make([]*node, len(group.names))
	f.mu.RLock()
	for i, name := range group.names {
		child, exists := dir.children[name]
		if !exists || child.removed {
			continue
		}
		children[i] = child
	}
	f.mu.RUnlock()
	for i, child := range children {
		if child == nil {
			continue
		}
		if child.kind == KindSymlink {
			// resolve follows a link in the last component, so the batch reports
			// the target rather than the link entry.
			target, err := f.resolve(ctx, joinPath(group.dir, group.names[i]))
			if err != nil {
				continue
			}
			child = target
		}
		if child.kind != KindFile {
			continue
		}
		child.mu.Lock()
		if child.spooled {
			// An overlay-only file has no stable digest until a snapshot is
			// written; an empty digest means "unknown" to the caller.
			sizes[group.slots[i]], hashes[group.slots[i]], ok[group.slots[i]] = child.size, "", true
		} else {
			sizes[group.slots[i]], hashes[group.slots[i]], ok[group.slots[i]] = child.size, child.digest.String(), true
		}
		child.mu.Unlock()
	}
}

// SetRetentionBatch applies one retention grade to many paths and updates the
// cache's protected set once.
//
// The per-path call copies the whole protected set and hands it to the cache,
// so pinning N files costs O(N²) and dominates Start at a few hundred hot
// files. One batch collects every chunk first, updates the set under one lock,
// and calls Retain once. Per-path errors are returned in order; a failed path
// does not stop the others.
func (f *FS) SetRetentionBatch(ctx context.Context, paths []string, grade uint8) []error {
	errs := make([]error, len(paths))
	chunks := make([][]format.Chunk, len(paths))

	// Resolving a path and reading its file object is independent per path, and
	// at a few hundred hot files that metadata read dominates Start. Bound the
	// parallelism so the batch stays behind foreground reads and does not open
	// one goroutine per file.
	workers := max(min(runtime.GOMAXPROCS(0), 8), 1)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, p := range paths {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, p string) {
			defer wg.Done()
			defer func() { <-sem }()
			rel, err := Normalize(p)
			if err != nil {
				errs[i] = err
				return
			}
			n, err := f.resolve(ctx, rel)
			if err != nil {
				errs[i] = err
				return
			}
			if n.kind != KindFile {
				errs[i] = fmt.Errorf("%w: %s is a %s", ErrNotFile, rel, kindName(n.kind))
				return
			}
			fileChunks, _, err := f.fileChunks(ctx, n)
			if err != nil {
				errs[i] = err
				return
			}
			chunks[i] = fileChunks
		}(i, p)
	}
	wg.Wait()

	f.retainedMu.Lock()
	defer f.retainedMu.Unlock()
	for i := range paths {
		if errs[i] != nil {
			continue
		}
		for _, chunk := range chunks[i] {
			if grade == 0 {
				delete(f.retained, chunk.Digest)
				continue
			}
			f.retained[chunk.Digest] = struct{}{}
		}
	}
	protected := make(map[format.Digest]struct{}, len(f.retained))
	for digest := range f.retained {
		protected[digest] = struct{}{}
	}
	f.objects.Retain(protected)
	return errs
}

// ReadDirBatch lists many directories with bounded parallelism. Cold start
// needs two levels of metadata before the first read; running those listings
// one after another is what made Start dominate the cold session.
func (f *FS) ReadDirBatch(ctx context.Context, dirs []string) ([][]DirEntry, []error) {
	out := make([][]DirEntry, len(dirs))
	errs := make([]error, len(dirs))
	workers := max(min(runtime.GOMAXPROCS(0), 8), 1)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, dir string) {
			defer wg.Done()
			defer func() { <-sem }()
			out[i], errs[i] = f.ReadDir(ctx, dir)
		}(i, dir)
	}
	wg.Wait()
	return out, errs
}
