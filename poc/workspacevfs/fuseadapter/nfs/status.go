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
	"errors"
	"fmt"
	"io/fs"
	"os"

	gonfs "github.com/willscott/go-nfs"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// statusOf turns an ops error into the NFS status a handler returns directly.
//
// This is the only place the transport maps failures. The FUSE transport maps
// the same error classes to errno in ops.Errno, so ENOENT and NFS3ERR_NOENT
// cannot drift apart.
func statusOf(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*gonfs.NFSStatusError](err); ok {
		return err
	}
	return &gonfs.NFSStatusError{NFSStatus: statusFor(err), WrappedErr: err}
}

// statusFor groups an ops failure into an NFS status code.
func statusFor(err error) gonfs.NFSStatus {
	switch wops.Classify(err) {
	case wops.ClassNotFound:
		return gonfs.NFSStatusNoEnt
	case wops.ClassNotDir:
		return gonfs.NFSStatusNotDir
	case wops.ClassIsDir:
		return gonfs.NFSStatusIsDir
	case wops.ClassNotEmpty:
		return gonfs.NFSStatusNotEmpty
	case wops.ClassPermission:
		// A path that leaves the virtual root is forbidden, not missing.
		return gonfs.NFSStatusPerm
	case wops.ClassAccess:
		return gonfs.NFSStatusAccess
	case wops.ClassLoop:
		// NFSv3 has no ELOOP. The closest honest answer is "invalid".
		return gonfs.NFSStatusInval
	case wops.ClassReadOnly:
		return gonfs.NFSStatusROFS
	case wops.ClassExists:
		return gonfs.NFSStatusExist
	case wops.ClassCorrupt:
		return gonfs.NFSStatusIO
	case wops.ClassInvalidName:
		// An invalid name is not necessarily too long: core also rejects ".",
		// "..", a NUL, and a case-folding collision. INVAL is the general answer
		// FUSE gives for the same class.
		return gonfs.NFSStatusInval
	case wops.ClassInvalidArgument:
		return gonfs.NFSStatusInval
	case wops.ClassUnsupported:
		return gonfs.NFSStatusNotSupp
	case wops.ClassCanceled:
		// NFSv3 has no EINTR on the wire; the request simply failed.
		return gonfs.NFSStatusIO
	case wops.ClassTimeout:
		return gonfs.NFSStatusIO
	default:
		return gonfs.NFSStatusIO
	}
}

// osPathError renders a failure the way go-nfs recognizes it.
//
// go-nfs decides several statuses with os.IsNotExist and os.IsPermission, and
// those helpers do not unwrap arbitrary errors. A billy method therefore has
// to return a *os.PathError whose Err is fs.ErrNotExist or fs.ErrPermission for
// those call sites to answer NOENT or ACCES instead of a generic failure.
func osPathError(op, path string, err error) error {
	if err == nil {
		return nil
	}
	switch wops.Classify(err) {
	case wops.ClassNotFound:
		return &os.PathError{Op: op, Path: path, Err: fs.ErrNotExist}
	case wops.ClassPermission, wops.ClassAccess:
		return &os.PathError{Op: op, Path: path, Err: fs.ErrPermission}
	case wops.ClassExists:
		return &os.PathError{Op: op, Path: path, Err: fs.ErrExist}
	default:
		return &os.PathError{Op: op, Path: path, Err: err}
	}
}

// unsupportedError is the error a refused metadata change returns. The
// wrapped text explains what the caller tried; the status is what the client
// actually sees.
func unsupportedError(what string) error {
	return &gonfs.NFSStatusError{
		NFSStatus:  gonfs.NFSStatusNotSupp,
		WrappedErr: fmt.Errorf("%s: %w", what, vfs.ErrUnsupported),
	}
}
