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
	"slices"
)

// PackEntry locates one member object inside a pack's data blob.
type PackEntry struct {
	Digest Digest `json:"h"`
	Offset int64  `json:"o"`
	Size   int64  `json:"n"`
}

// Pack carries several small objects in one store object. Member digests are
// unchanged, so trees, file objects and chunk lists still address the same
// content; the snapshot header lists the packs so a reader can resolve them
// without asking the store for each small object separately.
type Pack struct {
	Format  string      `json:"format"`
	Entries []PackEntry `json:"entries"`
	// Data is the concatenated member payload. The wire encoding keeps it raw
	// after a JSON header line so a reader can slice members straight out of
	// the fetched pack object without decoding or copying the payload.
	Data []byte `json:"-"`
}

// packHeader is the JSON line at the start of a pack object.
type packHeader struct {
	Format  string      `json:"format"`
	Entries []PackEntry `json:"entries"`
}

// NewPack assembles a pack from member objects. Entries are ordered by digest
// so the same member set always encodes to the same pack digest.
func NewPack(objects map[Digest][]byte) *Pack {
	digests := make([]Digest, 0, len(objects))
	total := 0
	for d, data := range objects {
		digests = append(digests, d)
		total += len(data)
	}
	slices.SortFunc(digests, func(a, b Digest) int { return cmp.Compare(string(a), string(b)) })
	data := make([]byte, 0, total)
	entries := make([]PackEntry, 0, len(digests))
	for _, d := range digests {
		member := objects[d]
		entries = append(entries, PackEntry{Digest: d, Offset: int64(len(data)), Size: int64(len(member))})
		data = append(data, member...)
	}
	return &Pack{Format: PackFormat, Entries: entries, Data: data}
}

// Validate reports whether the pack is well formed and every member matches
// its digest.
func (p *Pack) Validate() error {
	if p.Format != PackFormat {
		return fmt.Errorf("%w: pack format %q (want %q)", ErrUnsupportedFormat, p.Format, PackFormat)
	}
	if len(p.Entries) == 0 {
		return fmt.Errorf("%w: pack has no entries", ErrCorrupt)
	}
	if len(p.Data) > maxObjectBytes {
		return fmt.Errorf("%w: pack data is %d bytes", ErrCorrupt, len(p.Data))
	}
	var cursor int64
	var previous Digest
	for i, entry := range p.Entries {
		if !entry.Digest.Valid() {
			return fmt.Errorf("%w: pack entry %d has digest %q", ErrCorrupt, i, entry.Digest)
		}
		if i > 0 && entry.Digest <= previous {
			return fmt.Errorf("%w: pack entries are not in canonical order at %q", ErrCorrupt, entry.Digest)
		}
		previous = entry.Digest
		if entry.Offset != cursor {
			return fmt.Errorf("%w: pack entry %d starts at %d, want %d", ErrCorrupt, i, entry.Offset, cursor)
		}
		if entry.Size < 0 || entry.Offset+entry.Size > int64(len(p.Data)) {
			return fmt.Errorf("%w: pack entry %d range [%d,%d) outside %d bytes", ErrCorrupt, i, entry.Offset, entry.Offset+entry.Size, len(p.Data))
		}
		member := p.Data[entry.Offset : entry.Offset+entry.Size]
		if got := Sum(member); got != entry.Digest {
			return fmt.Errorf("%w: pack member %d hashes to %s, want %s", ErrCorrupt, i, got, entry.Digest)
		}
		cursor = entry.Offset + entry.Size
	}
	if cursor != int64(len(p.Data)) {
		return fmt.Errorf("%w: pack entries cover %d of %d bytes", ErrCorrupt, cursor, len(p.Data))
	}
	return nil
}

// Marshal returns the canonical encoding of the pack: one JSON header line
// followed by the raw member payload.
func (p *Pack) Marshal() ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	header, err := json.Marshal(packHeader{Format: p.Format, Entries: p.Entries})
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(header)+1+len(p.Data))
	out = append(out, header...)
	out = append(out, '\n')
	out = append(out, p.Data...)
	return out, nil
}

// PackHeaderLen returns the number of bytes the JSON header line occupies in a
// raw pack object.
func PackHeaderLen(raw []byte) int {
	if i := bytes.IndexByte(raw, '\n'); i >= 0 {
		return i + 1
	}
	return len(raw)
}

// DecodePack decodes and validates one pack object.
func DecodePack(data []byte) (*Pack, error) {
	newline := bytes.IndexByte(data, '\n')
	if newline < 0 {
		return nil, fmt.Errorf("%w: pack object has no header line", ErrCorrupt)
	}
	if newline > 1<<20 {
		return nil, fmt.Errorf("%w: pack header is %d bytes", ErrCorrupt, newline)
	}
	header := packHeader{}
	if err := decodeStrict("pack", data[:newline], &header); err != nil {
		return nil, err
	}
	p := &Pack{Format: header.Format, Entries: header.Entries, Data: data[newline+1:]}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}
