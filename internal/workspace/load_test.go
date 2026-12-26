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
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// load restores a snapshot into a fresh root and returns the report.
func load(t *testing.T, snapshotDir string, opts LoadOptions) (LoadReport, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	opts.ManifestPath = filepath.Join(snapshotDir, ManifestName)
	opts.Root = root
	report, err := Load(opts)
	require.NoError(t, err)
	return report, root
}

func TestLoadFirstScreenStopsAtTheFirstScreen(t *testing.T) {
	source := buildWorkspace(t)
	_, snapshotDir := pack(t, source, []string{"AGENTS.md"}, 0)
	markerDir := t.TempDir()

	report, root := load(t, snapshotDir, LoadOptions{Wait: WaitFirstScreen, MarkerDir: markerDir, Retries: 1})

	assert.Equal(t, 1, report.FirstScreenShards)
	assert.Equal(t, report.FirstScreenMs, report.TotalMs)
	assert.FileExists(t, filepath.Join(root, "AGENTS.md"))
	assert.NoFileExists(t, filepath.Join(root, "data", "one.bin"), "the rest must still be missing")
	assert.FileExists(t, filepath.Join(markerDir, FirstScreenReadyMarker))
	assert.NoFileExists(t, filepath.Join(markerDir, AllReadyMarker))
}

func TestLoadAllCompletesTheWorkspace(t *testing.T) {
	source := buildWorkspace(t)
	_, snapshotDir := pack(t, source, []string{"AGENTS.md"}, 0)
	markerDir := t.TempDir()

	report, root := load(t, snapshotDir, LoadOptions{Wait: WaitAll, MarkerDir: markerDir, Concurrency: 2})

	assert.Equal(t, 6, report.Files)
	assert.GreaterOrEqual(t, report.Shards, 2)
	assert.Positive(t, report.Bytes)
	assert.FileExists(t, filepath.Join(markerDir, FirstScreenReadyMarker))
	assert.FileExists(t, filepath.Join(markerDir, AllReadyMarker))

	for _, rel := range []string{"AGENTS.md", ".agent/settings.json", ".agent/tools/tool.json", "data/one.bin", "data/two.bin", "src/main.go"} {
		want, err := os.ReadFile(filepath.Join(source, filepath.FromSlash(rel)))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		require.NoError(t, err, rel)
		assert.True(t, bytes.Equal(want, got), rel)
	}
	target, err := os.Readlink(filepath.Join(root, "link"))
	require.NoError(t, err)
	assert.Equal(t, "AGENTS.md", target)
	info, err := os.Stat(filepath.Join(root, "empty"))
	require.NoError(t, err)
	assert.True(t, info.IsDir())

	// Restoring twice must converge: a retried init container and a sidecar can
	// both run against the same root.
	_, err = Load(LoadOptions{ManifestPath: filepath.Join(snapshotDir, ManifestName), Root: root, Wait: WaitAll, Retries: 1})
	assert.NoError(t, err)
}

func TestLoadRetriesAStuckShardAndKeepsWhatArrived(t *testing.T) {
	source := buildWorkspace(t)
	manifest, snapshotDir := pack(t, source, []string{"AGENTS.md"}, 0)
	markerDir := t.TempDir()
	require.NotEmpty(t, manifest.RemainingShards())

	broken := manifest.RemainingShards()[0]
	appendToFile(t, filepath.Join(snapshotDir, broken.Name), []byte("corrupt"))

	root := filepath.Join(t.TempDir(), "root")
	report, err := Load(LoadOptions{
		ManifestPath: filepath.Join(snapshotDir, ManifestName),
		Root:         root,
		Wait:         WaitAll,
		MarkerDir:    markerDir,
		Retries:      1,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), broken.Name)
	assert.Equal(t, 1, report.Retries)
	assert.FileExists(t, filepath.Join(root, "AGENTS.md"), "the first screen must survive a broken later shard")
	assert.FileExists(t, filepath.Join(markerDir, FirstScreenReadyMarker))
	assert.NoFileExists(t, filepath.Join(markerDir, AllReadyMarker))
}

func TestLoadRejectsChecksumMismatchBeforeUnpacking(t *testing.T) {
	source := buildWorkspace(t)
	manifest, snapshotDir := pack(t, source, []string{"AGENTS.md"}, 0)
	appendToFile(t, filepath.Join(snapshotDir, manifest.Shards[0].Name), []byte("corrupt"))

	root := filepath.Join(t.TempDir(), "root")
	_, err := Load(LoadOptions{
		ManifestPath: filepath.Join(snapshotDir, ManifestName),
		Root:         root,
		Wait:         WaitFirstScreen,
		Retries:      1,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checksum mismatch")
	assert.NoFileExists(t, filepath.Join(root, ".agent", "tools", "tool.json"))
}

func TestLoadRejectsEntriesThatEscapeTheRoot(t *testing.T) {
	snapshotDir := t.TempDir()
	shard := writeCustomShard(t, snapshotDir, "shard-000.tgz", "../escape.txt", "escaped")
	writeManifestFor(t, snapshotDir, shard)

	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	_, err := Load(LoadOptions{
		ManifestPath: filepath.Join(snapshotDir, ManifestName),
		Root:         root,
		Wait:         WaitFirstScreen,
		Retries:      1,
	})
	require.Error(t, err)
	assert.NoFileExists(t, filepath.Join(parent, "escape.txt"))
}

func TestLoadCanSkipTheFirstScreenForASidecar(t *testing.T) {
	source := buildWorkspace(t)
	_, snapshotDir := pack(t, source, []string{"AGENTS.md"}, 0)
	markerDir := t.TempDir()

	report, root := load(t, snapshotDir, LoadOptions{Wait: WaitFirstScreen, MarkerDir: markerDir, Retries: 1})
	assert.Equal(t, 1, report.Files)

	// The init container is done and the agent is reading those files; the
	// sidecar must only add the rest.
	rest, err := Load(LoadOptions{
		ManifestPath:    filepath.Join(snapshotDir, ManifestName),
		Root:            root,
		Wait:            WaitAll,
		MarkerDir:       markerDir,
		Retries:         1,
		SkipFirstScreen: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 5, rest.Files, "only the shards after the first screen")
	assert.Equal(t, 0, rest.FirstScreenShards)
	assert.Equal(t, int64(0), rest.FirstScreenMs)
	assert.FileExists(t, filepath.Join(markerDir, FirstScreenReadyMarker))
	assert.FileExists(t, filepath.Join(markerDir, AllReadyMarker))
	assert.FileExists(t, filepath.Join(root, "data", "one.bin"))
}

func TestLoadRejectsSkippingTheFirstScreenWithoutWaitAll(t *testing.T) {
	_, err := Load(LoadOptions{ManifestPath: "manifest.json", Root: t.TempDir(), SkipFirstScreen: true})
	require.Error(t, err)
}

func TestLoadRejectsUnknownWaitMode(t *testing.T) {
	_, err := Load(LoadOptions{ManifestPath: "manifest.json", Root: t.TempDir(), Wait: "eventually"})
	assert.Error(t, err)
}

func TestLoadRequiresPaths(t *testing.T) {
	_, err := Load(LoadOptions{})
	require.Error(t, err)
	_, err = Load(LoadOptions{ManifestPath: "manifest.json"})
	require.Error(t, err)
}

func appendToFile(t *testing.T, path string, extra []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	defer file.Close()
	_, err = file.Write(extra)
	require.NoError(t, err)
}

// writeCustomShard writes a one-entry shard so a test can build a tarball the
// packer would never produce.
func writeCustomShard(t *testing.T, dir, name, entryName, content string) Shard {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     entryName,
		Mode:     0o644,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644))

	sum := sha256.Sum256(buf.Bytes())
	return Shard{
		Name:        name,
		Bytes:       int64(buf.Len()),
		SHA256:      hex.EncodeToString(sum[:]),
		Files:       1,
		FirstScreen: true,
	}
}

func writeManifestFor(t *testing.T, dir string, shards ...Shard) {
	t.Helper()
	files := 0
	for _, shard := range shards {
		files += shard.Files
	}
	require.NoError(t, WriteManifest(filepath.Join(dir, ManifestName), &Manifest{
		Version:   ManifestVersion,
		FileCount: files,
		Shards:    slices.Clone(shards),
	}))
}
