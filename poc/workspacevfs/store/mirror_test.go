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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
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

func TestMirrorRetriesTransientRemoteFailure(t *testing.T) {
	ctx := context.Background()
	shared, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open shared: %v", err)
	}
	inner := HTTPHandler(shared)
	var objectPuts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && objectPuts.Add(1) <= 2 {
			http.Error(w, "transient", http.StatusServiceUnavailable)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	remote, err := NewHTTPClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	local, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open local: %v", err)
	}
	mirror := &Mirror{Local: local, Remote: remote}
	payload := []byte("RETRY-CONVERGES")
	sum := digestOf(payload)
	if _, err := mirror.Put(ctx, sum, payload); err != nil {
		t.Fatalf("mirror put should succeed after retries: %v", err)
	}
	if ok, err := shared.Has(ctx, sum); err != nil || !ok {
		t.Fatalf("shared store missing object after retry: ok=%v err=%v", ok, err)
	}
	if got := objectPuts.Load(); got != 3 {
		t.Fatalf("object PUT attempts = %d, want 3 (2 transient failures + 1 success)", got)
	}
}

func TestMirrorReportsPersistentRemoteFailureAndRetryConverges(t *testing.T) {
	ctx := context.Background()
	shared, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open shared: %v", err)
	}
	inner := HTTPHandler(shared)
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() && (r.Method == http.MethodPut || r.Method == http.MethodGet) {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	remote, err := NewHTTPClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	local, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open local: %v", err)
	}
	mirror := &Mirror{Local: local, Remote: remote}

	payload := []byte("PERSISTENT-FAILURE")
	sum := digestOf(payload)
	if _, err := mirror.Put(ctx, sum, payload); err == nil {
		t.Fatal("mirror put must fail while remote CAS is down")
	}
	// The object stays in the local write cache, so the next attempt only has
	// to heal the remote half and still converges.
	if ok, err := local.Has(ctx, sum); err != nil || !ok {
		t.Fatalf("local copy lost during failed remote push: ok=%v err=%v", ok, err)
	}
	snapshot := &format.Snapshot{
		Format:       format.SnapshotFormat,
		ChunkSize:    1 << 20,
		SmallFileMax: 4096,
		Compression:  format.CompressionNone,
		Root:         sum,
	}
	if _, _, err := mirror.SaveSnapshot(ctx, snapshot, SnapshotMeta{Source: "test"}); err == nil {
		t.Fatal("mirror save snapshot must fail while remote CAS is down")
	}
	id, err := snapshot.ID()
	if err != nil {
		t.Fatalf("snapshot id: %v", err)
	}

	fail.Store(false)
	if _, err := mirror.Put(ctx, sum, payload); err != nil {
		t.Fatalf("retry put after recovery: %v", err)
	}
	if _, _, err := mirror.SaveSnapshot(ctx, snapshot, SnapshotMeta{Source: "test"}); err != nil {
		t.Fatalf("retry save snapshot after recovery: %v", err)
	}
	if ok, err := shared.Has(ctx, sum); err != nil || !ok {
		t.Fatalf("shared store missing object after recovery: ok=%v err=%v", ok, err)
	}
	if _, err := shared.LoadSnapshot(ctx, id); err != nil {
		t.Fatalf("shared store missing snapshot header after recovery: %v", err)
	}
}

func TestMirrorSnapshotHeaderMissingReportsNotFound(t *testing.T) {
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
	local, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("open local: %v", err)
	}
	mirror := &Mirror{Local: local, Remote: remote}
	missing := format.Digest("0000000000000000000000000000000000000000000000000000000000000000")
	if _, err := mirror.LoadSnapshot(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing snapshot error = %v, want ErrNotFound", err)
	}
	if ok, err := mirror.Has(ctx, missing); err != nil || ok {
		t.Fatalf("has missing object = %v, %v; want false, nil", ok, err)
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
