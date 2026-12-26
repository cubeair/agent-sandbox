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
	"sync"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
)

// inflight collapses concurrent fetches of the same digest into one. A session
// that opens the same file from several goroutines, or a prefetcher that races
// a foreground read, then costs one source fetch instead of one per reader.
type inflight struct {
	mu    sync.Mutex
	calls map[format.Digest]*call
}

// call is one in-progress fetch.
type call struct {
	done    chan struct{}
	data    []byte
	fetched bool
	err     error
}

func newInflight() *inflight {
	return &inflight{calls: make(map[format.Digest]*call)}
}

// do runs fetch for d unless a fetch for d is already running, in which case it
// waits for that one. Only the goroutine that ran fetch reports fetched=true;
// a waiter did not itself pull bytes from the source.
//
// A waiter returns early when its own context is cancelled, but the fetch keeps
// running for the others: cancelling one reader must not fail the rest.
func (f *inflight) do(ctx context.Context, d format.Digest, fetch func(context.Context) ([]byte, bool, error)) ([]byte, bool, error) {
	f.mu.Lock()
	if existing, ok := f.calls[d]; ok {
		f.mu.Unlock()
		select {
		case <-existing.done:
			return existing.data, false, existing.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	current := &call{done: make(chan struct{})}
	f.calls[d] = current
	f.mu.Unlock()

	current.data, current.fetched, current.err = fetch(ctx)

	f.mu.Lock()
	delete(f.calls, d)
	f.mu.Unlock()
	close(current.done)
	return current.data, current.fetched, current.err
}
