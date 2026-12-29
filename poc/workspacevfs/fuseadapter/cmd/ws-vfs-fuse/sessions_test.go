package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
)

func TestSessionTokenValidation(t *testing.T) {
	valid := strings.Repeat("ab", 16)
	if !validSessionToken(valid) {
		t.Fatal("valid token rejected")
	}
	for _, bad := range []string{"", "short", strings.Repeat("zz", 16), strings.Repeat("ab", 65), strings.Repeat("AB", 16)} {
		if validSessionToken(bad) {
			t.Fatalf("invalid token %q accepted", bad)
		}
	}
	if !sessionTokenMatches(valid, valid) {
		t.Fatal("matching tokens rejected")
	}
	if sessionTokenMatches(valid, strings.Repeat("cd", 16)) {
		t.Fatal("foreign token matched")
	}
	if sessionTokenMatches("", "") || sessionTokenMatches(valid, "") {
		t.Fatal("empty token matched")
	}
}

func TestMountRejectsMissingOrForeignSessionToken(t *testing.T) {
	mgr := newSessionManager(sessionOptions{root: t.TempDir()})
	ctx := context.Background()
	good := strings.Repeat("ab", 16)
	if _, err := mgr.mount(ctx, "session-a", "", "", ""); !errors.Is(err, errSessionForbidden) {
		t.Fatalf("mount without token = %v, want forbidden", err)
	}
	mgr.sessions["session-a"] = &sessionMount{id: "session-a", token: good}
	if _, err := mgr.mount(ctx, "session-a", "", "", strings.Repeat("cd", 16)); !errors.Is(err, errSessionForbidden) {
		t.Fatalf("mount with foreign token = %v, want forbidden", err)
	}
	if mgr.authorize("session-a", "") || mgr.authorize("session-a", strings.Repeat("cd", 16)) {
		t.Fatal("authorize accepted a foreign token")
	}
	if !mgr.authorize("session-a", good) {
		t.Fatal("authorize rejected the owning token")
	}
}

func TestSnapshotAndUnmountRequireOwningToken(t *testing.T) {
	mgr := newSessionManager(sessionOptions{root: t.TempDir()})
	ctx := context.Background()
	good := strings.Repeat("ab", 16)
	foreign := strings.Repeat("cd", 16)
	mgr.sessions["session-a"] = &sessionMount{id: "session-a", token: good, snapshot: "base", closed: true}
	if _, _, err := mgr.snapshot(ctx, "session-a", foreign, false); !errors.Is(err, errSessionForbidden) {
		t.Fatalf("snapshot with foreign token = %v, want forbidden", err)
	}
	if _, _, err := mgr.snapshot(ctx, "session-a", good, false); err == nil || err.Error() != "session session-a is unmounted" {
		t.Fatalf("snapshot on closed session = %v, want unmounted error", err)
	}
	if err := mgr.unmount("session-a", foreign); !errors.Is(err, errSessionForbidden) {
		t.Fatalf("unmount with foreign token = %v, want forbidden", err)
	}
	if _, ok := mgr.sessions["session-a"]; !ok {
		t.Fatal("foreign unmount removed the session")
	}
	if err := mgr.unmount("missing", good); !errors.Is(err, errSessionForbidden) {
		t.Fatalf("unmount of missing session = %v, want forbidden", err)
	}
}

func TestEmptySnapshotRetriesAfterFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mgr := newSessionManager(sessionOptions{
		root:      t.TempDir(),
		spool:     t.TempDir(),
		snapshots: store.NewMemorySnapshots(),
		writes:    store.NewMemory(),
	})
	if _, err := mgr.emptySnapshot(ctx); err == nil {
		t.Fatal("emptySnapshot with canceled context succeeded")
	}
	id, err := mgr.emptySnapshot(context.Background())
	if err != nil {
		t.Fatalf("emptySnapshot retry: %v", err)
	}
	if id == "" {
		t.Fatal("emptySnapshot returned empty id")
	}
	again, err := mgr.emptySnapshot(ctx)
	if err != nil || again != id {
		t.Fatalf("emptySnapshot cached id = %q, %v; want %q, nil", again, err, id)
	}
}
