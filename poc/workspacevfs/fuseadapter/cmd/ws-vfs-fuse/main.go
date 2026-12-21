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

// Command ws-vfs-fuse mounts a workspace snapshot through Linux FUSE and can
// run a process inside that mount. It is the sandbox-side workspace runtime
// used by the k3d integration proof: mount before the workload starts, unmount
// and save the overlay as a new snapshot when it ends.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

func main() {
	os.Exit(run())
}

func run() int {
	fs := flag.NewFlagSet("ws-vfs-fuse", flag.ContinueOnError)
	storeDir := fs.String("store", "", "object store directory (required)")
	snapshot := fs.String("snapshot", "", "snapshot ID to serve (required)")
	spool := fs.String("spool", "", "directory for overlay materialization (required)")
	cacheDir := fs.String("cache", "", "persistent read cache directory (optional)")
	mountpoint := fs.String("mountpoint", "/workspace", "where the VFS is mounted")
	readyFile := fs.String("ready-file", "", "write a readiness marker here after mount")
	snapshotIDFile := fs.String("snapshot-id-file", "", "write the saved snapshot ID here")
	readOnly := fs.Bool("read-only", false, "refuse every mutation")
	snapshotOnExit := fs.Bool("snapshot-on-exit", false, "save the modified tree as a new snapshot before exit")
	directMount := fs.Bool("direct-mount", false, "mount through /dev/fuse directly without fusermount")
	uid := fs.Uint("uid", 0, "uid reported for every entry (default: this process's)")
	gid := fs.Uint("gid", 0, "gid reported for every entry (default: this process's)")
	debug := fs.Bool("debug", false, "enable go-fuse request logging")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *storeDir == "" || *snapshot == "" || *spool == "" {
		fs.Usage()
		fmt.Fprintln(os.Stderr, "ws-vfs-fuse: --store, --snapshot, and --spool are required")
		return 2
	}

	local, err := store.OpenLocal(*storeDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: open store: %v\n", err)
		return 1
	}
	cache, err := store.OpenCache(store.CacheOptions{
		Source:      local,
		MemoryBytes: 64 << 20,
		DiskDir:     *cacheDir,
		DiskBytes:   512 << 20,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: open cache: %v\n", err)
		return 1
	}
	defer cache.Close()

	if err := os.MkdirAll(*mountpoint, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create mountpoint: %v\n", err)
		return 1
	}
	if err := os.MkdirAll(*spool, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create spool: %v\n", err)
		return 1
	}

	volume, err := vfs.Open(context.Background(), vfs.Options{
		Snapshots: local,
		Objects:   cache,
		Writes:    local,
		ID:        format.Digest(*snapshot),
		SpoolDir:  *spool,
		ReadOnly:  *readOnly,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: open volume: %v\n", err)
		return 1
	}
	defer volume.Close()

	adapter, err := fuseadapter.New(fuseadapter.Config{
		Provider:    fuseadapter.NewCoreProvider(volume, *spool),
		Mountpoint:  *mountpoint,
		SpoolDir:    *spool,
		UID:         uint32(*uid),
		GID:         uint32(*gid),
		ReadOnly:    *readOnly,
		DirectMount: *directMount,
		Debug:       *debug,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create adapter: %v\n", err)
		return 1
	}
	if err := adapter.Mount(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: mount %s: %v\n", *mountpoint, err)
		return 1
	}
	if *readyFile != "" {
		if err := os.MkdirAll(filepath.Dir(*readyFile), 0o755); err == nil {
			if err := os.WriteFile(*readyFile, []byte(*snapshot+"\n"), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "ws-vfs-fuse: write ready file: %v\n", err)
			}
		}
	}
	fmt.Fprintf(os.Stderr, "ws-vfs-fuse: mounted snapshot %s at %s\n", *snapshot, *mountpoint)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	exitCode := 0
	if args := fs.Args(); len(args) > 0 {
		exitCode = runChild(ctx, *mountpoint, *snapshot, args)
	} else {
		<-ctx.Done()
	}

	if err := adapter.Unmount(); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: unmount: %v\n", err)
		if exitCode == 0 {
			exitCode = 1
		}
	} else if srv := adapter.Server(); srv != nil {
		done := make(chan struct{})
		go func() {
			srv.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			fmt.Fprintln(os.Stderr, "ws-vfs-fuse: timed out waiting for FUSE server to stop")
		}
	}

	if *snapshotOnExit {
		snapCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		result, err := volume.Snapshot(snapCtx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: save snapshot: %v\n", err)
			if exitCode == 0 {
				exitCode = 1
			}
		} else {
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: saved snapshot %s files=%d dirs=%d symlinks=%d bytes=%d\n",
				result.ID, result.Stats.Files, result.Stats.Dirs, result.Stats.Symlinks, result.Stats.Bytes)
			if *snapshotIDFile != "" {
				if err := os.WriteFile(*snapshotIDFile, []byte(result.ID+"\n"), 0o644); err != nil {
					fmt.Fprintf(os.Stderr, "ws-vfs-fuse: write snapshot ID: %v\n", err)
					if exitCode == 0 {
						exitCode = 1
					}
				}
			}
		}
	}
	return exitCode
}

// runChild starts the workload inside the mounted filesystem and forwards
// termination so the overlay can be snapshotted before the container exits.
func runChild(ctx context.Context, mountpoint, snapshot string, args []string) int {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Env = append(os.Environ(),
		"WSVFS_WORKSPACE="+mountpoint,
		"WSVFS_SNAPSHOT="+snapshot,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: start %q: %v\n", args[0], err)
		return 1
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()

	var err error
	select {
	case err = <-wait:
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case err = <-wait:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			err = <-wait
		}
	}
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() >= 0 {
			return exitErr.ExitCode()
		}
		return 1
	}
	fmt.Fprintf(os.Stderr, "ws-vfs-fuse: child failed: %v\n", err)
	return 1
}
