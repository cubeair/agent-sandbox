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
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Entry types. They are strings in the JSON so that a tree stays readable with
// jq and so that an unknown type is rejected instead of mapped to a zero value.
const (
	TypeFile    = "file"
	TypeDir     = "dir"
	TypeSymlink = "symlink"
)

// Stats summarizes the contents of a snapshot. The numbers describe the tree,
// not the store: Bytes is the logical size of all regular files.
type Stats struct {
	Files      int   `json:"files"`
	Dirs       int   `json:"dirs"`
	Symlinks   int   `json:"symlinks"`
	Bytes      int64 `json:"bytes"`
	Chunks     int   `json:"chunks"`
	ChunkBytes int64 `json:"chunkBytes"`
}

// Add folds another subtree's counts into s. The chunk counts are not summed
// because they count unique objects, which a caller computes once over the
// whole tree.
func (s *Stats) Add(other Stats) {
	s.Files += other.Files
	s.Dirs += other.Dirs
	s.Symlinks += other.Symlinks
	s.Bytes += other.Bytes
}

// Snapshot is the immutable header of a snapshot. Its canonical encoding is
// hashed to produce the snapshot ID, so fields must never be added in a way
// that changes the encoding of an existing snapshot: a new shape gets a new
// SnapshotFormat.
type Snapshot struct {
	Format       string   `json:"format"`
	ChunkSize    int64    `json:"chunkSize"`
	SmallFileMax int64    `json:"smallFileMax"`
	Compression  string   `json:"compression"`
	Root         Digest   `json:"root"`
	Stats        Stats    `json:"stats"`
	Packs        []Digest `json:"packs,omitempty"`
}

// Layout returns the chunking rules the snapshot was written with.
func (s *Snapshot) Layout() Layout {
	return Layout{ChunkSize: s.ChunkSize, SmallFileMax: s.SmallFileMax}
}

// ID returns the content address of the snapshot.
func (s *Snapshot) ID() (Digest, error) {
	data, err := s.Marshal()
	if err != nil {
		return "", err
	}
	return Sum(data), nil
}

// Marshal returns the canonical encoding of the snapshot.
func (s *Snapshot) Marshal() ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(s)
}

// Validate reports whether the header describes a snapshot this package can
// read.
func (s *Snapshot) Validate() error {
	switch s.Format {
	case SnapshotFormat:
		if len(s.Packs) > 0 {
			return fmt.Errorf("%w: snapshot format %q cannot list packs", ErrUnsupportedFormat, s.Format)
		}
	case SnapshotFormatV2:
		var previous Digest
		for i, pack := range s.Packs {
			if !pack.Valid() {
				return fmt.Errorf("%w: snapshot pack digest %q", ErrCorrupt, pack)
			}
			if i > 0 && pack <= previous {
				return fmt.Errorf("%w: snapshot packs are not in canonical order at %q", ErrCorrupt, pack)
			}
			previous = pack
		}
	default:
		return fmt.Errorf("%w: snapshot format %q (want %q or %q)", ErrUnsupportedFormat, s.Format, SnapshotFormat, SnapshotFormatV2)
	}
	if s.Compression != CompressionNone {
		return fmt.Errorf("%w: compression %q (want %q)", ErrUnsupportedFormat, s.Compression, CompressionNone)
	}
	if err := s.Layout().Validate(); err != nil {
		return err
	}
	if !s.Root.Valid() {
		return fmt.Errorf("%w: snapshot root digest %q", ErrCorrupt, s.Root)
	}
	if s.Stats.Files < 0 || s.Stats.Dirs < 0 || s.Stats.Symlinks < 0 || s.Stats.Bytes < 0 || s.Stats.Chunks < 0 || s.Stats.ChunkBytes < 0 {
		return fmt.Errorf("%w: snapshot stats are negative: %+v", ErrCorrupt, s.Stats)
	}
	return nil
}

// Entry is one directory entry. A file entry carries the digest of its file
// object, a dir entry the digest of its tree object, and a symlink entry the
// link target.
type Entry struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Mode      uint32 `json:"mode"`
	Size      int64  `json:"size,omitempty"`
	ModTimeNs int64  `json:"mtimeNs"`
	Digest    Digest `json:"digest,omitempty"`
	Target    string `json:"target,omitempty"`
}

// Tree is the object of one directory. Entries are sorted by name so the
// encoding, and therefore the digest, is deterministic.
type Tree struct {
	Format  string  `json:"format"`
	Entries []Entry `json:"entries"`
}

// NewTree returns a tree object with its entries in canonical order.
func NewTree(entries []Entry) *Tree {
	sorted := make([]Entry, len(entries))
	copy(sorted, entries)
	slices.SortFunc(sorted, func(a, b Entry) int { return cmp.Compare(a.Name, b.Name) })
	return &Tree{Format: TreeFormat, Entries: sorted}
}

// Digest returns the object address of the tree.
func (t *Tree) Digest() (Digest, error) {
	data, err := t.Marshal()
	if err != nil {
		return "", err
	}
	return Sum(data), nil
}

// Marshal returns the canonical encoding of the tree object.
func (t *Tree) Marshal() ([]byte, error) {
	return json.Marshal(t)
}

// Validate reports whether the tree object is well formed.
func (t *Tree) Validate() error {
	if t.Format != TreeFormat {
		return fmt.Errorf("%w: tree format %q (want %q)", ErrUnsupportedFormat, t.Format, TreeFormat)
	}
	var previous string
	for i, e := range t.Entries {
		if err := e.Validate(); err != nil {
			return fmt.Errorf("tree entry %d: %w", i, err)
		}
		if i > 0 && e.Name <= previous {
			return fmt.Errorf("%w: tree entries are not in canonical order at %q", ErrCorrupt, e.Name)
		}
		previous = e.Name
	}
	return nil
}

// Validate reports whether one directory entry is consistent.
func (e *Entry) Validate() error {
	if err := ValidateName(e.Name); err != nil {
		return err
	}
	if e.Mode > 0o777 {
		return fmt.Errorf("%w: entry %q has mode %#o outside 0777", ErrCorrupt, e.Name, e.Mode)
	}
	if e.Size < 0 {
		return fmt.Errorf("%w: entry %q has negative size %d", ErrCorrupt, e.Name, e.Size)
	}
	switch e.Type {
	case TypeFile:
		if !e.Digest.Valid() {
			return fmt.Errorf("%w: file entry %q has digest %q", ErrCorrupt, e.Name, e.Digest)
		}
		if e.Target != "" {
			return fmt.Errorf("%w: file entry %q has a symlink target", ErrCorrupt, e.Name)
		}
	case TypeDir:
		if !e.Digest.Valid() {
			return fmt.Errorf("%w: dir entry %q has digest %q", ErrCorrupt, e.Name, e.Digest)
		}
		if e.Size != 0 || e.Target != "" {
			return fmt.Errorf("%w: dir entry %q carries file fields", ErrCorrupt, e.Name)
		}
	case TypeSymlink:
		if e.Target == "" {
			return fmt.Errorf("%w: symlink entry %q has no target", ErrCorrupt, e.Name)
		}
		if strings.ContainsRune(e.Target, 0) {
			return fmt.Errorf("%w: symlink entry %q has a NUL in its target", ErrCorrupt, e.Name)
		}
		if e.Digest != "" || e.Size != 0 {
			return fmt.Errorf("%w: symlink entry %q carries file fields", ErrCorrupt, e.Name)
		}
	default:
		return fmt.Errorf("%w: entry %q has unknown type %q", ErrCorrupt, e.Name, e.Type)
	}
	return nil
}

// ValidateName reports whether name can appear as a directory entry.
//
// A name is a single path element: it cannot be empty, cannot be "." or "..",
// cannot contain a separator, and cannot contain a NUL. Building a tree from
// such names makes traversal outside the virtual root impossible unless a
// symlink says so, which path resolution then rejects.
func ValidateName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: empty entry name", ErrInvalidPath)
	case name == "." || name == "..":
		return fmt.Errorf("%w: entry name %q is a directory reference", ErrInvalidPath, name)
	case strings.ContainsAny(name, "/\\"):
		return fmt.Errorf("%w: entry name %q contains a separator", ErrInvalidPath, name)
	case strings.ContainsRune(name, 0):
		return fmt.Errorf("%w: entry name %q contains NUL", ErrInvalidPath, name)
	}
	return nil
}

// Chunk is one content block of a file object.
type Chunk struct {
	Digest Digest `json:"h"`
	Size   int64  `json:"n"`
}

// FileObject describes the content of one file. It carries no mode or mtime:
// those belong to the directory entry, so two files with the same bytes share
// one object even when their permissions differ.
type FileObject struct {
	Format string  `json:"format"`
	Size   int64   `json:"size"`
	Chunks []Chunk `json:"chunks"`
}

// Digest returns the object address of the file object.
func (f *FileObject) Digest() (Digest, error) {
	data, err := json.Marshal(f)
	if err != nil {
		return "", fmt.Errorf("encode file object: %w", err)
	}
	return Sum(data), nil
}

// Marshal returns the canonical encoding of the file object.
func (f *FileObject) Marshal() ([]byte, error) {
	return json.Marshal(f)
}

// Validate reports whether the chunk list matches size under layout.
func (f *FileObject) Validate(layout Layout) error {
	if f.Format != FileFormat {
		return fmt.Errorf("%w: file format %q (want %q)", ErrUnsupportedFormat, f.Format, FileFormat)
	}
	if f.Size < 0 {
		return fmt.Errorf("%w: file object has negative size %d", ErrCorrupt, f.Size)
	}
	if err := layout.Validate(); err != nil {
		return err
	}
	want := layout.ChunkCount(f.Size)
	if len(f.Chunks) != want {
		return fmt.Errorf("%w: file of %d bytes has %d chunks, layout says %d", ErrCorrupt, f.Size, len(f.Chunks), want)
	}
	var total int64
	for i, c := range f.Chunks {
		if !c.Digest.Valid() {
			return fmt.Errorf("%w: chunk %d has digest %q", ErrCorrupt, i, c.Digest)
		}
		if want := layout.ChunkLength(f.Size, i); c.Size != want {
			return fmt.Errorf("%w: chunk %d of a %d byte file is %d bytes, layout says %d", ErrCorrupt, i, f.Size, c.Size, want)
		}
		total += c.Size
	}
	if total != f.Size {
		return fmt.Errorf("%w: file object chunks add up to %d, size is %d", ErrCorrupt, total, f.Size)
	}
	return nil
}

// DecodeSnapshot decodes and validates a snapshot header.
func DecodeSnapshot(data []byte) (*Snapshot, error) {
	s := &Snapshot{}
	if err := decodeStrict("snapshot", data, s); err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// DecodeTree decodes and validates a tree object.
func DecodeTree(data []byte) (*Tree, error) {
	t := &Tree{}
	if err := decodeStrict("tree", data, t); err != nil {
		return nil, err
	}
	if err := t.Validate(); err != nil {
		return nil, err
	}
	return t, nil
}

// DecodeFileObject decodes and validates a file object against layout.
func DecodeFileObject(data []byte, layout Layout) (*FileObject, error) {
	f := &FileObject{}
	if err := decodeStrict("file object", data, f); err != nil {
		return nil, err
	}
	if err := f.Validate(layout); err != nil {
		return nil, err
	}
	return f, nil
}

// decodeStrict decodes one JSON object, refusing unknown fields so a store
// written by a newer version cannot be read with fields silently dropped.
func decodeStrict(what string, data []byte, into any) error {
	if len(data) > maxObjectBytes {
		return fmt.Errorf("%w: %s object is %d bytes", ErrCorrupt, what, len(data))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("decode %s: %w", what, err)
	}
	// A second value after the object means the file was appended to, which a
	// content-addressed object never should be.
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("%w: %s object has trailing data", ErrCorrupt, what)
	}
	return nil
}
