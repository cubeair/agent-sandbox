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
	"fmt"
	"net"
	"path"

	billy "github.com/go-git/go-billy/v5"
	gonfs "github.com/willscott/go-nfs"
	gonfshelper "github.com/willscott/go-nfs/helpers"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
)

// handler answers the three calls that need workspace knowledge. The handle
// bookkeeping comes from go-nfs's caching helper, which supplies ToHandle,
// FromHandle, InvalidateHandle, and HandleLimit.
type handler struct {
	// gonfs.Handler is embedded for the handle methods the caching wrapper
	// overrides. It is never called directly and must stay nil.
	gonfs.Handler

	sem    *wops.Ops
	fs     *FileSystem
	change billy.Change
	limit  int
}

// newHandler builds the wrapped handler go-nfs serves.
func newHandler(ctx context.Context, provider wops.Provider, cfg Config) (gonfs.Handler, error) {
	if provider == nil {
		return nil, fmt.Errorf("nfsmount: a provider is required")
	}
	sem := wops.New(provider, wops.Config{
		ReadOnly: cfg.ReadOnly,
		CaseFold: cfg.CaseFold,
		SpoolDir: cfg.SpoolDir,
	})
	h := &handler{
		sem: sem,
		fs:  newFileSystem(ctx, sem, cfg.UID, cfg.GID),
		// A read-only export leaves Change nil. go-nfs then answers
		// NFS3ERR_NOTSUPP for every metadata change instead of letting one
		// reach a layer that would refuse it as a permission error.
		limit: cfg.HandleLimit,
	}
	if !cfg.ReadOnly {
		h.change = newChange(ctx, sem)
	}
	return gonfshelper.NewCachingHandler(h, cfg.HandleLimit), nil
}

// Mount exports the snapshot root to every caller. Authentication is not
// checked because the listener only accepts loopback connections and the
// workspace belongs to one user; see the package documentation for what that
// assumption rules out.
func (h *handler) Mount(_ context.Context, _ net.Conn, req gonfs.MountRequest) (gonfs.MountStatus, billy.Filesystem, []gonfs.AuthFlavor) {
	dir := path.Clean(string(req.Dirpath))
	if dir != "/" && dir != "." {
		// go-nfs calls ToHandle on whatever this returns even for a failed
		// mount, so hand back the filesystem with the error status instead of
		// nil.
		return gonfs.MountStatusErrNoEnt, h.fs, nil
	}
	return gonfs.MountStatusOk, h.fs, []gonfs.AuthFlavor{
		gonfs.AuthFlavorNull,
		gonfs.AuthFlavorUnix,
	}
}

// Change returns the metadata writer, or nil on a read-only export.
func (h *handler) Change(billy.Filesystem) billy.Change { return h.change }

// FSStat reports the spool filesystem's space, plus the logical size the
// snapshot promises. The snapshot's bytes are not on disk until a file is
// materialized, so counting them as used would understate what a write can
// actually store.
func (h *handler) FSStat(_ context.Context, _ billy.Filesystem, stat *gonfs.FSStat) error {
	space, err := h.sem.StatFS()
	if err != nil {
		return statusOf(err)
	}
	bsize := uint64(space.Bsize)
	stat.TotalSize = space.Blocks * bsize
	stat.FreeSize = space.Bfree * bsize
	stat.AvailableSize = space.Bavail * bsize
	stat.TotalFiles = space.Files
	stat.FreeFiles = space.Ffree
	stat.AvailableFiles = space.Ffree
	return nil
}

// HandleLimit reports how many opaque handles the cache keeps.
func (h *handler) HandleLimit() int { return h.limit }
