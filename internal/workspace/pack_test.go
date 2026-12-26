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
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildWorkspace writes a small workspace with a first-screen set, two
// directories, an empty directory and a symlink.
func buildWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, dir, "AGENTS.md", []byte("agents\n"))
	writeTestFile(t, dir, ".agent/settings.json", []byte(`{"a":1}`))
	writeTestFile(t, dir, ".agent/tools/tool.json", []byte(`{"tool":1}`))
	writeTestFile(t, dir, "data/one.bin", bytes.Repeat([]byte{1}, 4096))
	writeTestFile(t, dir, "data/two.bin", bytes.Repeat([]byte{2}, 4096))
	writeTestFile(t, dir, "src/main.go", []byte("package main\n"))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "empty"), 0o755))
	require.NoError(t, os.Symlink("AGENTS.md", filepath.Join(dir, "link")))
	return dir
}

func writeTestFile(t *testing.T, dir, rel string, content []byte) {
	t.Helper()
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	require.NoError(t, os.WriteFile(abs, content, 0o644))
}

// regularFiles lists the regular file names inside a shard file.
func regularFiles(t *testing.T, path string) []string {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	gz, err := gzip.NewReader(file)
	require.NoError(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			names = append(names, hdr.Name)
		}
	}
	slices.Sort(names)
	return names
}

func pack(t *testing.T, source string, globs []string, maxShardBytes int64) (*Manifest, string) {
	t.Helper()
	output := t.TempDir()
	manifest, err := Pack(PackOptions{
		Source:           source,
		Output:           output,
		FirstScreenGlobs: globs,
		MaxShardBytes:    maxShardBytes,
	})
	require.NoError(t, err)
	return manifest, output
}

func TestPackPutsTheFirstScreenInTheLeadingShard(t *testing.T) {
	source := buildWorkspace(t)
	manifest, output := pack(t, source, []string{"AGENTS.md", ".agent/**"}, 0)

	require.NotEmpty(t, manifest.Shards)
	assert.True(t, manifest.Shards[0].FirstScreen, "shard-000 must be the first screen")
	assert.Equal(t, "shard-000.tgz", manifest.Shards[0].Name)
	assert.Equal(t, []string{".agent/settings.json", ".agent/tools/tool.json", "AGENTS.md"},
		regularFiles(t, filepath.Join(output, manifest.Shards[0].Name)))

	var rest []string
	for _, shard := range manifest.Shards[1:] {
		assert.False(t, shard.FirstScreen)
		rest = append(rest, regularFiles(t, filepath.Join(output, shard.Name))...)
	}
	slices.Sort(rest)
	assert.Equal(t, []string{"data/one.bin", "data/two.bin", "src/main.go"}, rest)

	assert.Equal(t, 6, manifest.FileCount)
	assert.Equal(t, int64(2*4096+len("agents\n")+len(`{"a":1}`)+len(`{"tool":1}`)+len("package main\n")), manifest.TotalBytes)
}

func TestPackAlwaysWritesAFirstScreenShard(t *testing.T) {
	source := buildWorkspace(t)
	manifest, _ := pack(t, source, nil, 0)

	require.NotEmpty(t, manifest.Shards)
	assert.True(t, manifest.Shards[0].FirstScreen)
	assert.Equal(t, 0, manifest.Shards[0].Files)
	assert.NotEmpty(t, manifest.RemainingShards(), "everything else still has to be reachable")
}

func TestPackIsDeterministic(t *testing.T) {
	source := buildWorkspace(t)
	first, firstDir := pack(t, source, []string{".agent"}, 0)
	second, secondDir := pack(t, source, []string{".agent"}, 0)

	assert.Equal(t, first, second)
	for _, shard := range first.Shards {
		one, err := os.ReadFile(filepath.Join(firstDir, shard.Name))
		require.NoError(t, err)
		two, err := os.ReadFile(filepath.Join(secondDir, shard.Name))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(one, two), "shard %s differs between runs", shard.Name)
	}
}

func TestPackHonoursMaxShardBytes(t *testing.T) {
	source := t.TempDir()
	for _, dir := range []string{"a", "b", "c", "d"} {
		writeTestFile(t, source, dir+"/blob.bin", bytes.Repeat([]byte(dir), 1000))
	}
	manifest, output := pack(t, source, nil, 2500)

	var shards []Shard
	for _, shard := range manifest.Shards {
		if !shard.FirstScreen {
			shards = append(shards, shard)
		}
	}
	require.Len(t, shards, 2, "four 1000 byte directories must fit two 2500 byte shards")
	assert.Equal(t, 2, shards[0].Files)
	assert.Equal(t, 2, shards[1].Files)
	// The directories stay whole, so one shard never mixes a/ and c/.
	assert.Equal(t, []string{"a/blob.bin", "b/blob.bin"}, regularFiles(t, filepath.Join(output, shards[0].Name)))
	assert.Equal(t, []string{"c/blob.bin", "d/blob.bin"}, regularFiles(t, filepath.Join(output, shards[1].Name)))
}

func TestPackGivesAnOversizedFileItsOwnShard(t *testing.T) {
	source := t.TempDir()
	writeTestFile(t, source, "big/blob.bin", bytes.Repeat([]byte{7}, 5000))
	writeTestFile(t, source, "small/blob.bin", bytes.Repeat([]byte{8}, 10))
	manifest, _ := pack(t, source, nil, 1000)

	require.Len(t, manifest.Shards, 3)
	assert.Equal(t, 1, manifest.Shards[1].Files)
	assert.Equal(t, 1, manifest.Shards[2].Files)
}

func TestPackShardChecksumsMatchTheFiles(t *testing.T) {
	source := buildWorkspace(t)
	manifest, output := pack(t, source, []string{"AGENTS.md"}, 0)

	for _, shard := range manifest.Shards {
		content, err := os.ReadFile(filepath.Join(output, shard.Name))
		require.NoError(t, err)
		sum := sha256.Sum256(content)
		assert.Equal(t, hex.EncodeToString(sum[:]), shard.SHA256, "shard %s", shard.Name)
		assert.Equal(t, int64(len(content)), shard.Bytes, "shard %s", shard.Name)
	}
}
