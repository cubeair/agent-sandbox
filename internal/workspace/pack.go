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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// PackOptions describes one packing run.
type PackOptions struct {
	// Source is the workspace directory to pack.
	Source string

	// Output receives manifest.json and the shard files. It is created when it
	// does not exist.
	Output string

	// FirstScreenGlobs select the files the restored workspace needs before an
	// agent can start. They are matched against slash-separated paths relative
	// to Source; see matchAny for the syntax.
	FirstScreenGlobs []string

	// MaxShardBytes caps the uncompressed bytes of a single shard. A shard
	// holding one larger file is allowed to exceed it, because the unit that
	// must stay fetchable on its own is the file.
	MaxShardBytes int64
}

// entry is one filesystem object selected for the snapshot.
type entry struct {
	rel     string
	abs     string
	size    int64
	mode    fs.FileMode
	modTime time.Time
	link    string
}

func (e entry) isDir() bool     { return e.mode.IsDir() }
func (e entry) isSymlink() bool { return e.mode&fs.ModeSymlink != 0 }

// payload is the number of bytes an entry contributes to the uncompressed size
// budget of a shard.
func (e entry) payload() int64 {
	if e.isDir() {
		return 0
	}
	return e.size
}

// plan is one shard before it is written.
type plan struct {
	firstScreen bool
	entries     []entry
}

// Pack writes a sharded snapshot of opts.Source into opts.Output and returns
// the manifest it wrote.
//
// The snapshot always contains at least one first-screen shard, even when no
// glob matches: a loader waiting for the first screen then has something to
// wait for that indicates the workspace was visited at all.
func Pack(opts PackOptions) (*Manifest, error) {
	if opts.Source == "" {
		return nil, errors.New("source directory is required")
	}
	if opts.Output == "" {
		return nil, errors.New("output directory is required")
	}
	info, err := os.Stat(opts.Source)
	if err != nil {
		return nil, fmt.Errorf("source directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("source %s is not a directory", opts.Source)
	}
	maxShardBytes := opts.MaxShardBytes
	if maxShardBytes <= 0 {
		maxShardBytes = DefaultMaxShardBytes
	}

	entries, err := scan(opts.Source)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.Output, 0o755); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}
	plans := planShards(entries, opts.FirstScreenGlobs, maxShardBytes)

	manifest := &Manifest{
		Version: ManifestVersion,
		Shards:  make([]Shard, len(plans)),
	}
	for _, e := range entries {
		if e.isDir() || e.isSymlink() {
			continue
		}
		manifest.FileCount++
		manifest.TotalBytes += e.size
	}
	if err := writeShards(opts.Output, plans, manifest); err != nil {
		return nil, err
	}
	if err := WriteManifest(filepath.Join(opts.Output, ManifestName), manifest); err != nil {
		return nil, err
	}
	return manifest, nil
}

// scan collects every object below source, sorted by relative path so packing
// the same tree twice produces the same shards.
func scan(source string) ([]entry, error) {
	var entries []entry
	err := filepath.WalkDir(source, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, abs)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e := entry{
			rel:     filepath.ToSlash(rel),
			abs:     abs,
			mode:    info.Mode(),
			modTime: info.ModTime(),
		}
		switch {
		case info.IsDir():
		case info.Mode().IsRegular():
			e.size = info.Size()
		case info.Mode()&fs.ModeSymlink != 0:
			// The link target is stored, not the tree behind it: a snapshot
			// that followed links could escape the workspace and loop.
			if e.link, err = os.Readlink(abs); err != nil {
				return fmt.Errorf("read symlink %s: %w", abs, err)
			}
		default:
			return fmt.Errorf("unsupported file type %s: %s", info.Mode().Type(), abs)
		}
		entries = append(entries, e)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan workspace: %w", err)
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.rel, b.rel) })
	return entries, nil
}

// planShards decides which entries land in which shard.
//
// First-screen entries are packed into the leading shards so that unpacking
// shard-000..k in order is exactly "the workspace can start". The rest are
// grouped by top-level directory, which keeps a subtree (and therefore the
// files an agent reads together) in one shard, then packed greedily up to
// maxBytes.
func planShards(entries []entry, globs []string, maxBytes int64) []plan {
	var firstScreen, rest []entry
	for _, e := range entries {
		if matchAny(globs, e.rel) {
			firstScreen = append(firstScreen, e)
		} else {
			rest = append(rest, e)
		}
	}

	plans := binPack(firstScreen, maxBytes, true)
	if len(plans) == 0 {
		plans = append(plans, plan{firstScreen: true})
	}
	plans = append(plans, binPack(rest, maxBytes, false)...)
	return plans
}

// binPack greedily fills shards with the entries of each unit, where a unit is a
// top-level directory when that whole directory still fits in a shard.
func binPack(entries []entry, maxBytes int64, firstScreen bool) []plan {
	if len(entries) == 0 {
		return nil
	}
	var plans []plan
	var current plan
	var used int64
	flush := func() {
		if len(current.entries) == 0 {
			return
		}
		current.firstScreen = firstScreen
		plans = append(plans, current)
		current = plan{}
		used = 0
	}
	for _, unit := range units(entries, maxBytes) {
		var unitBytes int64
		for _, e := range unit {
			unitBytes += e.payload()
		}
		if used > 0 && used+unitBytes > maxBytes {
			flush()
		}
		current.entries = append(current.entries, unit...)
		used += unitBytes
	}
	flush()
	return plans
}

// units groups entries by their top-level directory, keeping path order. A
// directory that is larger than one shard is split into single entries so it can
// still be spread over several shards.
func units(entries []entry, maxBytes int64) [][]entry {
	var (
		groups [][]entry
		key    string
	)
	for _, e := range entries {
		group, _, _ := strings.Cut(e.rel, "/")
		if len(groups) == 0 || group != key {
			groups = append(groups, nil)
			key = group
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], e)
	}
	var out [][]entry
	for _, group := range groups {
		var size int64
		for _, e := range group {
			size += e.payload()
		}
		if size <= maxBytes {
			out = append(out, group)
			continue
		}
		for _, e := range group {
			out = append(out, []entry{e})
		}
	}
	return out
}

// writeShards writes every plan to Output in parallel and records the size and
// checksum of each file in manifest.
func writeShards(output string, plans []plan, manifest *Manifest) error {
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failures []error
		slots    = make(chan struct{}, DefaultConcurrency)
	)
	for i := range plans {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			shard, err := writeShard(output, i, plans[i])
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, err)
				return
			}
			manifest.Shards[i] = shard
		})
	}
	wg.Wait()
	if len(failures) > 0 {
		return fmt.Errorf("write shards: %w", errors.Join(failures...))
	}
	return nil
}

// writeShard writes one shard file and returns what the manifest records about
// it.
func writeShard(output string, index int, p plan) (Shard, error) {
	name := ShardName(index)
	tmp, err := os.CreateTemp(output, "."+name+".*.tmp")
	if err != nil {
		return Shard{}, fmt.Errorf("create shard %s: %w", name, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	hash := sha256.New()
	counter := &countingWriter{}
	file := io.MultiWriter(tmp, hash, counter)
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)

	var files int
	for _, e := range p.entries {
		if err := tw.WriteHeader(tarHeader(e)); err != nil {
			tmp.Close()
			return Shard{}, fmt.Errorf("write %s to shard %s: %w", e.rel, name, err)
		}
		if e.isDir() || e.isSymlink() {
			continue
		}
		if err := appendFile(tw, e.abs); err != nil {
			tmp.Close()
			return Shard{}, fmt.Errorf("add %s to shard %s: %w", e.rel, name, err)
		}
		files++
	}
	if err := tw.Close(); err != nil {
		tmp.Close()
		return Shard{}, fmt.Errorf("finish shard %s: %w", name, err)
	}
	if err := gz.Close(); err != nil {
		tmp.Close()
		return Shard{}, fmt.Errorf("finish shard %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return Shard{}, fmt.Errorf("close shard %s: %w", name, err)
	}
	if err := os.Rename(tmpName, filepath.Join(output, name)); err != nil {
		return Shard{}, fmt.Errorf("install shard %s: %w", name, err)
	}
	return Shard{
		Name:        name,
		Bytes:       counter.n,
		SHA256:      hex.EncodeToString(hash.Sum(nil)),
		Files:       files,
		FirstScreen: p.firstScreen,
	}, nil
}

// ShardName is the file name of the shard at index in the manifest.
func ShardName(index int) string {
	return fmt.Sprintf("shard-%03d.tgz", index)
}

func tarHeader(e entry) *tar.Header {
	hdr := &tar.Header{
		Name:     e.rel,
		Mode:     int64(e.mode.Perm()),
		ModTime:  e.modTime,
		Format:   tar.FormatPAX,
		Typeflag: tar.TypeReg,
	}
	switch {
	case e.isDir():
		hdr.Name += "/"
		hdr.Typeflag = tar.TypeDir
	case e.isSymlink():
		hdr.Typeflag = tar.TypeSymlink
		hdr.Linkname = e.link
		hdr.Mode = 0o777
	default:
		hdr.Size = e.size
	}
	return hdr
}

func appendFile(tw *tar.Writer, abs string) error {
	f, err := os.Open(abs)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(tw, f)
	return err
}

// countingWriter counts the bytes the gzip writer produced.
type countingWriter struct {
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
