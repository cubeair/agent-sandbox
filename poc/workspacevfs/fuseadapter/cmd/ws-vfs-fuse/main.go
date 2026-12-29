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

// Command ws-vfs-fuse mounts a workspace snapshot through Linux FUSE. It can
// run a process inside that mount, or run as a sandbox sidecar that waits for
// termination and snapshots the overlay. A small unix-socket control endpoint
// lets the workspace driver trigger a snapshot at run boundaries.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

const controlSocketName = "control.sock"

func main() {
	os.Exit(run())
}

func run() int {
	fs := flag.NewFlagSet("ws-vfs-fuse", flag.ContinueOnError)
	storeDir := fs.String("store", "", "object store directory (required)")
	remoteCAS := fs.String("remote-cas", "", "HTTP URL of a shared content-addressed store to read from and push new snapshots to (optional)")
	casListen := fs.String("cas-listen", "", "serve the local store over the HTTP CAS protocol on this address and exit (optional test/helper mode)")
	snapshot := fs.String("snapshot", "", "snapshot ID to serve (required)")
	spool := fs.String("spool", "", "directory for overlay materialization (required)")
	cacheDir := fs.String("cache", "", "persistent read cache directory (optional)")
	compress := fs.Bool("compress", false, "store objects as compressed zstd frames (the store layout stays readable either way)")
	mountpoint := fs.String("mountpoint", "/workspace", "where the VFS is mounted in single-mount mode")
	sessionRoot := fs.String("session-root", "", "mount one VFS workspace per session below this directory; enables session mode")
	readyFile := fs.String("ready-file", "", "write a readiness marker here after mount")
	controlSocket := fs.String("control-socket", "", "unix socket directory for status/snapshot control (optional)")
	snapshotIDFile := fs.String("snapshot-id-file", "", "write the saved snapshot ID here")
	terminationMessageFile := fs.String("termination-message-file", "", "write snapshot result for the kubelet termination log here")
	readOnly := fs.Bool("read-only", false, "refuse every mutation")
	snapshotOnExit := fs.Bool("snapshot-on-exit", false, "save the modified tree as a new snapshot before exit")
	directMount := fs.Bool("direct-mount", false, "mount through /dev/fuse directly without fusermount")
	allowOther := fs.Bool("allow-other", false, "allow other users/containers to access the mount")
	uid := fs.Uint("uid", 0, "uid reported for every entry (default: root)")
	gid := fs.Uint("gid", 0, "gid reported for every entry (default: root)")
	debug := fs.Bool("debug", false, "enable go-fuse request logging")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *storeDir == "" || (*casListen == "" && (*spool == "" || (*sessionRoot == "" && *snapshot == ""))) {
		fs.Usage()
		fmt.Fprintln(os.Stderr, "ws-vfs-fuse: --store and --spool are required, and either --snapshot or --session-root")
		return 2
	}
	if err := os.MkdirAll(*storeDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create store dir: %v\n", err)
		return 1
	}
	local, err := store.OpenLocalWithOptions(*storeDir, store.LocalOptions{Compress: *compress})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: open store: %v\n", err)
		return 1
	}
	if *casListen != "" {
		// Helper mode: expose this store as a shared HTTP CAS so several pods
		// with independent local stores can exchange snapshots.
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: serving store %s as CAS on %s\n", *storeDir, *casListen)
		if err := http.ListenAndServe(*casListen, store.HTTPHandler(local)); err != nil {
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: serve CAS: %v\n", err)
			return 1
		}
		return 0
	}
	var source store.Source = local
	var snapshots store.SnapshotStore = local
	var writes store.Store = local
	if *remoteCAS != "" {
		remote, rerr := store.NewHTTPClient(*remoteCAS, nil)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: remote CAS: %v\n", rerr)
			return 1
		}
		mirror := &store.Mirror{Local: local, Remote: remote}
		source = &store.FallbackSource{Primary: local, Secondary: remote}
		snapshots = mirror
		writes = mirror
	}
	// A disk cache only pays for itself when a miss is a network round trip.
	// With a local store the "source" is a read of the same PVC the cache would
	// write to, so the second copy costs a write and a re-hash per object and
	// buys nothing; the in-process cache still absorbs repeat reads.
	diskCacheDir := *cacheDir
	if *remoteCAS == "" {
		diskCacheDir = ""
	}
	cache, err := store.OpenCache(store.CacheOptions{
		Source:         source,
		MemoryBytes:    64 << 20,
		DiskDir:        diskCacheDir,
		DiskBytes:      512 << 20,
		VerifyDiskRead: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: open cache: %v\n", err)
		return 1
	}
	defer cache.Close()

	if err := os.MkdirAll(*spool, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create spool: %v\n", err)
		return 1
	}
	if *sessionRoot != "" {
		return runSessionMode(context.Background(), sessionFlags{
			storeDir:               *storeDir,
			sessionRoot:            *sessionRoot,
			spool:                  *spool,
			readyFile:              *readyFile,
			controlSocket:          *controlSocket,
			terminationMessageFile: *terminationMessageFile,
			uid:                    uint32(*uid),
			gid:                    uint32(*gid),
			allowOther:             *allowOther,
			directMount:            *directMount,
			readOnly:               *readOnly,
			debug:                  *debug,
		}, snapshots, writes, cache)
	}
	if err := os.MkdirAll(*mountpoint, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create mountpoint: %v\n", err)
		return 1
	}

	volume, err := vfs.Open(context.Background(), vfs.Options{
		Snapshots: snapshots,
		Objects:   cache,
		Writes:    writes,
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
		AllowOther:  *allowOther,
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

	svc := &snapshotService{
		volume:         volume,
		initial:        *snapshot,
		current:        *snapshot,
		snapshotIDFile: *snapshotIDFile,
	}
	control := startControlServer(*controlSocket, svc)
	if control != nil {
		defer control.close()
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

	var saveErr error
	if *snapshotOnExit {
		snapCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		_, saveErr = svc.save(snapCtx)
		cancel()
		if saveErr != nil {
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: save snapshot: %v\n", saveErr)
			if exitCode == 0 {
				exitCode = 1
			}
		}
	}
	if *terminationMessageFile != "" {
		msg := ""
		if saveErr != nil {
			msg = "error=" + saveErr.Error()
		} else if *snapshotOnExit {
			msg = "snapshot=" + svc.snapshot()
		}
		if msg != "" {
			if err := writeTerminationMessage(*terminationMessageFile, msg); err != nil {
				fmt.Fprintf(os.Stderr, "ws-vfs-fuse: write termination message: %v\n", err)
			}
		}
	}
	return exitCode
}

type snapshotService struct {
	volume         *vfs.FS
	initial        string
	snapshotIDFile string

	mu      sync.Mutex
	current string
}

func (s *snapshotService) snapshot() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// save serializes snapshot creation so a control-socket request and exit
// cleanup cannot race and publish two competing IDs for the same state.
func (s *snapshotService) save(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.volume.Snapshot(ctx)
	if err != nil {
		return "", err
	}
	id := result.ID.String()
	s.current = id
	fmt.Fprintf(os.Stderr, "ws-vfs-fuse: saved snapshot %s files=%d dirs=%d symlinks=%d bytes=%d\n",
		id, result.Stats.Files, result.Stats.Dirs, result.Stats.Symlinks, result.Stats.Bytes)
	if s.snapshotIDFile != "" {
		if err := os.MkdirAll(filepath.Dir(s.snapshotIDFile), 0o755); err == nil {
			if err := os.WriteFile(s.snapshotIDFile, []byte(id+"\n"), 0o644); err != nil {
				return id, fmt.Errorf("write snapshot ID: %w", err)
			}
		}
	}
	return id, nil
}

type controlServer struct {
	listener net.Listener
	server   *http.Server
}

func (c *controlServer) close() {
	_ = c.server.Close()
	_ = c.listener.Close()
}

func startControlServer(dir string, svc *snapshotService) *controlServer {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create control dir: %v\n", err)
		return nil
	}
	sock := filepath.Join(dir, controlSocketName)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: listen control socket: %v\n", err)
		return nil
	}
	_ = os.Chmod(sock, 0o600)
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"initial_snapshot": svc.initial,
			"snapshot":         svc.snapshot(),
		})
	})
	mux.HandleFunc("/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		id, err := svc.save(ctx)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error(), "snapshot": svc.snapshot()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"snapshot": id})
	})
	srv := &http.Server{Handler: mux}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: control server: %v\n", err)
		}
	}()
	return &controlServer{listener: ln, server: srv}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeTerminationMessage(path, msg string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(msg+"\n"), 0o644)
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
