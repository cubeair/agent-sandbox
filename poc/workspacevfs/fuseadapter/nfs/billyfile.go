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
	"io"
	"io/fs"
	"os"
	"sync"

	billy "github.com/go-git/go-billy/v5"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
)

// File is a billy file over one core handle.
//
// NFS writes are stateless: go-nfs opens the file again for every WRITE,
// seeks, writes, and closes. Each open therefore gets its own handle and its
// own cursor, and two concurrent WRITEs cannot race on a shared offset. Core's
// Open is idempotent, so the repeated opens cost a map lookup rather than a
// second copy-up.
type File struct {
	handle wops.Handle
	path   string

	mu     sync.Mutex
	offset int64
	closed bool
}

func (f *File) Name() string { return f.path }

// Read advances the cursor. The NFS transport itself never calls it: go-nfs
// reads through ReadAt so that a request's offset decides the position. It
// exists because billy.File requires it.
func (f *File) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, &os.PathError{Op: "read", Path: f.path, Err: fs.ErrClosed}
	}
	n, err := f.handle.ReadAt(p, f.offset)
	f.offset += int64(n)
	return n, err
}

func (f *File) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return 0, &os.PathError{Op: "read", Path: f.path, Err: fs.ErrClosed}
	}
	return f.handle.ReadAt(p, off)
}

func (f *File) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, &os.PathError{Op: "read", Path: f.path, Err: fs.ErrClosed}
	}
	n, err := f.handle.WriteAt(p, f.offset)
	f.offset += int64(n)
	return n, err
}

func (f *File) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, &os.PathError{Op: "read", Path: f.path, Err: fs.ErrClosed}
	}
	var base int64
	switch whence {
	case io.SeekStart:
		base = 0
	case io.SeekCurrent:
		base = f.offset
	case io.SeekEnd:
		attr, err := f.handle.Stat()
		if err != nil {
			return 0, err
		}
		base = attr.Size
	default:
		return 0, errors.New("nfsmount: invalid whence")
	}
	next := base + offset
	if next < 0 {
		return 0, errors.New("nfsmount: negative seek offset")
	}
	f.offset = next
	return next, nil
}

func (f *File) Truncate(size int64) error {
	return f.handle.Truncate(size)
}

// Close releases the handle. It deliberately does not fsync: the NFS layer
// has no durable commit, and pretending otherwise here would hide that.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	return f.handle.Close()
}

// Lock and Unlock are refused rather than silently accepted. The mount uses
// locallocks, so the client handles locking locally; a server-side lock table
// would claim a guarantee this transport does not provide.
func (f *File) Lock() error { return billy.ErrNotSupported }

func (f *File) Unlock() error { return billy.ErrNotSupported }
