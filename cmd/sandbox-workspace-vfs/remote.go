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
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// runServe exposes a local store over HTTP as a remote CAS.
func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	storeDir := fs.String("store", envDefault("WS_VFS_STORE"), "object store directory (env WS_VFS_STORE)")
	listen := fs.String("listen", "127.0.0.1:9787", "address to listen on")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *storeDir == "" {
		return errors.New("--store (or WS_VFS_STORE) is required")
	}
	local, err := store.OpenLocal(*storeDir)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", *listen, err)
	}
	server := &http.Server{Handler: store.HTTPHandler(local), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	fmt.Printf("serving store %s on http://%s\n", *storeDir, ln.Addr().String())
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// runPush uploads one snapshot incrementally to a remote CAS.
func runPush(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	remoteURL := fs.String("remote", envDefault("WS_VFS_REMOTE"), "remote CAS base URL (env WS_VFS_REMOTE)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(true); err != nil {
		return err
	}
	if *remoteURL == "" {
		return errors.New("--remote (or WS_VFS_REMOTE) is required")
	}
	id, err := globals.snapshotID()
	if err != nil {
		return err
	}
	local, err := store.OpenLocal(globals.store)
	if err != nil {
		return err
	}
	remote, err := store.NewHTTPClient(*remoteURL, nil)
	if err != nil {
		return err
	}
	result, err := vfs.Push(ctx, local, local, remote, remote, id)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(result)
	}
	fmt.Printf("pushed %s: objects=%d transferred=%d (%d bytes) reused=%d duration=%s\n",
		result.Snapshot, result.Objects, result.TransferredObjects, result.TransferredBytes, result.ReusedObjects, result.Duration.Round(time.Millisecond))
	return nil
}

// runPull downloads a snapshot and its missing objects from a remote CAS.
func runPull(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	remoteURL := fs.String("remote", envDefault("WS_VFS_REMOTE"), "remote CAS base URL (env WS_VFS_REMOTE)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(true); err != nil {
		return err
	}
	if *remoteURL == "" {
		return errors.New("--remote (or WS_VFS_REMOTE) is required")
	}
	id, err := globals.snapshotID()
	if err != nil {
		return err
	}
	local, err := store.OpenLocal(globals.store)
	if err != nil {
		return err
	}
	remote, err := store.NewHTTPClient(*remoteURL, nil)
	if err != nil {
		return err
	}
	result, err := vfs.Pull(ctx, local, local, remote, remote, id)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(result)
	}
	fmt.Printf("pulled %s: objects=%d transferred=%d (%d bytes) reused=%d duration=%s\n",
		result.Snapshot, result.Objects, result.TransferredObjects, result.TransferredBytes, result.ReusedObjects, result.Duration.Round(time.Millisecond))
	return nil
}

// runGC sweeps snapshots and objects not reachable from the kept snapshots.
func runGC(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	storeDir := fs.String("store", envDefault("WS_VFS_STORE"), "object store directory (env WS_VFS_STORE)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	var keep stringList
	fs.Var(&keep, "keep", "snapshot ID to keep; repeatable and required")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *storeDir == "" {
		return errors.New("--store (or WS_VFS_STORE) is required")
	}
	ids := make([]format.Digest, 0, len(keep))
	for _, raw := range keep {
		id := format.Digest(raw)
		if !id.Valid() {
			return fmt.Errorf("snapshot %q is not a SHA-256 digest", raw)
		}
		ids = append(ids, id)
	}
	local, err := store.OpenLocal(*storeDir)
	if err != nil {
		return err
	}
	result, err := local.GC(ctx, ids)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(result)
	}
	fmt.Printf("gc: keptSnapshots=%d removedSnapshots=%d keptObjects=%d removedObjects=%d freedBytes=%d\n",
		result.KeptSnapshots, result.RemovedSnapshots, result.KeptObjects, result.RemovedObjects, result.FreedBytes)
	return nil
}
