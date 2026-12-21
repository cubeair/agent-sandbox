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

package store

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

func putPack(t *testing.T, store Store, members map[format.Digest][]byte) (format.Digest, []byte) {
	t.Helper()
	pack := format.NewPack(members)
	raw, err := pack.Marshal()
	if err != nil {
		t.Fatalf("Marshal pack: %v", err)
	}
	digest := format.Sum(raw)
	if _, err := store.Put(context.Background(), digest, raw); err != nil {
		t.Fatalf("Put pack: %v", err)
	}
	return digest, raw
}

func TestCacheResolvesPackedMembers(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	alpha := []byte("packed alpha")
	beta := []byte("packed beta payload")
	members := map[format.Digest][]byte{
		format.Sum(alpha): alpha,
		format.Sum(beta):  beta,
	}
	packDigest, raw := putPack(t, memory, members)

	cache, err := OpenCache(CacheOptions{Source: memory, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if err := cache.AddPacks(ctx, []format.Digest{packDigest}); err != nil {
		t.Fatalf("AddPacks: %v", err)
	}
	for digest, want := range members {
		if !cache.IsPacked(digest) {
			t.Fatalf("%s is not reported packed", digest)
		}
		got, fetched, err := cache.Get(ctx, digest)
		if err != nil {
			t.Fatalf("Get member %s: %v", digest, err)
		}
		if fetched {
			t.Fatalf("Get member %s reported a source fetch", digest)
		}
		if string(got) != string(want) {
			t.Fatalf("member %s = %q, want %q", digest, got, want)
		}
	}
	// All members share the single pack fetch.
	stats := cache.Stats()
	if stats.FetchedObjects != 1 || stats.FetchedBytes != int64(len(raw)) {
		t.Fatalf("cache fetched %d objects / %d bytes, want 1 pack / %d bytes",
			stats.FetchedObjects, stats.FetchedBytes, len(raw))
	}
	packData, fetched, err := cache.Get(ctx, packDigest)
	if err != nil || fetched || string(packData) != string(raw) {
		t.Fatalf("Get pack = fetched %v len %d, want cached pack bytes", fetched, len(packData))
	}
	// A second AddPacks is idempotent.
	if err := cache.AddPacks(ctx, []format.Digest{packDigest}); err != nil {
		t.Fatalf("AddPacks again: %v", err)
	}
}

func TestAddPacksRejectsMissingAndNestedPacks(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	member := []byte("member payload")
	packDigest, rawPack := putPack(t, memory, map[format.Digest][]byte{format.Sum(member): member})
	missing := format.Sum([]byte("missing pack"))

	cache, err := OpenCache(CacheOptions{Source: memory, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	if err := cache.AddPacks(ctx, []format.Digest{"short"}); !errors.Is(err, ErrCorruptObject) {
		t.Fatalf("invalid pack digest error = %v, want ErrCorruptObject", err)
	}
	if err := cache.AddPacks(ctx, []format.Digest{missing}); err == nil {
		t.Fatal("AddPacks accepted a pack missing from the store")
	}

	// A pack whose member is itself a pack object must be rejected, and the
	// rejected call must not leave the member registered.
	nested := map[format.Digest][]byte{packDigest: rawPack}
	nestedDigest, _ := putPack(t, memory, nested)
	if err := cache.AddPacks(ctx, []format.Digest{nestedDigest, packDigest}); !errors.Is(err, ErrCorruptObject) {
		t.Fatalf("nested pack error = %v, want ErrCorruptObject", err)
	}
	if cache.IsPacked(packDigest) {
		t.Fatal("rejected AddPacks left the nested pack registered")
	}

	// Registering a single pack that contains a later pack digest is rejected
	// when the later pack arrives, preventing pack cycles.
	if err := cache.AddPacks(ctx, []format.Digest{nestedDigest}); err != nil {
		t.Fatalf("AddPacks nested alone: %v", err)
	}
	if err := cache.AddPacks(ctx, []format.Digest{packDigest}); !errors.Is(err, ErrCorruptObject) {
		t.Fatalf("cycle pack error = %v, want ErrCorruptObject", err)
	}
}

func TestGetRejectsCorruptPackedBytes(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	member := []byte("member payload")
	memberDigest := format.Sum(member)
	packDigest, raw := putPack(t, memory, map[format.Digest][]byte{memberDigest: member})

	// Corrupt a payload byte in the stored pack while keeping the header. The
	// digest check on the pack fetch must surface as corruption.
	corrupt := append([]byte(nil), raw...)
	headerLen := format.PackHeaderLen(corrupt)
	corrupt[len(corrupt)-1] ^= 0xff
	if headerLen >= len(corrupt) {
		t.Fatal("pack has no payload bytes")
	}
	corruptDigest := format.Sum(corrupt)
	if _, err := memory.Put(ctx, corruptDigest, corrupt); err != nil {
		t.Fatalf("Put corrupt pack: %v", err)
	}
	cache, err := OpenCache(CacheOptions{Source: memory, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	defer cache.Close()
	// DecodePack validates the member hash even though the object digest
	// matches the corrupt bytes.
	if err := cache.AddPacks(ctx, []format.Digest{corruptDigest}); !errors.Is(err, ErrCorruptObject) {
		t.Fatalf("AddPacks corrupt error = %v, want ErrCorruptObject", err)
	}
	// Sanity check the original pack still resolves.
	if err := cache.AddPacks(ctx, []format.Digest{packDigest}); err != nil {
		t.Fatalf("AddPacks original: %v", err)
	}
}
