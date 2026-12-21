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

package nfsmount

import (
	"strings"
	"testing"
)

// TestMountCommandPinsOptions keeps the generated command and the documented
// reasons from drifting. Each option compensates for a missing server feature,
// so dropping one would be a behavior change, not a tuning choice.
func TestMountCommandPinsOptions(t *testing.T) {
	cmd := DarwinMountCommand(4242, "/Volumes/wsvfs")
	for _, want := range []string{
		"mount -t nfs",
		"port=4242",
		"mountport=4242",
		"vers=3",
		"locallocks",
		"noacl",
		"nobrowse",
		"actimeo=1",
		"hard",
		"intr",
		"rsize=131072",
		"wsize=131072",
		"localhost:/",
		"/Volumes/wsvfs",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("darwin mount command %q is missing %q", cmd, want)
		}
	}

	linux := LinuxMountCommand(4242, "/mnt/wsvfs")
	for _, want := range []string{"nolock", "noacl", "127.0.0.1:/", "/mnt/wsvfs"} {
		if !strings.Contains(linux, want) {
			t.Errorf("linux mount command %q is missing %q", linux, want)
		}
	}
	if strings.Contains(linux, "nolocks") {
		t.Errorf("linux mount command uses the macOS spelling nolocks: %q", linux)
	}
	if strings.Contains(linux, "locallocks") {
		t.Errorf("linux mount command uses the macOS-only option locallocks: %q", linux)
	}
}

// TestDurabilityWarningIsExplicit pins the one claim users are most likely to
// get wrong: COMMIT is a no-op, so a successful fsync is not durability.
func TestDurabilityWarningIsExplicit(t *testing.T) {
	for _, want := range []string{"COMMIT", "no-op", "fsync", "does NOT mean"} {
		if !strings.Contains(DurabilityWarning, want) {
			t.Errorf("durability warning is missing %q: %s", want, DurabilityWarning)
		}
	}
	if !strings.Contains(MountHelp, DurabilityWarning) {
		t.Error("mount help does not include the durability warning")
	}
	for _, want := range []string{
		"mknod",
		"link",
		"NFS3ERR_ACCES",
		"chown",
		"chmod",
		"modification times",
		"AppleDouble",
		"O_APPEND",
	} {
		if !strings.Contains(MountHelp, want) {
			t.Errorf("mount help does not explain %q", want)
		}
	}
}
