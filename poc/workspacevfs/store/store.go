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

// Package store keeps content-addressed objects and serves them through a
// bounded two-level cache.
//
// The source is the only thing this package knows about where bytes come from:
// a local directory today, a shard adapter or a remote object store later. The
// cache in front of it is what makes file-level on-demand loading usable: a
// chunk that was fetched once is served from memory or from a persistent local
// directory, and a fetch that several readers want at the same time happens
// once.
//
// Object contents are immutable and verified by digest, so a cached copy can
// never be stale: if the bytes do not hash to the requested digest, they are
// discarded rather than returned.
package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// Errors callers match with errors.Is. Everything a source returns should wrap
// one of them so the cache can decide whether to retry, discard, or give up.
var (
	// ErrNotFound means the source does not have the object. It is retryable:
	// a store that is still uploading may serve it on the next attempt.
	ErrNotFound = errors.New("object not found")

	// ErrCorruptObject means the bytes read do not hash to the digest they were
	// requested under. Cached copies of that object are discarded.
	ErrCorruptObject = errors.New("corrupt object")

	// ErrNoSpace means a quota or the filesystem refused the write. The cache
	// keeps what it already has.
	ErrNoSpace = errors.New("no space left")
)

// Source serves objects by digest.
type Source interface {
	// Get returns the bytes of the object addressed by d. A source must wrap
	// ErrNotFound when it does not have the object and ErrCorruptObject when
	// what it read does not hash to d; the cache relies on both.
	Get(ctx context.Context, d format.Digest) ([]byte, error)
}

// Store is a source the caller can also write to.
type Store interface {
	Source

	// Put stores data under d. It verifies that data hashes to d, so a bug in
	// the caller cannot plant an object under the wrong address. created is
	// false when the object was already present.
	Put(ctx context.Context, d format.Digest, data []byte) (created bool, err error)

	// Has reports whether the object is present.
	Has(ctx context.Context, d format.Digest) (bool, error)
}

// WriteAtomic installs data at target by writing a sibling temporary file,
// syncing it, and renaming it into place. A reader therefore sees either the
// old file or the complete new one, never a partial write.
//
// The parent directory is synced best-effort: fsync on a directory is not
// supported on every platform (macOS returns EINVAL), and the rename is what
// protects readers from a partial file. Durability across a power loss is
// weaker on such platforms, which the package documentation states.
func WriteAtomic(target string, data []byte, perm os.FileMode) error {
	return writeAtomic(target, data, perm, true)
}

// WriteAtomicNoSync installs data at target without flushing the temporary file
// first. Callers use it for derived data that a later session can rebuild, such
// as the access model: losing the last write costs one fold, never correctness.
func WriteAtomicNoSync(target string, data []byte, perm os.FileMode) error {
	return writeAtomic(target, data, perm, false)
}

// writeAtomic installs data at target. sync selects whether the temporary file
// is flushed before the rename. Content-addressed objects skip the flush: they
// are written thousands at a time, a build is verified by digest when it is
// read, and a crash leaves a snapshot that fails to open rather than one that
// returns wrong bytes. Headers and indexes flush; derived models use
// WriteAtomicNoSync.
func writeAtomic(target string, data []byte, perm os.FileMode, sync bool) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file for %s: %w", target, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", target, err)
	}
	if sync {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return fmt.Errorf("sync %s: %w", target, err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", target, err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", target, err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("install %s: %w", target, err)
	}
	if sync {
		syncDir(dir)
	}
	return nil
}

// syncDir flushes a directory entry so a rename survives a crash. It is best
// effort on purpose: Linux supports it, macOS rejects fsync on a directory, and
// the caller has no way to recover from the difference anyway.
func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}

// ReadAllLimited reads a file of at most limit bytes. A larger file is reported
// as corrupt rather than allocated.
func ReadAllLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > limit {
		return nil, fmt.Errorf("%w: %s is %d bytes, limit is %d", ErrCorruptObject, path, info.Size(), limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrCorruptObject, path, limit)
	}
	return data, nil
}
