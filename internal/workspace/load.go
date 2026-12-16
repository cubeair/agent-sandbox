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

package workspace

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"
)

// Marker file names written into LoadOptions.MarkerDir. An init container that
// waits for the first screen exits after FirstScreenReadyMarker; a sidecar that
// keeps fetching the rest writes AllReadyMarker when the workspace is complete.
const (
	FirstScreenReadyMarker = "first-screen-ready"
	AllReadyMarker         = "all-ready"
)

// WaitMode selects how much of the snapshot a loader run unpacks.
type WaitMode string

const (
	// WaitFirstScreen unpacks the first-screen shards, writes the ready marker
	// and returns: the agent can start while the rest is still arriving.
	WaitFirstScreen WaitMode = "first-screen"

	// WaitAll also unpacks every remaining shard before returning.
	WaitAll WaitMode = "all"
)

// LoadOptions describes one restore run.
type LoadOptions struct {
	// ManifestPath is the manifest.json of the snapshot to restore.
	ManifestPath string

	// Root is the directory the shards are unpacked into. It is created when it
	// does not exist and is not cleared: the caller decides whether a stale
	// workspace must go first.
	Root string

	// Wait defaults to WaitFirstScreen.
	Wait WaitMode

	// SkipFirstScreen unpacks only the remaining shards. It is what a sidecar
	// wants when an init container has already restored the first screen: the
	// workspace is in use by then, and re-extracting a first-screen file would
	// truncate it under the agent that is reading it.
	SkipFirstScreen bool

	// MarkerDir receives FirstScreenReadyMarker and AllReadyMarker. When empty,
	// no marker is written.
	MarkerDir string

	// Concurrency is how many remaining shards are unpacked at once and
	// defaults to DefaultConcurrency.
	Concurrency int

	// Retries is how many extra attempts a failed shard gets and defaults to
	// DefaultRetries.
	Retries int
}

// LoadReport records what a restore run did and how long each phase took. The
// two timings are the numbers the sharded format exists for: FirstScreenMs is
// how long the agent has to wait, TotalMs is what the restore costs in total.
type LoadReport struct {
	Shards            int
	FirstScreenShards int
	Files             int
	Bytes             int64
	Retries           int
	FirstScreenMs     int64
	TotalMs           int64
}

// Load restores the snapshot described by opts. Shards whose checksum does not
// match are never unpacked, and a shard that fails is retried without touching
// what earlier shards already restored.
func Load(opts LoadOptions) (LoadReport, error) {
	if opts.ManifestPath == "" {
		return LoadReport{}, errors.New("manifest path is required")
	}
	if opts.Root == "" {
		return LoadReport{}, errors.New("root directory is required")
	}
	wait := opts.Wait
	if wait == "" {
		wait = WaitFirstScreen
	}
	if wait != WaitFirstScreen && wait != WaitAll {
		return LoadReport{}, fmt.Errorf("unknown wait mode %q", wait)
	}
	if opts.SkipFirstScreen && wait != WaitAll {
		return LoadReport{}, errors.New("skipping the first screen only makes sense with wait=all")
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	retries := opts.Retries
	if retries <= 0 {
		retries = DefaultRetries
	}

	manifest, err := ReadManifest(opts.ManifestPath)
	if err != nil {
		return LoadReport{}, err
	}
	if err := os.MkdirAll(opts.Root, 0o755); err != nil {
		return LoadReport{}, fmt.Errorf("create root: %w", err)
	}
	root, err := os.OpenRoot(opts.Root)
	if err != nil {
		return LoadReport{}, fmt.Errorf("open root: %w", err)
	}
	defer root.Close()

	firstScreen := manifest.FirstScreenShards()
	remaining := manifest.RemainingShards()
	report := LoadReport{Shards: len(manifest.Shards)}
	shardDir := filepath.Dir(opts.ManifestPath)
	start := time.Now()

	// The first screen is unpacked in manifest order on purpose: it is the one
	// stretch where being predictable (same order every restore) is worth more
	// than the extra parallelism, and it keeps the peak IO of the critical path
	// bounded.
	if !opts.SkipFirstScreen {
		report.FirstScreenShards = len(firstScreen)
		for _, shard := range firstScreen {
			result := unpack(shardDir, root, shard, retries)
			report.add(result)
			if result.err != nil {
				return report, result.err
			}
		}
		report.FirstScreenMs = time.Since(start).Milliseconds()
		if err := writeMarker(opts.MarkerDir, FirstScreenReadyMarker); err != nil {
			return report, err
		}
		if wait == WaitFirstScreen {
			report.TotalMs = report.FirstScreenMs
			return report, nil
		}
	}

	results := unpackAll(shardDir, root, remaining, concurrency, retries)
	var failures []error
	for _, result := range results {
		report.add(result)
		if result.err != nil {
			failures = append(failures, result.err)
		}
	}
	report.TotalMs = time.Since(start).Milliseconds()
	if len(failures) > 0 {
		// Everything that did arrive stays in place: a caller that only needed
		// the first screen is unaffected, and the shards that failed are named
		// in the error so the next attempt can fetch just those.
		return report, fmt.Errorf("unpack remaining shards: %w", errors.Join(failures...))
	}
	if err := writeMarker(opts.MarkerDir, AllReadyMarker); err != nil {
		return report, err
	}
	return report, nil
}

// add folds one shard's outcome into the report.
func (r *LoadReport) add(result unpackResult) {
	r.Files += result.files
	r.Bytes += result.bytes
	r.Retries += result.retries
}

// unpackResult is what one shard contributed.
type unpackResult struct {
	files   int
	bytes   int64
	retries int
	err     error
}

// unpack extracts one shard, retrying with a growing pause so a transient read
// error does not fail a restore that is otherwise fine.
func unpack(shardDir string, root *os.Root, shard Shard, retries int) unpackResult {
	var result unpackResult
	for attempt := 0; ; attempt++ {
		files, bytes, err := unpackShard(filepath.Join(shardDir, shard.Name), root, shard)
		result.files = files
		result.bytes = bytes
		result.err = err
		if err == nil {
			return result
		}
		if attempt >= retries {
			result.err = fmt.Errorf("shard %s failed after %d attempts: %w", shard.Name, attempt+1, err)
			return result
		}
		result.retries++
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
}

// unpackAll unpacks shards with the given concurrency and returns every result.
func unpackAll(shardDir string, root *os.Root, shards []Shard, concurrency, retries int) []unpackResult {
	results := make([]unpackResult, len(shards))
	slots := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, shard := range shards {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i] = unpack(shardDir, root, shard, retries)
		})
	}
	wg.Wait()
	return results
}

// unpackShard verifies one shard file against the manifest and unpacks it into
// root. The checksum is checked over the whole file before anything is written,
// so a corrupt shard cannot leave half its files behind.
func unpackShard(shardPath string, root *os.Root, shard Shard) (int, int64, error) {
	file, err := os.Open(shardPath)
	if err != nil {
		return 0, 0, fmt.Errorf("open shard: %w", err)
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return 0, 0, fmt.Errorf("checksum shard: %w", err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != shard.SHA256 {
		return 0, 0, fmt.Errorf("checksum mismatch: got %s, manifest says %s", got, shard.SHA256)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, 0, fmt.Errorf("rewind shard: %w", err)
	}

	gz, err := gzip.NewReader(file)
	if err != nil {
		return 0, 0, fmt.Errorf("read gzip header: %w", err)
	}
	defer gz.Close()

	var files int
	var total int64
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, total, nil
		}
		if err != nil {
			return files, total, fmt.Errorf("read tar entry: %w", err)
		}
		name := path.Clean(hdr.Name)
		if name == "." || name == "/" {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, fs.FileMode(hdr.Mode).Perm()); err != nil {
				return files, total, fmt.Errorf("create directory %s: %w", name, err)
			}
		case tar.TypeReg:
			written, err := writeFile(root, name, hdr, tr)
			if err != nil {
				return files, total, err
			}
			files++
			total += written
		case tar.TypeSymlink:
			if err := replaceSymlink(root, name, hdr.Linkname); err != nil {
				return files, total, err
			}
		default:
			return files, total, fmt.Errorf("unsupported tar entry %q (type %q)", hdr.Name, hdr.Typeflag)
		}
	}
}

// writeFile creates or replaces one regular file inside root.
func writeFile(root *os.Root, name string, hdr *tar.Header, content io.Reader) (int64, error) {
	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return 0, fmt.Errorf("create parent of %s: %w", name, err)
		}
	}
	mode := fs.FileMode(hdr.Mode).Perm()
	out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, fmt.Errorf("create file %s: %w", name, err)
	}
	written, copyErr := io.Copy(out, content)
	closeErr := out.Close()
	if copyErr != nil {
		return written, fmt.Errorf("write file %s: %w", name, copyErr)
	}
	if closeErr != nil {
		return written, fmt.Errorf("close file %s: %w", name, closeErr)
	}
	// The mode passed to OpenFile is filtered by the process umask and ignored
	// for a file that already existed, so set it explicitly.
	if err := root.Chmod(name, mode); err != nil {
		return written, fmt.Errorf("chmod file %s: %w", name, err)
	}
	if err := root.Chtimes(name, hdr.ModTime, hdr.ModTime); err != nil {
		return written, fmt.Errorf("touch file %s: %w", name, err)
	}
	return written, nil
}

// replaceSymlink installs a symlink, replacing an existing entry at the same
// path, which is what extracting the same shard twice needs.
func replaceSymlink(root *os.Root, name, target string) error {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("replace symlink %s: %w", name, err)
	}
	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create parent of %s: %w", name, err)
		}
	}
	if err := root.Symlink(target, name); err != nil {
		return fmt.Errorf("create symlink %s: %w", name, err)
	}
	return nil
}

// writeMarker records a restore milestone, replacing any marker left by an
// earlier run. A watcher therefore sees the file appear exactly when the
// milestone was reached, never a partial one.
func writeMarker(dir, name string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create marker directory: %w", err)
	}
	target := filepath.Join(dir, name)
	tmp, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return fmt.Errorf("create marker %s: %w", name, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	_, writeErr := fmt.Fprintln(tmp, time.Now().UTC().Format(time.RFC3339Nano))
	closeErr := tmp.Close()
	if writeErr != nil {
		return fmt.Errorf("write marker %s: %w", name, writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close marker %s: %w", name, closeErr)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("install marker %s: %w", name, err)
	}
	return nil
}
