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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/bench"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// runSession replays one trace through the virtual file system.
func runSession(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("session", flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	tracePath := fs.String("trace", "", "trace file to replay (required)")
	mode := fs.String("mode", "off", "policy mode: off, dry-run, or auto")
	spool := fs.String("spool", "", "spool directory for writes (default: a temporary directory)")
	work := fs.String("work", envDefault("WS_VFS_WORK"), "scratch directory for the spool")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "persistent cache quota in bytes")
	memoryBytes := fs.Int64("memory-bytes", 128<<20, "in-process cache size")
	sessionID := fs.String("session", "", "session ID recorded in the journal (default: generated)")
	bundle := fs.Bool("bundle", false, "load directory metadata in bundles")
	bundleBytes := fs.Int64("bundle-bytes", 0, "cap one bundle in bytes (default 512 KiB)")
	asJSON := fs.Bool("json", false, "print the metrics as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(true); err != nil {
		return err
	}
	if *tracePath == "" {
		return fmt.Errorf("--trace is required")
	}
	policyMode, err := parseMode(*mode)
	if err != nil {
		return err
	}
	id, err := globals.snapshotID()
	if err != nil {
		return err
	}
	local, err := store.OpenLocal(globals.store)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{
		Source:         local,
		MemoryBytes:    *memoryBytes,
		DiskDir:        globals.cache,
		DiskBytes:      *cacheBytes,
		VerifyDiskRead: true,
	})
	if err != nil {
		return err
	}
	defer cache.Close()

	if *spool == "" {
		dir, err := scratchDir(*work, "wsvfs-session-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		*spool = dir
	}
	slot := &observerSlot{}
	volume, err := vfs.Open(ctx, vfs.Options{
		Snapshots:   local,
		Objects:     cache,
		Writes:      local,
		ID:          id,
		SpoolDir:    *spool,
		Observer:    slot,
		BundleTree:  *bundle,
		BundleBytes: *bundleBytes,
	})
	if err != nil {
		return err
	}
	defer volume.Close()
	if *sessionID == "" {
		*sessionID = fmt.Sprintf("session-%d", time.Now().UnixNano())
	}
	session, err := access.Start(ctx, access.Config{
		Mode:        policyMode,
		StateDir:    globals.state,
		WorkspaceID: filepath.Base(*spool),
		SessionID:   *sessionID,
		SnapshotID:  string(id),
		BudgetBytes: *cacheBytes / 4,
	}, coreOf(volume))
	if err != nil {
		return err
	}
	slot.set(session)

	ops, err := bench.ReadTrace(*tracePath)
	if err != nil {
		return err
	}
	readErrors, reads, err := replayTrace(ctx, volume, ops)
	if err != nil {
		return err
	}
	metrics, err := session.Close(ctx)
	if err != nil {
		return err
	}
	stats := cache.Stats()
	metrics.BytesFetched = stats.FetchedBytes
	if *asJSON {
		return printJSON(metrics)
	}
	fmt.Print(metrics.String())
	fmt.Printf("\n")
	fmt.Printf("read_errors=%d\n", readErrors)
	fmt.Printf("cache: l1_hits=%d l2_hits=%d misses=%d evictions=%d corrupt=%d\n",
		stats.L1Hits, stats.L2Hits, stats.Misses, stats.Evictions, stats.CorruptRecovered)
	fmt.Printf("ops_replayed=%d reads=%d\n", len(ops), reads)
	if bundleStats := volume.BundleStats(); bundleStats.Objects > 0 {
		fmt.Printf("bundle: batches=%d objects=%d bytes=%d\n", bundleStats.Batches, bundleStats.Objects, bundleStats.Bytes)
	}
	if journal := session.JournalPath(); journal != "" {
		fmt.Printf("journal=%s\n", journal)
	}
	return nil
}

// replayTrace runs trace operations against a volume, keeping handles open the
// way an agent does.
func replayTrace(ctx context.Context, volume *vfs.FS, ops []bench.Op) (int64, int64, error) {
	var readErrors, reads int64
	open := make(map[string]*vfs.Handle)
	defer func() {
		for _, handle := range open {
			handle.Close()
		}
	}()
	for _, op := range ops {
		switch op.Op {
		case "read", "readat":
			handle, ok := open[op.Path]
			if !ok {
				opened, err := volume.Open(ctx, op.Path, os.O_RDONLY, 0)
				if err != nil {
					readErrors++
					continue
				}
				open[op.Path] = opened
				handle = opened
			}
			buf := make([]byte, op.Length)
			if _, err := handle.ReadAt(buf, op.Offset); err != nil && !errors.Is(err, os.ErrClosed) {
				readErrors++
				continue
			}
			reads++
		case "list":
			if _, err := volume.ReadDir(ctx, op.Path); err != nil {
				readErrors++
			}
		case "stat":
			if _, err := volume.Stat(ctx, op.Path); err != nil {
				readErrors++
			}
		}
	}
	return readErrors, reads, nil
}

// parseMode maps a flag value to a policy mode.
func parseMode(value string) (access.Mode, error) {
	switch value {
	case string(access.ModeOff), "":
		return access.ModeOff, nil
	case string(access.ModeDryRun):
		return access.ModeDryRun, nil
	case string(access.ModeAuto):
		return access.ModeAuto, nil
	default:
		return "", fmt.Errorf("unknown mode %q", value)
	}
}

// coreOf adapts the volume to the policy interface.
func coreOf(volume *vfs.FS) access.Core {
	return fsCore{volume}
}

// fsCore adapts the typed lookup to the string hash the model stores.
type fsCore struct {
	*vfs.FS
}

// Lookup returns the size and content hash of a path.
func (c fsCore) Lookup(path string) (int64, string, bool) {
	size, digest, ok := c.FS.Lookup(path)
	return size, digest.String(), ok
}

// observerSlot lets the volume be opened before the session exists.
type observerSlot struct {
	inner vfs.Observer
}

// Observe forwards to the session.
func (s *observerSlot) Observe(ev vfs.Event) {
	if s.inner != nil {
		s.inner.Observe(ev)
	}
}

// set attaches the session.
func (s *observerSlot) set(observer vfs.Observer) { s.inner = observer }
