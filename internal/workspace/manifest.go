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

// Package workspace packs a workspace directory into a sharded snapshot and
// restores it with the first-screen shards first.
//
// A snapshot that is one gzipped tarball can only be restored front to back:
// the checksum covers the whole file, and the decompressor needs every earlier
// byte before it can produce the file the agent wants to read first. Sharding
// turns that serial chain into independent units, so checksums and unpacking
// can run in parallel, and so the caller can declare which files an agent needs
// in order to start and have those land first.
//
// The format is a directory holding manifest.json plus one shard-NNN.tgz per
// shard. Nothing in it is Kubernetes-specific: the same snapshot can be
// restored by the loader, by plain `tar xzf`, or later by a store that fetches
// individual shards over the network.
package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// ManifestName is the file the loader reads inside a snapshot directory.
	ManifestName = "manifest.json"

	// ManifestVersion is the manifest schema this package writes and accepts.
	// A loader refuses other versions instead of guessing at their layout.
	ManifestVersion = 1

	// DefaultMaxShardBytes caps the uncompressed bytes of one shard. A shard
	// is the unit a remote store would fetch as one range request, so this
	// trades the number of parallel units against the latency of each one.
	DefaultMaxShardBytes = 32 << 20

	// DefaultConcurrency is how many shards are verified and unpacked at once.
	// Above roughly this many the restored bytes stop arriving faster and start
	// competing for the node's IO; measured on 2 cores with 8 shards of 16 MiB.
	DefaultConcurrency = 4

	// DefaultRetries is how many extra attempts a failed shard gets before the
	// restore reports failure.
	DefaultRetries = 3
)

// Shard describes one tarball of a snapshot.
type Shard struct {
	// Name is the file name inside the snapshot directory.
	Name string `json:"name"`

	// Bytes is the compressed size on disk.
	Bytes int64 `json:"bytes"`

	// SHA256 is the hex digest of the shard file, verified before it is
	// unpacked.
	SHA256 string `json:"sha256"`

	// Files is the number of regular files the shard carries. Directories and
	// symlinks are not counted.
	Files int `json:"files"`

	// FirstScreen marks the shards a caller must unpack before the workspace
	// counts as usable.
	FirstScreen bool `json:"firstScreen"`
}

// Manifest is the content of manifest.json.
type Manifest struct {
	// Version is the schema version, always ManifestVersion when written.
	Version int `json:"version"`

	// TotalBytes is the uncompressed size of the regular files in the source
	// directory.
	TotalBytes int64 `json:"totalBytes"`

	// FileCount is the number of regular files in the source directory.
	FileCount int `json:"fileCount"`

	// Shards lists every shard file, in restore order.
	Shards []Shard `json:"shards"`
}

// FirstScreenShards returns the shards that have to be unpacked before an agent
// can start, in manifest order.
func (m *Manifest) FirstScreenShards() []Shard {
	return m.selectShards(true)
}

// RemainingShards returns the shards that only have to be in place before the
// workspace is complete, in manifest order.
func (m *Manifest) RemainingShards() []Shard {
	return m.selectShards(false)
}

func (m *Manifest) selectShards(firstScreen bool) []Shard {
	var out []Shard
	for _, s := range m.Shards {
		if s.FirstScreen == firstScreen {
			out = append(out, s)
		}
	}
	return out
}

// Validate reports whether the manifest can be restored by this package.
func (m *Manifest) Validate() error {
	if m.Version != ManifestVersion {
		return fmt.Errorf("manifest version %d is not supported (want %d)", m.Version, ManifestVersion)
	}
	if len(m.Shards) == 0 {
		return errors.New("manifest lists no shards")
	}
	if m.TotalBytes < 0 {
		return fmt.Errorf("manifest totalBytes is negative: %d", m.TotalBytes)
	}
	if m.FileCount < 0 {
		return fmt.Errorf("manifest fileCount is negative: %d", m.FileCount)
	}
	seen := make(map[string]struct{}, len(m.Shards))
	var files int
	for _, s := range m.Shards {
		switch {
		case s.Name == "":
			return errors.New("manifest has a shard without a name")
		case filepath.Base(s.Name) != s.Name:
			return fmt.Errorf("shard name %q is not a plain file name", s.Name)
		case s.Bytes < 0:
			return fmt.Errorf("shard %s has a negative size: %d", s.Name, s.Bytes)
		case s.Files < 0:
			return fmt.Errorf("shard %s has a negative file count: %d", s.Name, s.Files)
		}
		if len(s.SHA256) != 2*sha256.Size || strings.ToLower(s.SHA256) != s.SHA256 {
			return fmt.Errorf("shard %s has a malformed sha256 %q", s.Name, s.SHA256)
		}
		if _, err := hex.DecodeString(s.SHA256); err != nil {
			return fmt.Errorf("shard %s has a malformed sha256 %q: %w", s.Name, s.SHA256, err)
		}
		if _, ok := seen[s.Name]; ok {
			return fmt.Errorf("shard %s is listed twice", s.Name)
		}
		seen[s.Name] = struct{}{}
		files += s.Files
	}
	if files != m.FileCount {
		return fmt.Errorf("manifest fileCount is %d but its shards carry %d files", m.FileCount, files)
	}
	if len(m.FirstScreenShards()) == 0 {
		// A snapshot always has at least one first-screen shard, even when it
		// carries no file: a loader that waits for it must not treat the
		// snapshot as already usable just because the list is empty.
		return errors.New("manifest has no first-screen shard")
	}
	return nil
}

// ReadManifest loads and validates the manifest at path.
func ReadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	m := &Manifest{}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(m); err != nil {
		return nil, fmt.Errorf("decode manifest %s: %w", path, err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", path, err)
	}
	return m, nil
}

// WriteManifest writes m to path, replacing it atomically so a reader never
// sees a half-written manifest.
func WriteManifest(path string, m *Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".manifest-*.json")
	if err != nil {
		return fmt.Errorf("create manifest: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close manifest: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("install manifest: %w", err)
	}
	return nil
}
