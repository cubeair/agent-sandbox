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
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// sessionFlags is the parsed subset of command-line flags session mode uses.
type sessionFlags struct {
	storeDir               string
	sessionRoot            string
	spool                  string
	readyFile              string
	controlSocket          string
	terminationMessageFile string
	uid                    uint32
	gid                    uint32
	allowOther             bool
	directMount            bool
	readOnly               bool
	debug                  bool
}

// runSessionMode serves per-session mounts until the process is signalled.
// It never mounts anything before a session asks for it, so a warm pod can
// start without knowing which snapshot it will host.
func runSessionMode(_ context.Context, f sessionFlags, snapshots store.SnapshotStore, writes store.Store, cache *store.Cache) int {
	if err := os.MkdirAll(f.sessionRoot, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create session root: %v\n", err)
		return 1
	}
	mgr := newSessionManager(sessionOptions{
		root:       f.sessionRoot,
		spool:      f.spool,
		uid:        f.uid,
		gid:        f.gid,
		allowOther: f.allowOther,
		direct:     f.directMount,
		debug:      f.debug,
		readOnly:   f.readOnly,
		snapshots:  snapshots,
		writes:     writes,
		cache:      cache,
	})
	control := startSessionControlServer(f.controlSocket, mgr)
	if control != nil {
		defer control.close()
	}
	if f.readyFile != "" {
		if err := os.MkdirAll(filepath.Dir(f.readyFile), 0o755); err == nil {
			if err := os.WriteFile(f.readyFile, []byte("session-mode\n"), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "ws-vfs-fuse: write ready file: %v\n", err)
			}
		}
	}
	fmt.Fprintf(os.Stderr, "ws-vfs-fuse: session mode root=%s store=%s\n", f.sessionRoot, f.storeDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	mgr.shutdown()
	if f.terminationMessageFile != "" {
		_ = writeTerminationMessage(f.terminationMessageFile, "completed=session-mode")
	}
	return 0
}

// sessionOptions carries the process-wide settings a session mount borrows.
type sessionOptions struct {
	root       string
	spool      string
	uid        uint32
	gid        uint32
	allowOther bool
	direct     bool
	debug      bool
	readOnly   bool
	snapshots  store.SnapshotStore
	writes     store.Store
	cache      *store.Cache
}

// sessionMount is one mounted session workspace.
type sessionMount struct {
	id       string
	path     string
	volume   *vfs.FS
	adapter  *fuseadapter.Adapter
	snapshot string
	spoolDir string
	// token is the capability issued by the chamber client at mount time; every
	// later snapshot/unmount for this session must present it so a process
	// sharing the pod uid cannot operate on another session's mount.
	token string

	mu sync.Mutex // serializes snapshots and unmount of this session
	// closed is set once unmount starts tearing the session down; snapshots
	// that win the lock before it see false and finish first, later ones fail.
	closed bool
}

// errSessionForbidden reports a control request that lacks the session token.
var errSessionForbidden = errors.New("invalid session token")

// validSessionToken accepts the client-generated capability: 32–128 lowercase
// hex chars (16–64 bytes).
func validSessionToken(token string) bool {
	if len(token) < 32 || len(token) > 128 {
		return false
	}
	for _, r := range token {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			continue
		}
		return false
	}
	return true
}

func sessionTokenMatches(stored, provided string) bool {
	if stored == "" || provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(provided)) == 1
}

// sessionManager mounts a VFS workspace per session below root. The sidecar
// runs this in session mode so a Chamber pod can host several sessions whose
// workspaces and snapshots stay independent; it replaces the single-mount
// sandbox mode used for one-shot jobs.
type sessionManager struct {
	opts sessionOptions

	mu       sync.Mutex
	sessions map[string]*sessionMount

	emptyMu sync.Mutex
	emptyID string
}

func newSessionManager(opts sessionOptions) *sessionManager {
	return &sessionManager{opts: opts, sessions: map[string]*sessionMount{}}
}

// validateSessionID mirrors the Chamber identifier rule: a session ID is one
// path atom, so it can never escape the session root.
func validateSessionID(id string) error {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return errors.New("invalid session_id")
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return errors.New("invalid session_id")
	}
	return nil
}

// emptySnapshot returns the snapshot ID of an empty tree, creating it in the
// store once. A session with no checkpoint starts from this base. Only success
// is cached: a build that fails (for example because the first caller's context
// was cancelled) must be retried by the next mount.
func (m *sessionManager) emptySnapshot(ctx context.Context) (string, error) {
	m.emptyMu.Lock()
	defer m.emptyMu.Unlock()
	if m.emptyID != "" {
		return m.emptyID, nil
	}
	dir, err := os.MkdirTemp(m.opts.spool, ".empty-session-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	result, err := vfs.Build(ctx, m.opts.snapshots, m.opts.writes, dir, vfs.BuildOptions{
		Source: "empty session workspace",
	})
	if err != nil {
		return "", err
	}
	m.emptyID = result.ID.String()
	fmt.Fprintf(os.Stderr, "ws-vfs-fuse: empty session snapshot %s\n", m.emptyID)
	return m.emptyID, nil
}

// resolveMountPath picks the directory a session is mounted at. The default is
// <root>/<session_id>; a warm slot asks for its pre-created slot directory
// under the same root instead, so the provider that already boots there sees
// the session workspace at its own cwd.
func (m *sessionManager) resolveMountPath(sessionID, mountPath string) (string, error) {
	base, err := filepath.Abs(m.opts.root)
	if err != nil {
		return "", err
	}
	if mountPath == "" {
		return filepath.Join(base, sessionID), nil
	}
	abs, err := filepath.Abs(mountPath)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(base, abs)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("mount path %q is outside session root %s", mountPath, base)
	}
	return abs, nil
}

// mount attaches a session workspace at <root>/<session_id> (or at mountPath
// when the session adopted a warm slot). If the session is already mounted
// with the requested snapshot at the same path the call is a no-op; remounting
// with another snapshot or path unmounts the old volume first, which is what a
// released and recreated session needs.
func (m *sessionManager) mount(ctx context.Context, sessionID, snapshot, mountPath, token string) (string, error) {
	if err := validateSessionID(sessionID); err != nil {
		return "", err
	}
	if !validSessionToken(token) {
		return "", errSessionForbidden
	}
	// Check the existing session's capability before touching the snapshot store,
	// so a foreign token is refused without side effects.
	m.mu.Lock()
	if existing, ok := m.sessions[sessionID]; ok && !sessionTokenMatches(existing.token, token) {
		m.mu.Unlock()
		return "", errSessionForbidden
	}
	m.mu.Unlock()
	if snapshot == "" {
		empty, err := m.emptySnapshot(ctx)
		if err != nil {
			return "", err
		}
		snapshot = empty
	}
	if !format.Digest(snapshot).Valid() {
		return "", fmt.Errorf("invalid snapshot id %q", snapshot)
	}
	path, err := m.resolveMountPath(sessionID, mountPath)
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	existing, ok := m.sessions[sessionID]
	if ok {
		if !sessionTokenMatches(existing.token, token) {
			m.mu.Unlock()
			return "", errSessionForbidden
		}
		if existing.snapshot == snapshot && existing.path == path {
			m.mu.Unlock()
			return snapshot, nil
		}
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	if ok {
		if err := unmountSession(existing); err != nil {
			return "", err
		}
	}

	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", fmt.Errorf("create session workspace %s: %w", path, err)
	}
	// Every session owns its spool directory so unmounting removes only that
	// session's materialized files and two tenants never share scratch paths.
	spoolDir, err := os.MkdirTemp(m.opts.spool, "session-")
	if err != nil {
		return "", fmt.Errorf("create session spool: %w", err)
	}
	if err := os.Chmod(spoolDir, 0o700); err != nil {
		_ = os.RemoveAll(spoolDir)
		return "", fmt.Errorf("chmod session spool: %w", err)
	}
	cleanupSpool := true
	defer func() {
		if cleanupSpool {
			_ = os.RemoveAll(spoolDir)
		}
	}()
	volume, err := vfs.Open(ctx, vfs.Options{
		Snapshots:    m.opts.snapshots,
		Objects:      m.opts.cache,
		Writes:       m.opts.writes,
		ID:           format.Digest(snapshot),
		SpoolDir:     spoolDir,
		ReadOnly:     m.opts.readOnly,
		SnapshotSkip: snapshotSkip,
	})
	if err != nil {
		return "", fmt.Errorf("open snapshot %s: %w", snapshot, err)
	}
	adapter, err := fuseadapter.New(fuseadapter.Config{
		Provider:    fuseadapter.NewCoreProvider(volume, spoolDir),
		Mountpoint:  path,
		SpoolDir:    spoolDir,
		UID:         m.opts.uid,
		GID:         m.opts.gid,
		ReadOnly:    m.opts.readOnly,
		AllowOther:  m.opts.allowOther,
		DirectMount: m.opts.direct,
		Debug:       m.opts.debug,
	})
	if err != nil {
		_ = volume.Close()
		return "", fmt.Errorf("create adapter: %w", err)
	}
	if err := adapter.Mount(ctx); err != nil {
		_ = volume.Close()
		return "", fmt.Errorf("mount snapshot %s at %s: %w", snapshot, path, err)
	}

	m.mu.Lock()
	if raced, ok := m.sessions[sessionID]; ok {
		// Read the winner's fields under the lock: snapshot() updates
		// raced.snapshot under the same lock.
		racedToken, racedSnapshot := raced.token, raced.snapshot
		m.mu.Unlock()
		// Another mount request won the race; drop this duplicate volume.
		_ = adapter.Unmount()
		_ = volume.Close()
		if !sessionTokenMatches(racedToken, token) {
			return "", errSessionForbidden
		}
		if racedSnapshot == snapshot {
			return snapshot, nil
		}
		return "", fmt.Errorf("session %s was concurrently mounted with snapshot %s", sessionID, racedSnapshot)
	}
	m.sessions[sessionID] = &sessionMount{id: sessionID, path: path, volume: volume, adapter: adapter, snapshot: snapshot, token: token, spoolDir: spoolDir}
	cleanupSpool = false
	m.mu.Unlock()
	fmt.Fprintf(os.Stderr, "ws-vfs-fuse: session %s mounted snapshot %s at %s\n", sessionID, snapshot, path)
	return snapshot, nil
}

// snapshot commits the session workspace as a new immutable snapshot and, when
// the tree changed, reports the file-level diff against the previous snapshot.
// The diff lets the caller derive per-turn artifacts without a separate
// version-control layer inside the mounted workspace.
func (m *sessionManager) snapshot(ctx context.Context, sessionID, token string, keepBase bool) (string, []vfs.FileChange, error) {
	session, err := m.authorizedSession(sessionID, token)
	if err != nil {
		return "", nil, err
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return "", nil, fmt.Errorf("session %s is unmounted", sessionID)
	}
	// Read the base after taking the session lock: a snapshot that waited here
	// already advanced it, so the diff covers exactly this turn.
	m.mu.Lock()
	base := session.snapshot
	m.mu.Unlock()
	result, err := session.volume.Snapshot(ctx)
	if err != nil {
		return "", nil, err
	}
	id := result.ID.String()
	changes := []vfs.FileChange{}
	if base != "" && base != id && format.Digest(base).Valid() {
		diff, derr := vfs.DiffFiles(ctx, m.opts.snapshots, m.opts.cache, format.Digest(base), result.ID)
		if derr != nil {
			// The snapshot is already committed and the volume has advanced its
			// base, so failing the call would hide a valid ID and leave the next
			// diff stuck on the same broken base. Report no changes instead.
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: warning: session %s diff %s..%s failed: %v\n", sessionID, base, id, derr)
		} else if diff != nil {
			changes = diff
		}
	}
	if !keepBase {
		m.mu.Lock()
		session.snapshot = id
		m.mu.Unlock()
	}
	fmt.Fprintf(os.Stderr, "ws-vfs-fuse: session %s saved snapshot %s files=%d dirs=%d bytes=%d changes=%d keep_base=%t duration_ms=%.1f\n",
		sessionID, id, result.Stats.Files, result.Stats.Dirs, result.Stats.Bytes, len(changes), keepBase,
		float64(result.Duration.Microseconds())/1000.0)
	return id, changes, nil
}

// unmount detaches a session and closes its volume. The directory itself is
// kept because it is the mountpoint the workload path points at. The token
// check and removal happen under one lock so a stale token can never detach a
// session that was remounted with a different capability.
func (m *sessionManager) unmount(sessionID, token string) error {
	m.mu.Lock()
	session := m.sessions[sessionID]
	if session == nil || !sessionTokenMatches(session.token, token) {
		m.mu.Unlock()
		return errSessionForbidden
	}
	delete(m.sessions, sessionID)
	m.mu.Unlock()
	return unmountSession(session)
}

// unmountSession marks the session closed and releases its resources while
// holding the session lock, so a snapshot already in flight finishes before the
// volume is closed and a later snapshot fails cleanly instead of racing close.
func unmountSession(session *sessionMount) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return nil
	}
	session.closed = true
	err := session.adapter.Unmount()
	if srv := session.adapter.Server(); srv != nil {
		done := make(chan struct{})
		go func() {
			srv.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: warning: session %s timed out waiting for FUSE server to stop\n", session.id)
		}
	}
	closeErr := session.volume.Close()
	if session.spoolDir != "" {
		_ = os.RemoveAll(session.spoolDir)
	}
	if err != nil {
		return err
	}
	return closeErr
}

// shutdown detaches every mounted session.
func (m *sessionManager) shutdown() {
	m.mu.Lock()
	sessions := make([]*sessionMount, 0, len(m.sessions))
	for id, session := range m.sessions {
		sessions = append(sessions, session)
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].id < sessions[j].id })
	for _, session := range sessions {
		_ = unmountSession(session)
	}
}

func (m *sessionManager) status() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.sessions))
	for id, session := range m.sessions {
		out[id] = session.snapshot
	}
	return out
}

type sessionRequest struct {
	SessionID string `json:"session_id"`
	Snapshot  string `json:"snapshot,omitempty"`
	MountPath string `json:"mount_path,omitempty"`
	Token     string `json:"token,omitempty"`
	// KeepBase keeps the diff baseline unchanged (used by best-effort snapshots
	// of failed turns so their files still show up as changes next collect).
	KeepBase bool `json:"keep_base,omitempty"`
}

// authorizedSession looks up a mounted session and verifies its token under
// one manager lock, so a request authorized for one mount cannot act on a
// replacement mounted later with a different token.
func (m *sessionManager) authorizedSession(sessionID, token string) (*sessionMount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[sessionID]
	if session == nil || !sessionTokenMatches(session.token, token) {
		return nil, errSessionForbidden
	}
	return session, nil
}

// authorize checks that token owns the mounted session before a control call.
func (m *sessionManager) authorize(sessionID, token string) bool {
	session, err := m.authorizedSession(sessionID, token)
	return err == nil && session != nil
}

// startSessionControlServer exposes the per-session mount/snapshot endpoints
// on the same unix socket path as single-mount mode.
func startSessionControlServer(dir string, mgr *sessionManager) *controlServer {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o770); err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: create control dir: %v\n", err)
		return nil
	}
	// The sidecar is privileged (root) while the chamber container and its
	// provider children run as the pod's fsGroup uid. Keep the directory and
	// socket reachable by that group only, and rely on per-session tokens for
	// authorization because every provider child shares the chamber uid.
	var gid = -1
	if fi, statErr := os.Stat(dir); statErr == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			gid = int(st.Gid)
		}
	}
	_ = os.Chmod(dir, 0o770)
	sock := filepath.Join(dir, controlSocketName)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-vfs-fuse: listen control socket: %v\n", err)
		return nil
	}
	if gid >= 0 {
		_ = os.Chown(sock, -1, gid)
	}
	_ = os.Chmod(sock, 0o660)
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"mode": "sessions", "sessions": mgr.status()})
	})
	mux.HandleFunc("/sessions/mount", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req sessionRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		snapshot, err := mgr.mount(ctx, req.SessionID, req.Snapshot, req.MountPath, req.Token)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errSessionForbidden) {
				status = http.StatusForbidden
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		mountPath, _ := mgr.resolveMountPath(req.SessionID, req.MountPath)
		writeJSON(w, http.StatusOK, map[string]string{
			"session_id": req.SessionID,
			"snapshot":   snapshot,
			"path":       mountPath,
		})
	})
	mux.HandleFunc("/sessions/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req sessionRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		id, changes, err := mgr.snapshot(ctx, req.SessionID, req.Token, req.KeepBase)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errSessionForbidden) {
				status = http.StatusForbidden
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"session_id": req.SessionID,
			"snapshot":   id,
			"changes":    changes,
		})
	})
	mux.HandleFunc("/sessions/unmount", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req sessionRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := mgr.unmount(req.SessionID, req.Token); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errSessionForbidden) {
				status = http.StatusForbidden
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"session_id": req.SessionID})
	})
	srv := &http.Server{Handler: mux}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "ws-vfs-fuse: session control server: %v\n", err)
		}
	}()
	return &controlServer{listener: ln, server: srv}
}

// snapshotSkip mirrors the legacy tar workspace snapshot's exclusions. The VFS
// session does not create .git; it is excluded defensively together with the
// provider's own dot-directories so none of them reach the shared snapshot
// store. Inside the provider scratch only the resumable dsh state is kept: the
// rest holds credentials, tmp spill and regenerated node_modules.
func snapshotSkip(rel string, _ bool) bool {
	switch rel {
	case ".git", ".codex", ".pi", ".dsh":
		return true
	}
	const scratch = ".air-chamber-scratch"
	if rel != scratch && !strings.HasPrefix(rel, scratch+"/") {
		return false
	}
	for _, keep := range []string{
		scratch + "/dsh-home/workspace",
		scratch + "/dsh-home/sessions",
		scratch + "/dsh-home/storages",
	} {
		// Ancestors of a kept subtree stay so the walk can descend to it.
		if rel == keep || strings.HasPrefix(rel, keep+"/") || strings.HasPrefix(keep, rel+"/") {
			return false
		}
	}
	return true
}
