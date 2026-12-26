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
	"net/http/httptest"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

func TestHTTPClientStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	backend, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	server := httptest.NewServer(HTTPHandler(backend))
	defer server.Close()
	client, err := NewHTTPClient(server.URL, server.Client())
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	data := []byte("content-addressed object")
	d := format.Sum(data)
	has, err := client.Has(ctx, d)
	if err != nil || has {
		t.Fatalf("Has before put = %v, %v; want false, nil", has, err)
	}
	if _, err := client.Get(ctx, d); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v, want ErrNotFound", err)
	}
	created, err := client.Put(ctx, d, data)
	if err != nil || !created {
		t.Fatalf("Put = %v, %v; want true, nil", created, err)
	}
	created, err = client.Put(ctx, d, data)
	if err != nil || created {
		t.Fatalf("second Put = %v, %v; want false, nil", created, err)
	}
	got, err := client.Get(ctx, d)
	if err != nil || string(got) != string(data) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if has, err := client.Has(ctx, d); err != nil || !has {
		t.Fatalf("Has after put = %v, %v; want true, nil", has, err)
	}
	// A digest that does not match the bytes must be refused by the server.
	wrong := format.Sum([]byte("other"))
	if _, err := client.Put(ctx, wrong, data); err == nil {
		t.Fatal("Put under the wrong digest succeeded")
	}
}

func TestHTTPSnapshotRoundTrip(t *testing.T) {
	ctx := context.Background()
	backend, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	server := httptest.NewServer(HTTPHandler(backend))
	defer server.Close()
	client, err := NewHTTPClient(server.URL, server.Client())
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	snapshot := &format.Snapshot{
		Format:       format.SnapshotFormat,
		ChunkSize:    format.DefaultChunkSize,
		SmallFileMax: format.DefaultSmallFileMax,
		Compression:  format.CompressionNone,
		Root:         format.Sum([]byte("root")),
		Stats:        format.Stats{Dirs: 1},
	}
	id, created, err := client.SaveSnapshot(ctx, snapshot, SnapshotMeta{})
	if err != nil || !created {
		t.Fatalf("SaveSnapshot = %v, %v; want created", created, err)
	}
	loaded, err := client.LoadSnapshot(ctx, id)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if loaded.Root != snapshot.Root {
		t.Fatalf("loaded root = %s, want %s", loaded.Root, snapshot.Root)
	}
	if _, err := client.LoadSnapshot(ctx, format.Sum([]byte("missing"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadSnapshot missing = %v, want ErrNotFound", err)
	}
}
