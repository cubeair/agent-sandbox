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
	"net/http/httptest"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

func digestOf(data []byte) format.Digest {
	return format.Sum(data)
}

func TestMirrorPushesAndFallsBackToRemote(t *testing.T) {
	ctx := context.Background()
	shared, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open shared: %v", err)
	}
	srv := httptest.NewServer(HTTPHandler(shared))
	defer srv.Close()
	remote, err := NewHTTPClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	podA, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open podA: %v", err)
	}
	mirrorA := &Mirror{Local: podA, Remote: remote}
	payload := []byte("CAS-FROM-POD-A")
	sum := digestOf(payload)
	if _, err := mirrorA.Put(ctx, sum, payload); err != nil {
		t.Fatalf("mirror put: %v", err)
	}
	if ok, err := shared.Has(ctx, sum); err != nil || !ok {
		t.Fatalf("shared store missing pushed object: ok=%v err=%v", ok, err)
	}

	snapshot := &format.Snapshot{
		Format:       format.SnapshotFormat,
		ChunkSize:    1 << 20,
		SmallFileMax: 4096,
		Compression:  format.CompressionNone,
		Root:         sum,
	}
	if _, created, err := mirrorA.SaveSnapshot(ctx, snapshot, SnapshotMeta{Source: "test"}); err != nil || !created {
		t.Fatalf("mirror save snapshot: created=%v err=%v", created, err)
	}
	id, err := snapshot.ID()
	if err != nil {
		t.Fatalf("snapshot id: %v", err)
	}
	if _, err := shared.LoadSnapshot(ctx, id); err != nil {
		t.Fatalf("shared store missing pushed header: %v", err)
	}

	// A second pod with an empty local store reads both from the shared CAS.
	podB, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open podB: %v", err)
	}
	mirrorB := &Mirror{Local: podB, Remote: remote}
	if _, err := mirrorB.LoadSnapshot(ctx, id); err != nil {
		t.Fatalf("podB load snapshot from remote: %v", err)
	}
	got, err := mirrorB.Get(ctx, sum)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("podB get from remote = %q, %v", got, err)
	}
}

func TestFallbackSourceOnlyHidesNotFound(t *testing.T) {
	ctx := context.Background()
	empty, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open empty: %v", err)
	}
	shared, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open shared: %v", err)
	}
	payload := []byte("REMOTE-ONLY")
	sum := digestOf(payload)
	if _, err := shared.Put(ctx, sum, payload); err != nil {
		t.Fatalf("put: %v", err)
	}
	src := &FallbackSource{Primary: empty, Secondary: shared}
	got, err := src.Get(ctx, sum)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("fallback get = %q, %v", got, err)
	}
}
