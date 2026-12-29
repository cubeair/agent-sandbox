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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validManifest() *Manifest {
	return &Manifest{
		Version:    ManifestVersion,
		TotalBytes: 3,
		FileCount:  2,
		Shards: []Shard{
			{Name: "shard-000.tgz", Bytes: 10, SHA256: repeatHex("a"), Files: 1, FirstScreen: true},
			{Name: "shard-001.tgz", Bytes: 20, SHA256: repeatHex("b"), Files: 1},
		},
	}
}

func repeatHex(c string) string {
	out := ""
	for range 64 {
		out += c
	}
	return out
}

func TestManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ManifestName)
	want := validManifest()
	require.NoError(t, WriteManifest(path, want))

	got, err := ReadManifest(path)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Len(t, got.FirstScreenShards(), 1)
	assert.Len(t, got.RemainingShards(), 1)
}

func TestWriteManifestRejectsInvalidManifest(t *testing.T) {
	dir := t.TempDir()
	m := validManifest()
	m.FileCount = 7
	require.Error(t, WriteManifest(filepath.Join(dir, ManifestName), m))
	_, err := os.Stat(filepath.Join(dir, ManifestName))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestValidateRejectsBrokenManifests(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Manifest)
	}{
		{name: "unsupported version", change: func(m *Manifest) { m.Version = ManifestVersion + 1 }},
		{name: "no shards", change: func(m *Manifest) { m.Shards = nil; m.FileCount = 0 }},
		{name: "no first screen shard", change: func(m *Manifest) { m.Shards[0].FirstScreen = false }},
		{name: "negative total bytes", change: func(m *Manifest) { m.TotalBytes = -1 }},
		{name: "file count mismatch", change: func(m *Manifest) { m.FileCount = 3 }},
		{name: "path in shard name", change: func(m *Manifest) { m.Shards[0].Name = "sub/shard-000.tgz" }},
		{name: "short digest", change: func(m *Manifest) { m.Shards[0].SHA256 = "abc" }},
		{name: "uppercase digest", change: func(m *Manifest) { m.Shards[0].SHA256 = repeatHex("A") }},
		{name: "not hex", change: func(m *Manifest) { m.Shards[0].SHA256 = repeatHex("z") }},
		{name: "duplicate shard", change: func(m *Manifest) { m.Shards[1].Name = m.Shards[0].Name }},
		{name: "negative shard size", change: func(m *Manifest) { m.Shards[0].Bytes = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := validManifest()
			tt.change(m)
			assert.Error(t, m.Validate())
		})
	}
	assert.NoError(t, validManifest().Validate())
}

func TestReadManifestRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ManifestName)
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"relation":"friend"}`), 0o644))
	_, err := ReadManifest(path)
	assert.Error(t, err)
}
