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
	"os"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

// RestoreOptions describes one materialization of a snapshot onto a real
// directory.
type RestoreOptions struct {
	// Target receives the tree. It is created when missing. Existing files are
	// replaced, and files that are not in the snapshot are left alone.
	Target string
}

// RestoreResult reports what a restore wrote.
type RestoreResult struct {
	Files    int
	Dirs     int
	Symlinks int
	Bytes    int64
	Duration time.Duration
}

// Restore materializes a snapshot into a directory. It is the full-recovery
// baseline the benchmark compares on-demand loading against.
//
// All writes go through os.Root, which refuses to follow a symlink out of the
// target directory, so a snapshot containing a hostile link cannot write
// outside it. Symlinks are created as links and never followed.
func Restore(ctx context.Context, snapshots store.SnapshotStore, objects *store.Cache, id format.Digest, opts RestoreOptions) (RestoreResult, error) {
	start := time.Now()
	result := RestoreResult{}
	if opts.Target == "" {
		return result, fmt.Errorf("restore target is required")
	}
	snapshot, err := snapshots.LoadSnapshot(ctx, id)
	if err != nil {
		return result, fmt.Errorf("load snapshot: %w", err)
	}
	if err := objects.AddPacks(ctx, snapshot.Packs); err != nil {
		return result, fmt.Errorf("load snapshot packs: %w", err)
	}
	if err := os.MkdirAll(opts.Target, 0o755); err != nil {
		return result, fmt.Errorf("create restore target: %w", err)
	}
	root, err := os.OpenRoot(opts.Target)
	if err != nil {
		return result, fmt.Errorf("open restore target: %w", err)
	}
	defer root.Close()
	if err := restoreTree(ctx, root, objects, snapshot.Layout(), snapshot.Root, "", &result); err != nil {
		return result, err
	}
	if err := root.Chmod(".", 0o755); err != nil {
		return result, fmt.Errorf("chmod restore target: %w", err)
	}
	result.Duration = time.Since(start)
	return result, nil
}

// restoreTree writes one directory and everything below it.
func restoreTree(ctx context.Context, root *os.Root, objects *store.Cache, layout format.Layout, digest format.Digest, rel string, result *RestoreResult) error {
	tree, err := loadTreeObject(ctx, objects, digest)
	if err != nil {
		return err
	}
	if err := checkCaseCollisions(tree, rel); err != nil {
		return err
	}
	result.Dirs++
	for _, entry := range tree.Entries {
		childRel := joinPath(rel, entry.Name)
		mtime := time.Unix(0, entry.ModTimeNs)
		switch entry.Type {
		case format.TypeDir:
			if err := root.MkdirAll(childRel, modePerm(entry.Mode)); err != nil {
				return fmt.Errorf("create directory %s: %w", childRel, err)
			}
			if err := restoreTree(ctx, root, objects, layout, entry.Digest, childRel, result); err != nil {
				return err
			}
			// Set the directory time after its children, or writing them would
			// move it again.
			if err := root.Chtimes(childRel, mtime, mtime); err != nil {
				return fmt.Errorf("set times on %s: %w", childRel, err)
			}
		case format.TypeFile:
			written, err := restoreFile(ctx, root, objects, layout, entry, childRel)
			if err != nil {
				return err
			}
			result.Files++
			result.Bytes += written
		case format.TypeSymlink:
			if err := root.Remove(childRel); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("replace %s: %w", childRel, err)
			}
			if err := root.Symlink(entry.Target, childRel); err != nil {
				return fmt.Errorf("create symlink %s: %w", childRel, err)
			}
			result.Symlinks++
		default:
			return fmt.Errorf("%w: entry %s has type %q", ErrCorruptManifest, childRel, entry.Type)
		}
	}
	return nil
}

// restoreFile writes one file's chunks.
func restoreFile(ctx context.Context, root *os.Root, objects *store.Cache, layout format.Layout, entry format.Entry, rel string) (int64, error) {
	if dir := filepath.Dir(filepath.FromSlash(rel)); dir != "." {
		if err := root.MkdirAll(filepath.ToSlash(dir), 0o755); err != nil {
			return 0, fmt.Errorf("create parent of %s: %w", rel, err)
		}
	}
	data, _, err := objects.Get(ctx, entry.Digest)
	if err != nil {
		return 0, fmt.Errorf("%w: file object %s: %w", ErrCorruptManifest, entry.Digest, err)
	}
	object, err := format.DecodeFileObject(data, layout)
	if err != nil {
		return 0, fmt.Errorf("%w: file object %s: %w", ErrCorruptManifest, entry.Digest, err)
	}
	if object.Size != entry.Size {
		return 0, fmt.Errorf("%w: %s is %d bytes in its file object and %d in its directory entry", ErrCorruptManifest, rel, object.Size, entry.Size)
	}
	file, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, modePerm(entry.Mode))
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", rel, err)
	}
	var offset int64
	for _, chunk := range object.Chunks {
		content, _, err := objects.Get(ctx, chunk.Digest)
		if err != nil {
			file.Close()
			return 0, mapChunkError(chunk.Digest, err)
		}
		if int64(len(content)) != chunk.Size {
			file.Close()
			return 0, fmt.Errorf("%w: chunk %s is %d bytes, the chunk list says %d", ErrChunkCorrupt, chunk.Digest, len(content), chunk.Size)
		}
		if _, err := file.WriteAt(content, offset); err != nil {
			file.Close()
			return 0, fmt.Errorf("write %s: %w", rel, err)
		}
		offset += chunk.Size
	}
	if err := file.Close(); err != nil {
		return 0, fmt.Errorf("close %s: %w", rel, err)
	}
	// The mode passed to OpenFile is filtered by the umask and ignored for a
	// file that already existed, so set it explicitly.
	if err := root.Chmod(rel, modePerm(entry.Mode)); err != nil {
		return 0, fmt.Errorf("chmod %s: %w", rel, err)
	}
	mtime := time.Unix(0, entry.ModTimeNs)
	if err := root.Chtimes(rel, mtime, mtime); err != nil {
		return 0, fmt.Errorf("set times on %s: %w", rel, err)
	}
	return offset, nil
}

// checkCaseCollisions refuses a directory that would merge on a
// case-insensitive volume, which is the default on macOS. Silently writing two
// files to one name is a data loss bug; an explicit error lets the caller decide.
func checkCaseCollisions(tree *format.Tree, rel string) error {
	if len(tree.Entries) < 2 {
		return nil
	}
	seen := make(map[string]string, len(tree.Entries))
	for _, entry := range tree.Entries {
		key := strings.ToLower(entry.Name)
		if previous, ok := seen[key]; ok {
			return fmt.Errorf("%w: %q and %q in %s", ErrCaseCollision, previous, entry.Name, displayPath(rel))
		}
		seen[key] = entry.Name
	}
	return nil
}

// displayPath renders a directory for an error message.
func displayPath(rel string) string {
	if rel == "" {
		return "the workspace root"
	}
	return rel
}
