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

// LookupBatch reports size, digest, and existence for many paths at once.
//
// The per-path Lookup walks from the root on every call. Here one memo table
// keeps the directory node reached for each shared prefix, so 512 hot paths
// below a few dozen directories do not repeat that walk or its locks.
func (f *FS) LookupBatch(paths []string) ([]int64, []string, []bool, error) {
	sizes := make([]int64, len(paths))
	hashes := make([]string, len(paths))
	ok := make([]bool, len(paths))
	memo := map[string]*node{"": f.root}
	for i, path := range paths {
		rel, err := Normalize(path)
		if err != nil {
			continue
		}
		n, err := f.resolveMemo(context.Background(), rel, memo)
		if err != nil || n.kind != KindFile {
			continue
		}
		n.mu.Lock()
		if n.spooled {
			// An overlay-only file has no stable digest until a snapshot is
			// written; an empty digest means "unknown" to the caller.
			sizes[i], hashes[i], ok[i] = n.size, "", true
		} else {
			sizes[i], hashes[i], ok[i] = n.size, n.digest.String(), true
		}
		n.mu.Unlock()
	}
	return sizes, hashes, ok, nil
}

// resolveMemo is resolve with a memo of directory nodes keyed by relative path.
// It falls back to resolve when it meets a symlink, because a link restarts the
// walk from the root and would invalidate the memo.
func (f *FS) resolveMemo(ctx context.Context, p string, memo map[string]*node) (*node, error) {
	segments := splitPath(p)
	current := f.root
	key := ""
	for _, segment := range segments {
		if cached, ok := memo[key]; ok {
			current = cached
		}
		if current.kind != KindDir {
			return nil, fmt.Errorf("%w: %s is a %s", ErrNotDir, key, kindName(current.kind))
		}
		if err := f.loadDir(ctx, current); err != nil {
			return nil, err
		}
		f.mu.RLock()
		child, ok := current.children[segment]
		if ok && child.removed {
			ok = false
		}
		f.mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, joinPath(key, segment))
		}
		if child.kind == KindSymlink {
			return f.resolve(ctx, p)
		}
		current = child
		key = joinPath(key, segment)
		if current.kind == KindDir {
			memo[key] = current
		}
	}
	return current, nil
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
