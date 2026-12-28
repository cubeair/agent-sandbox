package main

import (
	"context"
	"errors"
	"strings"
	"testing"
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
