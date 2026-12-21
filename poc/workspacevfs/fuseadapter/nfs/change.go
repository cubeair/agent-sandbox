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
	"context"
	"errors"
	"os"
	"time"

	billy "github.com/go-git/go-billy/v5"
	gonfs "github.com/willscott/go-nfs"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
)

// Change implements billy.Change over ops.
//
// It stops at billy.Change on purpose. go-nfs exposes MKNOD and LINK only when
// the value also implements its UnixChange interface, so leaving the extra
// methods off is how this transport says "no device nodes, no hard links".
// Implementing them to return an error would still register the procedures and
// make the refusal look like a transient permission problem.
type Change struct {
	sem *wops.Ops
	ctx context.Context
}

func newChange(ctx context.Context, sem *wops.Ops) *Change {
	return &Change{sem: sem, ctx: ctx}
}

// Chmod stores the new permission bits in the overlay. Unlike an ownership
// change, a mode change has a representation in the snapshot, so it succeeds
// and survives a snapshot.
func (c *Change) Chmod(name string, mode os.FileMode) error {
	if err := c.sem.Chmod(c.ctx, name, mode); err != nil {
		return statusOf(err)
	}
	return nil
}

// Lchown refuses: a snapshot records no owner, so accepting the call would
// report a change that did not happen. NFS3ERR_PERM is what a client expects
// when the server does not let it give a file away.
func (c *Change) Lchown(_ string, _, _ int) error {
	return &gonfs.NFSStatusError{
		NFSStatus:  gonfs.NFSStatusPerm,
		WrappedErr: errors.New("nfsmount: a workspace snapshot has no owner to change"),
	}
}

// Chown is Lchown. NFSv3 SETATTR carries uid and gid together, and go-nfs
// calls Lchown, but the interface needs both.
func (c *Change) Chown(name string, uid, gid int) error {
	return c.Lchown(name, uid, gid)
}

// Chtimes refuses: the snapshot time is a property of the recorded tree, and
// accepting a new one would make the mount disagree with what a restore
// writes. NFS3ERR_NOTSUPP (10004) is mapped to EIO by macOS clients, which
// looks like a transport failure rather than a refusal; PERM matches Lchown
// and surfaces as "Operation not permitted" while still refusing the change.
func (c *Change) Chtimes(_ string, _, _ time.Time) error {
	return &gonfs.NFSStatusError{
		NFSStatus:  gonfs.NFSStatusPerm,
		WrappedErr: errors.New("nfsmount: a workspace snapshot's recorded time cannot be changed"),
	}
}

var _ billy.Change = (*Change)(nil)
