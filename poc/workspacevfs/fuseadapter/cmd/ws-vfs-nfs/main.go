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

// Command ws-vfs-nfs serves a workspace snapshot over NFSv3 on loopback and
// prints the mount command a client should run.
//
// It is the macOS entry point: the client needs no kernel extension. The
// server binds one loopback port for both the mount and the NFS program, so no
// portmapper or rpcbind is involved.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter"
	nfs "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/nfs"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-nfs: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	storeDir := flag.String("store", "", "object store directory (required)")
	snapshot := flag.String("snapshot", "", "snapshot ID to serve (required)")
	spool := flag.String("spool", "", "directory for materialized files (default: a temporary directory)")
	cacheDir := flag.String("cache", "", "persistent read cache directory (optional)")
	addr := flag.String("addr", nfs.DefaultAddr, "loopback listen address")
	uid := flag.Uint("uid", 0, "uid reported for every entry (default: this process's)")
	gid := flag.Uint("gid", 0, "gid reported for every entry (default: this process's)")
	readOnly := flag.Bool("read-only", false, "refuse every mutation")
	caseFold := flag.Bool("case-fold", false, "resolve missing names case-insensitively for a case-insensitive client volume")
	snapshotOnExit := flag.Bool("snapshot-on-exit", false, "write the modified tree as a new snapshot when the server stops")
	handleLimit := flag.Int("handle-limit", nfs.DefaultHandleLimit, "opaque handle cache size")
	mountpoint := flag.String("mountpoint", "/Volumes/wsvfs", "where the client mounts the export")
	flag.Parse()

	if *storeDir == "" || *snapshot == "" {
		flag.Usage()
		return fmt.Errorf("--store and --snapshot are required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	local, err := store.OpenLocal(*storeDir)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{
		Source:      local,
		MemoryBytes: 64 << 20,
		DiskDir:     *cacheDir,
		DiskBytes:   512 << 20,
	})
	if err != nil {
		return err
	}
	defer cache.Close()

	volume, err := vfs.Open(ctx, vfs.Options{
		Snapshots: local,
		Objects:   cache,
		Writes:    local,
		ID:        format.Digest(*snapshot),
		SpoolDir:  *spool,
		ReadOnly:  *readOnly,
	})
	if err != nil {
		return err
	}
	defer volume.Close()

	server, err := nfs.Serve(ctx, nfs.Config{
		Provider:    fuseadapter.NewCoreProvider(volume, *spool),
		SpoolDir:    *spool,
		ReadOnly:    *readOnly,
		CaseFold:    *caseFold,
		UID:         uint32(*uid),
		GID:         uint32(*gid),
		HandleLimit: *handleLimit,
		Addr:        *addr,
	})
	if err != nil {
		return err
	}

	fmt.Printf("NFSv3 listening on %s (snapshot %s)\n\n", server.Addr(), *snapshot)
	fmt.Printf("Mount on macOS:\n  %s\n\n", nfs.DarwinMountCommand(server.Port(), *mountpoint))
	fmt.Printf("Mount on a privileged Linux host (verification only):\n  %s\n\n", nfs.LinuxMountCommand(server.Port(), *mountpoint))
	fmt.Print(nfs.MountHelp)
	fmt.Println("\nPress Ctrl-C to stop the server.")

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if *snapshotOnExit {
		snapshotCtx, cancelSnapshot := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancelSnapshot()
		result, err := volume.Snapshot(snapshotCtx)
		if err != nil {
			return err
		}
		fmt.Printf("Saved snapshot %s (files=%d dirs=%d symlinks=%d bytes=%d)\n",
			result.ID, result.Stats.Files, result.Stats.Dirs, result.Stats.Symlinks, result.Stats.Bytes)
	}
	return nil
}
