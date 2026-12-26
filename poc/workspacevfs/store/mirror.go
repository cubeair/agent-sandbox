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
	"fmt"
	"os"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

const (
	remoteWriteAttempts = 3
	remoteRetryDelay    = 100 * time.Millisecond
)

// retryRemote retries transient remote CAS failures so one dropped request does
// not fail a snapshot. Errors that cannot heal on retry are returned at once.
func retryRemote(ctx context.Context, op func() error) error {
	delay := remoteRetryDelay
	var err error
	for attempt := 1; attempt <= remoteWriteAttempts; attempt++ {
		if err = op(); err == nil {
			return nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, ErrCorruptObject) || errors.Is(err, format.ErrCorrupt) {
			return err
		}
		if attempt == remoteWriteAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
	return err
}

// FallbackSource reads from Primary and only falls back to Secondary when the
// primary reports ErrNotFound. It lets a pod keep a small local store as its
// write-through copy while reading older objects from a shared remote CAS.
type FallbackSource struct {
	Primary   Source
	Secondary Source
}

// Get returns the object from the primary source, or from the secondary when
// the primary does not have it. Other primary errors are not masked.
func (f *FallbackSource) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	data, err := f.Primary.Get(ctx, d)
	if err == nil {
		return data, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return f.Secondary.Get(ctx, d)
}

// Mirror writes to a local store and a shared remote CAS. New objects and
// snapshot headers are pushed to the remote before the snapshot is reported as
// saved, so another pod that mounts the snapshot ID from the shared CAS sees
// the same tree even though the local stores never share a filesystem.
type Mirror struct {
	Local  *Local
	Remote *HTTPClient
}

// Get reads the local copy first and the remote CAS second.
func (m *Mirror) Get(ctx context.Context, d format.Digest) ([]byte, error) {
	data, err := m.Local.Get(ctx, d)
	if err == nil {
		return data, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return m.Remote.Get(ctx, d)
}

// Put stores the object locally and in the remote CAS. The remote write is
// part of the contract: a snapshot whose objects never reached the shared CAS
// would silently look complete only on the pod that wrote it.
func (m *Mirror) Put(ctx context.Context, d format.Digest, data []byte) (bool, error) {
	created, err := m.Local.Put(ctx, d, data)
	if err != nil {
		return false, err
	}
	remoteCreated := false
	err = retryRemote(ctx, func() error {
		var rerr error
		remoteCreated, rerr = m.Remote.Put(ctx, d, data)
		return rerr
	})
	if err != nil {
		return false, fmt.Errorf("push object %s to remote CAS: %w", d, err)
	}
	return created || remoteCreated, nil
}

// Has checks the local store first, then the remote CAS.
func (m *Mirror) Has(ctx context.Context, d format.Digest) (bool, error) {
	ok, err := m.Local.Has(ctx, d)
	if err != nil || ok {
		return ok, err
	}
	return m.Remote.Has(ctx, d)
}

// HasLocal reports whether the local write cache already holds d without
// asking the remote CAS.
func (m *Mirror) HasLocal(ctx context.Context, d format.Digest) (bool, error) {
	return m.Local.Has(ctx, d)
}

// LoadSnapshot reads the header from the local store and otherwise from the
// remote CAS, which is how a pod with an empty local store opens a snapshot
// saved by another pod.
func (m *Mirror) LoadSnapshot(ctx context.Context, id format.Digest) (*format.Snapshot, error) {
	header, err := m.Local.LoadSnapshot(ctx, id)
	if err == nil {
		return header, nil
	}
	if !errors.Is(err, ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return m.Remote.LoadSnapshot(ctx, id)
}

// SaveSnapshot writes the header locally and uploads it to the remote CAS.
// The remote upload runs even when the local copy already existed, so a retry
// after a failed remote push still converges.
func (m *Mirror) SaveSnapshot(ctx context.Context, snapshot *format.Snapshot, meta SnapshotMeta) (format.Digest, bool, error) {
	id, _, err := m.Local.SaveSnapshot(ctx, snapshot, meta)
	if err != nil {
		return "", false, err
	}
	remoteID, remoteCreated := id, false
	err = retryRemote(ctx, func() error {
		var rerr error
		remoteID, remoteCreated, rerr = m.Remote.SaveSnapshot(ctx, snapshot, meta)
		return rerr
	})
	if err != nil {
		return "", false, fmt.Errorf("push snapshot %s to remote CAS: %w", id, err)
	}
	return remoteID, remoteCreated, nil
}

// ListSnapshots lists the local store's snapshots; the remote HTTP protocol
// does not support listing.
func (m *Mirror) ListSnapshots(ctx context.Context) ([]format.Digest, error) {
	return m.Local.ListSnapshots(ctx)
}

var (
	_ Source        = (*FallbackSource)(nil)
	_ Store         = (*Mirror)(nil)
	_ SnapshotStore = (*Mirror)(nil)
)
