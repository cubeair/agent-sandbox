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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// maxRemoteObjectBytes bounds one remote object read. Chunks are at most
// MaxChunkSize and metadata objects are far smaller, so a larger body is a
// broken server rather than a valid object.
const maxRemoteObjectBytes = format.MaxChunkSize + 1<<20

// HTTPHandler serves a Local store over HTTP as a content-addressed remote.
//
//	GET/HEAD /objects/{digest}   read or check one object
//	PUT      /objects/{digest}   store one object (digest verified by the store)
//	GET/PUT  /snapshots/{id}     read or store a snapshot header
//	GET      /healthz            liveness
func HTTPHandler(local *Local) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /objects/{digest}", func(w http.ResponseWriter, r *http.Request) {
		d, ok := parseRemoteDigest(w, r.PathValue("digest"))
		if !ok {
			return
		}
		data, err := local.Get(r.Context(), d)
		if err != nil {
			writeRemoteError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("HEAD /objects/{digest}", func(w http.ResponseWriter, r *http.Request) {
		d, ok := parseRemoteDigest(w, r.PathValue("digest"))
		if !ok {
			return
		}
		has, err := local.Has(r.Context(), d)
		if err != nil {
			writeRemoteError(w, err)
			return
		}
		if !has {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("PUT /objects/{digest}", func(w http.ResponseWriter, r *http.Request) {
		d, ok := parseRemoteDigest(w, r.PathValue("digest"))
		if !ok {
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, maxRemoteObjectBytes+1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if int64(len(data)) > maxRemoteObjectBytes {
			http.Error(w, "object too large", http.StatusRequestEntityTooLarge)
			return
		}
		created, err := local.Put(r.Context(), d, data)
		if err != nil {
			writeRemoteError(w, err)
			return
		}
		if created {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /snapshots/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseRemoteDigest(w, r.PathValue("id"))
		if !ok {
			return
		}
		header, err := local.LoadSnapshot(r.Context(), id)
		if err != nil {
			writeRemoteError(w, err)
			return
		}
		data, err := header.Marshal()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(data)
	})
	mux.HandleFunc("PUT /snapshots/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseRemoteDigest(w, r.PathValue("id"))
		if !ok {
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		header, err := format.DecodeSnapshot(data)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got, err := header.ID()
		if err != nil || got != id {
			http.Error(w, "snapshot header does not match its ID", http.StatusBadRequest)
			return
		}
		_, created, err := local.SaveSnapshot(r.Context(), header, SnapshotMeta{Source: "remote push"})
		if err != nil {
			writeRemoteError(w, err)
			return
		}
		if created {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func parseRemoteDigest(w http.ResponseWriter, raw string) (format.Digest, bool) {
	d, err := format.ParseDigest(raw)
	if err != nil {
		http.Error(w, "invalid digest", http.StatusBadRequest)
		return "", false
	}
	return d, true
}

func writeRemoteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrCorruptObject), errors.Is(err, format.ErrCorrupt), errors.Is(err, format.ErrUnsupportedFormat):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, ErrNoSpace):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// HTTPClient talks to an HTTPHandler. It implements Store and SnapshotStore, so
// a mount can read chunks on demand from a remote CAS and a sync command can
// push or pull whole snapshots through it.
type HTTPClient struct {
	base   string
	client *http.Client
}

// NewHTTPClient returns a client for the handler served at baseURL.
func NewHTTPClient(baseURL string, client *http.Client) (*HTTPClient, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid remote CAS URL %q", baseURL)
	}
	if client == nil {
		// Bound one remote request so a stuck CAS cannot hang a snapshot forever.
		client = &http.Client{Timeout: 60 * time.Second}
	}
	return &HTTPClient{base: strings.TrimRight(baseURL, "/"), client: client}, nil
}

// Get fetches and verifies one object.
func (c *HTTPClient) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/objects/"+string(d), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get remote object %s: %w", d, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, d)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("get remote object %s: status %d: %s", d, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteObjectBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read remote object %s: %w", d, err)
	}
	if int64(len(data)) > maxRemoteObjectBytes {
		return nil, fmt.Errorf("%w: remote object %s exceeds size limit", ErrCorruptObject, d)
	}
	if got := format.Sum(data); got != d {
		return nil, fmt.Errorf("%w: remote source returned %s for %s", ErrCorruptObject, got, d)
	}
	return data, nil
}

// Put uploads one object.
func (c *HTTPClient) Put(ctx context.Context, d format.Digest, data []byte) (bool, error) {
	if got := format.Sum(data); got != d {
		return false, fmt.Errorf("%w: refusing to upload %s under %s", ErrCorruptObject, got, d)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.base+"/objects/"+string(d), bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("put remote object %s: %w", d, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
		return true, nil
	case http.StatusOK:
		return false, nil
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, fmt.Errorf("put remote object %s: status %d: %s", d, resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// Has checks whether the remote holds d.
func (c *HTTPClient) Has(ctx context.Context, d format.Digest) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.base+"/objects/"+string(d), nil)
	if err != nil {
		return false, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("head remote object %s: %w", d, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("head remote object %s: status %d", d, resp.StatusCode)
	}
}

// LoadSnapshot fetches one snapshot header.
func (c *HTTPClient) LoadSnapshot(ctx context.Context, id format.Digest) (*format.Snapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/snapshots/"+string(id), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get remote snapshot %s: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: snapshot %s", ErrNotFound, id)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get remote snapshot %s: status %d", id, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	header, err := format.DecodeSnapshot(data)
	if err != nil {
		return nil, err
	}
	return header, nil
}

// SaveSnapshot uploads one snapshot header.
func (c *HTTPClient) SaveSnapshot(ctx context.Context, snapshot *format.Snapshot, _ SnapshotMeta) (format.Digest, bool, error) {
	id, err := snapshot.ID()
	if err != nil {
		return "", false, err
	}
	data, err := snapshot.Marshal()
	if err != nil {
		return "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.base+"/snapshots/"+string(id), bytes.NewReader(data))
	if err != nil {
		return "", false, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("put remote snapshot %s: %w", id, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
		return id, true, nil
	case http.StatusOK:
		return id, false, nil
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", false, fmt.Errorf("put remote snapshot %s: status %d: %s", id, resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// ListSnapshots is not supported by the minimal HTTP protocol; sync addresses
// snapshots by ID rather than enumerating them.
func (c *HTTPClient) ListSnapshots(_ context.Context) ([]format.Digest, error) {
	return nil, errors.New("remote snapshot listing is not supported")
}
