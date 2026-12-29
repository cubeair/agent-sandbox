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
	"errors"
	"reflect"
	"strings"
	"testing"
)

func packTestMembers() map[Digest][]byte {
	payloads := [][]byte{[]byte("alpha"), []byte("beta-beta"), {0x00, 0x01, 0x02}}
	members := make(map[Digest][]byte, len(payloads))
	for _, payload := range payloads {
		members[Sum(payload)] = payload
	}
	return members
}

func TestPackRoundTripAndDeterminism(t *testing.T) {
	members := packTestMembers()
	pack := NewPack(members)
	raw, err := pack.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	headerLen := PackHeaderLen(raw)
	if headerLen <= 0 || headerLen >= len(raw) || raw[headerLen-1] != '\n' {
		t.Fatalf("header length = %d for %d raw bytes", headerLen, len(raw))
	}
	decoded, err := DecodePack(raw)
	if err != nil {
		t.Fatalf("DecodePack: %v", err)
	}
	if !reflect.DeepEqual(decoded.Entries, pack.Entries) {
		t.Fatalf("entries = %+v, want %+v", decoded.Entries, pack.Entries)
	}
	if !bytes.Equal(decoded.Data, pack.Data) {
		t.Fatalf("data mismatch after decode")
	}
	for digest, want := range members {
		found := false
		for _, entry := range decoded.Entries {
			if entry.Digest != digest {
				continue
			}
			found = true
			got := raw[headerLen+int(entry.Offset) : headerLen+int(entry.Offset+entry.Size)]
			if !bytes.Equal(got, want) {
				t.Fatalf("member %s = %q, want %q", digest, got, want)
			}
		}
		if !found {
			t.Fatalf("member %s missing from pack", digest)
		}
	}

	// Map iteration order must not change the bytes or the digest.
	reordered := make(map[Digest][]byte, len(members))
	for _, payload := range [][]byte{{0x00, 0x01, 0x02}, []byte("beta-beta"), []byte("alpha")} {
		reordered[Sum(payload)] = payload
	}
	again, err := NewPack(reordered).Marshal()
	if err != nil {
		t.Fatalf("Marshal reordered: %v", err)
	}
	if !bytes.Equal(raw, again) {
		t.Fatal("pack encoding depends on map iteration order")
	}
}

func TestPackRejectsMalformedInput(t *testing.T) {
	valid := NewPack(packTestMembers())
	raw, err := valid.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := DecodePack(nil); err == nil {
		t.Fatal("DecodePack accepted an empty object")
	}
	if _, err := DecodePack([]byte("no newline here")); err == nil {
		t.Fatal("DecodePack accepted a pack without a header line")
	}
	if _, err := DecodePack([]byte("{not json}\n")); err == nil {
		t.Fatal("DecodePack accepted invalid header JSON")
	}
	if _, err := DecodePack([]byte(`{"format":"wsvfs-pack/1","entries":[],"future":true}` + "\n")); err == nil {
		t.Fatal("DecodePack accepted an unknown header field")
	}

	cases := map[string]func(p *Pack){
		"empty":  func(p *Pack) { p.Entries = nil; p.Data = nil },
		"format": func(p *Pack) { p.Format = "wsvfs-pack/9" },
		"order": func(p *Pack) {
			p.Entries[0], p.Entries[1] = p.Entries[1], p.Entries[0]
		},
		"offset-gap": func(p *Pack) { p.Entries[1].Offset++ },
		"size-overflow": func(p *Pack) {
			p.Entries[len(p.Entries)-1].Size++
		},
		"hash": func(p *Pack) {
			p.Data = append([]byte(nil), p.Data...)
			p.Data[len(p.Data)-1] ^= 0xff
		},
		"trailing": func(p *Pack) { p.Data = append(append([]byte(nil), p.Data...), 0) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			decoded, err := DecodePack(raw)
			if err != nil {
				t.Fatalf("DecodePack valid: %v", err)
			}
			mutate(decoded)
			if _, err := decoded.Marshal(); err == nil {
				t.Fatal("Mutate+Marshal accepted a malformed pack")
			}
		})
	}
}

func TestSnapshotV2PackList(t *testing.T) {
	root, err := NewTree(nil).Digest()
	if err != nil {
		t.Fatalf("tree digest: %v", err)
	}
	packA := Digest(strings.Repeat("a", 64))
	packB := Digest(strings.Repeat("b", 64))
	base := Snapshot{
		Format:       SnapshotFormatV2,
		ChunkSize:    8,
		SmallFileMax: 4,
		Compression:  CompressionNone,
		Root:         root,
		Packs:        []Digest{packA, packB},
	}
	data, err := base.Marshal()
	if err != nil {
		t.Fatalf("Marshal v2: %v", err)
	}
	decoded, err := DecodeSnapshot(data)
	if err != nil {
		t.Fatalf("DecodeSnapshot v2: %v", err)
	}
	if !reflect.DeepEqual(decoded.Packs, base.Packs) {
		t.Fatalf("packs = %v, want %v", decoded.Packs, base.Packs)
	}

	unsorted := base
	unsorted.Packs = []Digest{packB, packA}
	if _, err := unsorted.Marshal(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("unsorted packs error = %v, want ErrCorrupt", err)
	}
	duplicate := base
	duplicate.Packs = []Digest{packA, packA}
	if _, err := duplicate.Marshal(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("duplicate packs error = %v, want ErrCorrupt", err)
	}
	badDigest := base
	badDigest.Packs = []Digest{"not-a-digest"}
	if _, err := badDigest.Marshal(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad pack digest error = %v, want ErrCorrupt", err)
	}
	v1WithPacks := base
	v1WithPacks.Format = SnapshotFormat
	if _, err := v1WithPacks.Marshal(); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("v1 with packs error = %v, want ErrUnsupportedFormat", err)
	}
	noPacks := base
	noPacks.Packs = nil
	if _, err := noPacks.Marshal(); err != nil {
		t.Fatalf("v2 without packs rejected: %v", err)
	}
}
