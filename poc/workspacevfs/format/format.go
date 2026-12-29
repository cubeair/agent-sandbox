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

// Package format defines the on-disk objects of the workspace virtual file
// layer: an immutable snapshot header, a tree object per directory, a file
// object per distinct content, and content-addressed chunks.
//
// Every object is content addressed by the SHA-256 of its canonical JSON or of
// its raw bytes. Encoding is deterministic, so packing the same tree twice
// produces byte-identical objects and the same snapshot ID. Decoding rejects
// unknown fields and unknown format versions instead of guessing at their
// layout; a store written by a newer version fails loudly rather than silently
// returning wrong data.
package format

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// SnapshotFormat is the v1 header. It stays readable so snapshots written
	// before packs existed keep their IDs and bytes.
	SnapshotFormat = "wsvfs-snapshot/1"

	// SnapshotFormatV2 is the header this package writes. It may list pack
	// objects that carry small tree/file/chunk objects, which removes one store
	// round trip per small object.
	SnapshotFormatV2 = "wsvfs-snapshot/2"

	// PackFormat is the value of Pack.Format.
	PackFormat = "wsvfs-pack/1"

	// TreeFormat is the value of Tree.Format.
	TreeFormat = "wsvfs-tree/1"

	// FileFormat is the value of FileObject.Format.
	FileFormat = "wsvfs-file/1"

	// CompressionNone means chunks are stored verbatim. Random access needs
	// offsets that do not depend on earlier bytes, so a compressed chunk would
	// have to be decompressed whole anyway. Store-level compressed frames are
	// not recorded here: the encoding is self-describing per object, so a
	// snapshot keeps its ID whether it lands in a plain or a compressing store.
	CompressionNone = "none"

	// DefaultChunkSize slices files larger than DefaultSmallFileMax.
	DefaultChunkSize int64 = 1 << 20

	// DefaultSmallFileMax keeps ordinary workspace files in a single chunk, so
	// deduplication matches by content regardless of the read offset.
	DefaultSmallFileMax int64 = 64 << 10

	// MaxChunkSize bounds a configured chunk size. A larger chunk trades
	// latency for a single small read against cache pressure.
	MaxChunkSize int64 = 64 << 20

	// DefaultPackObjectMax is the largest object a snapshot copies into a pack.
	// Trees, file objects and ordinary small-file chunks sit below it; large
	// chunks stay standalone so they can be fetched without unpacking a pack.
	DefaultPackObjectMax int64 = 8 << 10

	// DefaultPackTargetBytes bounds the raw member bytes collected into one
	// pack before the writer starts another one.
	DefaultPackTargetBytes int64 = 2 << 20

	// maxObjectBytes bounds a decoded tree or file object. A directory with
	// millions of entries is not a workspace, and refusing it keeps a corrupt
	// length from turning into an allocation.
	maxObjectBytes = 64 << 20
)

// Errors returned by this package and by the layers above it. Callers match
// them with errors.Is.
var (
	// ErrUnsupportedFormat means the object was written by a different format
	// version. The store is not read further.
	ErrUnsupportedFormat = errors.New("unsupported format version")

	// ErrCorrupt means an object failed validation: a bad digest, an
	// inconsistent size, a path that cannot exist in a tree, or a chunk list
	// that does not add up.
	ErrCorrupt = errors.New("corrupt object")

	// ErrInvalidPath means a tree entry name or a caller supplied path is not a
	// clean relative path inside the virtual tree.
	ErrInvalidPath = errors.New("invalid path")
)

// Digest is the lowercase hex SHA-256 of an object's canonical bytes. It is the
// object's address in the store, so two objects with the same digest are the
// same object.
type Digest string

// Sum returns the digest of b.
func Sum(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest(hex.EncodeToString(sum[:]))
}

// ParseDigest validates s as a lowercase hex SHA-256 digest.
func ParseDigest(s string) (Digest, error) {
	if len(s) != 2*sha256.Size {
		return "", fmt.Errorf("%w: digest %q is not %d hex characters", ErrCorrupt, s, 2*sha256.Size)
	}
	if strings.ToLower(s) != s {
		return "", fmt.Errorf("%w: digest %q is not lowercase", ErrCorrupt, s)
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", fmt.Errorf("%w: digest %q: %v", ErrCorrupt, s, err)
	}
	return Digest(s), nil
}

// Valid reports whether d is a well formed digest.
func (d Digest) Valid() bool {
	_, err := ParseDigest(string(d))
	return err == nil
}

// String returns the hex form.
func (d Digest) String() string { return string(d) }

// Short returns the first n hex characters, for logs and file names.
func (d Digest) Short(n int) string {
	s := string(d)
	if n > len(s) {
		n = len(s)
	}
	return s[:n]
}
