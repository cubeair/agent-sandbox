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

package fuseadapter

import (
	"context"
	"errors"
	"testing"
)

func TestNewRequiresProvider(t *testing.T) {
	if _, err := New(Config{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("New without a provider = %v", err)
	}
}

func TestMountRequiresMountpoint(t *testing.T) {
	adapter, err := New(Config{Provider: newFakeProvider()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := adapter.Mount(context.Background()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Mount without a mountpoint = %v", err)
	}
}

// TestMountWithoutDeviceFails checks that the adapter reports the mount
// failure instead of pretending to serve. This sandbox has no /dev/fuse, and CI
// runners usually do not either; the test accepts either message but never a
// nil error.
func TestMountWithoutDeviceFails(t *testing.T) {
	adapter, err := New(Config{Provider: newFakeProvider(), Mountpoint: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := adapter.Mount(context.Background()); err == nil {
		t.Fatal("Mount succeeded without /dev/fuse")
	}
	if adapter.Server() != nil {
		t.Fatal("failed Mount left a server behind")
	}
}

func TestUnmountBeforeMount(t *testing.T) {
	adapter, err := New(Config{Provider: newFakeProvider()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := adapter.Unmount(); err != nil {
		t.Fatalf("Unmount before Mount = %v", err)
	}
}

func TestReloadIsNotImplemented(t *testing.T) {
	adapter, err := New(Config{Provider: newFakeProvider()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := adapter.Reload(context.Background(), "snap"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Reload = %v, want ErrUnsupported", err)
	}
}

func TestInodeCountTracksPaths(t *testing.T) {
	adapter, err := New(Config{Provider: newFakeProvider()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	adapter.state.inodes.ino("a.txt")
	adapter.state.inodes.ino("dir/b.txt")
	if got := adapter.InodeCount(); got != 2 {
		t.Fatalf("InodeCount = %d, want 2", got)
	}
}

// TestDefaultsAreApplied checks the defaults the design pins.
func TestDefaultsAreApplied(t *testing.T) {
	adapter, err := New(Config{Provider: newFakeProvider()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cfg := adapter.state.cfg
	if cfg.EntryTimeout != DefaultEntryTimeout || cfg.AttrTimeout != DefaultAttrTimeout {
		t.Fatalf("timeouts = %v/%v", cfg.EntryTimeout, cfg.AttrTimeout)
	}
	if cfg.NegativeTimeout != DefaultNegativeTimeout {
		t.Fatalf("negative timeout = %v", cfg.NegativeTimeout)
	}
	if cfg.MaxWrite != DefaultMaxWrite || cfg.MaxReadAhead != DefaultMaxReadAhead {
		t.Fatalf("sizes = %d/%d", cfg.MaxWrite, cfg.MaxReadAhead)
	}
}
