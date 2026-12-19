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

package format

import (
	"errors"
	"strings"
	"testing"
)

func TestDigestRoundTrip(t *testing.T) {
	d := Sum([]byte("hello"))
	if !d.Valid() {
		t.Fatalf("digest %q is not valid", d)
	}
	got, err := ParseDigest(string(d))
	if err != nil || got != d {
		t.Fatalf("ParseDigest(%q) = %q, %v", d, got, err)
	}
	for _, bad := range []string{"", strings.ToUpper(string(d)), string(d)[:10], strings.Repeat("z", 64)} {
		if _, err := ParseDigest(bad); err == nil {
			t.Errorf("ParseDigest(%q) accepted an invalid digest", bad)
		} else if !errors.Is(err, ErrCorrupt) {
			t.Errorf("ParseDigest(%q) error %v does not wrap ErrCorrupt", bad, err)
		}
	}
	if got := d.Short(4); len(got) != 4 || !strings.HasPrefix(string(d), got) {
		t.Errorf("Short(4) = %q", got)
	}
}

func TestLayoutBoundaries(t *testing.T) {
	layout := Layout{ChunkSize: 8, SmallFileMax: 4}
	cases := []struct {
		size   int64
		chunks int
		length []int64
	}{
		{size: 0, chunks: 0},
		{size: 1, chunks: 1, length: []int64{1}},
		{size: 4, chunks: 1, length: []int64{4}},
		{size: 5, chunks: 1, length: []int64{5}},
		{size: 8, chunks: 1, length: []int64{8}},
		{size: 9, chunks: 2, length: []int64{8, 1}},
		{size: 16, chunks: 2, length: []int64{8, 8}},
		{size: 17, chunks: 3, length: []int64{8, 8, 1}},
	}
	for _, tc := range cases {
		if got := layout.ChunkCount(tc.size); got != tc.chunks {
			t.Errorf("ChunkCount(%d) = %d, want %d", tc.size, got, tc.chunks)
			continue
		}
		var total int64
		for i := range tc.chunks {
			length := layout.ChunkLength(tc.size, i)
			if tc.length != nil && length != tc.length[i] {
				t.Errorf("ChunkLength(%d, %d) = %d, want %d", tc.size, i, length, tc.length[i])
			}
			total += length
		}
		if total != tc.size {
			t.Errorf("chunk lengths of %d add up to %d", tc.size, total)
		}
	}
}

func TestChunkRange(t *testing.T) {
	layout := Layout{ChunkSize: 8, SmallFileMax: 4}
	cases := []struct {
		name         string
		size, off, n int64
		first, last  int
	}{
		{name: "empty request", size: 10, off: 0, n: 0, first: 0, last: -1},
		{name: "empty file", size: 0, off: 0, n: 10, first: 0, last: -1},
		{name: "small file reads its only chunk", size: 4, off: 2, n: 1, first: 0, last: 0},
		{name: "inside first chunk", size: 20, off: 0, n: 8, first: 0, last: 0},
		{name: "crosses one boundary", size: 20, off: 7, n: 2, first: 0, last: 1},
		{name: "last chunk only", size: 20, off: 16, n: 4, first: 2, last: 2},
		{name: "clamped at end", size: 20, off: 18, n: 100, first: 2, last: 2},
		{name: "whole file", size: 20, off: 0, n: 20, first: 0, last: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first, last, err := layout.ChunkRange(tc.size, tc.off, tc.n)
			if err != nil {
				t.Fatalf("ChunkRange: %v", err)
			}
			if first != tc.first || last != tc.last {
				t.Fatalf("ChunkRange(%d, %d, %d) = %d..%d, want %d..%d", tc.size, tc.off, tc.n, first, last, tc.first, tc.last)
			}
		})
	}
	if _, _, err := layout.ChunkRange(10, 11, 1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("offset past end: %v", err)
	}
	if _, _, err := layout.ChunkRange(10, -1, 1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative offset: %v", err)
	}
}

func TestTreeEncodingIsDeterministic(t *testing.T) {
	entries := []Entry{
		{Name: "b.txt", Type: TypeFile, Mode: 0o644, Size: 3, Digest: Sum([]byte("bbb"))},
		{Name: "a", Type: TypeDir, Mode: 0o755, Digest: Sum([]byte("a"))},
	}
	first, err := NewTree(entries).Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	reversed := []Entry{entries[1], entries[0]}
	second, err := NewTree(reversed).Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if first != second {
		t.Fatalf("same tree packed in a different order hashed to %s and %s", first, second)
	}
	if len(NewTree(entries).Entries) != 2 || NewTree(entries).Entries[0].Name != "a" {
		t.Fatalf("NewTree did not sort its entries")
	}
}

func TestDecodeRejectsUnknownFieldsAndVersions(t *testing.T) {
	tree, err := NewTree(nil).Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	snapshot := &Snapshot{
		Format:       SnapshotFormat,
		ChunkSize:    8,
		SmallFileMax: 4,
		Compression:  CompressionNone,
		Root:         tree,
	}
	data, err := snapshot.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := DecodeSnapshot(data); err != nil {
		t.Fatalf("decode round trip: %v", err)
	}

	withUnknown := strings.Replace(string(data), `"root"`, `"future":true,"root"`, 1)
	if _, err := DecodeSnapshot([]byte(withUnknown)); err == nil {
		t.Fatal("decoder accepted an unknown field")
	}

	otherVersion := strings.Replace(string(data), SnapshotFormat, "wsvfs-snapshot/2", 1)
	if _, err := DecodeSnapshot([]byte(otherVersion)); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("unknown version error = %v", err)
	}

	if _, err := DecodeSnapshot(append(data, []byte(" {}")...)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("trailing data error = %v", err)
	}

	if _, err := DecodeSnapshot([]byte(`{"format":"wsvfs-snapshot/1"}`)); err == nil {
		t.Fatal("decoder accepted a snapshot without a root")
	}
}

func TestValidateName(t *testing.T) {
	good := []string{"a", "a.txt", "..a", "a b", "ümlaut"}
	for _, name := range good {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) = %v", name, err)
		}
	}
	bad := []string{"", ".", "..", "a/b", "a\\b", "a\x00b"}
	for _, name := range bad {
		if err := ValidateName(name); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("ValidateName(%q) = %v, want ErrInvalidPath", name, err)
		}
	}
}

func TestTreeValidationRejectsBadEntries(t *testing.T) {
	cases := map[string]Tree{
		"unsorted": {Format: TreeFormat, Entries: []Entry{
			{Name: "b", Type: TypeDir, Mode: 0o755, Digest: Sum(nil)},
			{Name: "a", Type: TypeDir, Mode: 0o755, Digest: Sum(nil)},
		}},
		"duplicate": {Format: TreeFormat, Entries: []Entry{
			{Name: "a", Type: TypeDir, Mode: 0o755, Digest: Sum(nil)},
			{Name: "a", Type: TypeDir, Mode: 0o755, Digest: Sum(nil)},
		}},
		"escape": {Format: TreeFormat, Entries: []Entry{
			{Name: "../x", Type: TypeFile, Mode: 0o644, Digest: Sum(nil)},
		}},
		"unknown type": {Format: TreeFormat, Entries: []Entry{
			{Name: "a", Type: "socket", Mode: 0o644},
		}},
		"file without digest": {Format: TreeFormat, Entries: []Entry{
			{Name: "a", Type: TypeFile, Mode: 0o644},
		}},
		"symlink without target": {Format: TreeFormat, Entries: []Entry{
			{Name: "a", Type: TypeSymlink, Mode: 0o777},
		}},
		"dir with size": {Format: TreeFormat, Entries: []Entry{
			{Name: "a", Type: TypeDir, Mode: 0o755, Size: 1, Digest: Sum(nil)},
		}},
	}
	for name, tree := range cases {
		if err := tree.Validate(); err == nil {
			t.Errorf("%s: Validate accepted a bad tree", name)
		}
	}
}

func TestFileObjectValidation(t *testing.T) {
	layout := Layout{ChunkSize: 8, SmallFileMax: 4}
	good := &FileObject{Format: FileFormat, Size: 10, Chunks: []Chunk{
		{Digest: Sum([]byte("a")), Size: 8},
		{Digest: Sum([]byte("b")), Size: 2},
	}}
	if err := good.Validate(layout); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	bad := []*FileObject{
		{Format: FileFormat, Size: 10, Chunks: nil},
		{Format: FileFormat, Size: 10, Chunks: []Chunk{{Digest: Sum(nil), Size: 8}, {Digest: Sum(nil), Size: 3}}},
		{Format: FileFormat, Size: 10, Chunks: []Chunk{{Digest: "nope", Size: 10}}},
		{Format: "wsvfs-file/2", Size: 0},
	}
	for i, f := range bad {
		if err := f.Validate(layout); err == nil {
			t.Errorf("case %d: Validate accepted a bad file object", i)
		}
	}
	data, err := good.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	decoded, err := DecodeFileObject(data, layout)
	if err != nil || decoded.Size != good.Size {
		t.Fatalf("DecodeFileObject = %+v, %v", decoded, err)
	}
	if _, err := DecodeFileObject(data, Layout{ChunkSize: 4, SmallFileMax: 4}); err == nil {
		t.Fatal("DecodeFileObject accepted a chunk list that does not match the layout")
	}
}
