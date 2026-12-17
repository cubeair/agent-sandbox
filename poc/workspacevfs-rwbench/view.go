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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// view is the file system under test. The trace runner only uses this
// interface, so variant A, the in-process VFS, and the FUSE mount execute the
// same operations.
type view interface {
	List(ctx context.Context, path string) ([]string, error)
	Stat(ctx context.Context, path string) (int64, error)
	ReadAt(ctx context.Context, path string, offset, length int64) ([]byte, error)
	WriteAt(ctx context.Context, path string, offset int64, data []byte) error
	Close() error
}

// osView reads a restored directory or a FUSE mount. A file is opened read-only
// until the trace writes to it: an eager O_RDWR open would hydrate every file
// on the write-capable variants and turn an on-demand run into a full restore.
type osView struct {
	root     string
	files    map[string]*os.File
	writable map[string]bool
}

// newOSView opens a directory tree.
func newOSView(root string) *osView {
	return &osView{root: root, files: make(map[string]*os.File), writable: make(map[string]bool)}
}

// file returns a descriptor with the access the caller needs, upgrading a
// read-only descriptor the first time a write arrives.
func (v *osView) file(path string, write bool) (*os.File, error) {
	if file, ok := v.files[path]; ok {
		if !write || v.writable[path] {
			return file, nil
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
		delete(v.files, path)
		delete(v.writable, path)
	}
	flags := os.O_RDONLY
	if write {
		flags = os.O_RDWR
	}
	file, err := os.OpenFile(filepath.Join(v.root, filepath.FromSlash(path)), flags, 0)
	if err != nil {
		return nil, err
	}
	v.files[path] = file
	v.writable[path] = write
	return file, nil
}

// List lists a directory.
func (v *osView) List(_ context.Context, path string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(v.root, filepath.FromSlash(path)))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

// Stat returns the size of a regular file.
func (v *osView) Stat(_ context.Context, path string) (int64, error) {
	info, err := os.Stat(filepath.Join(v.root, filepath.FromSlash(path)))
	if err != nil {
		return 0, err
	}
	if info.IsDir() {
		return 0, fmt.Errorf("%s is a directory", path)
	}
	return info.Size(), nil
}

// ReadAt reads a range of a file.
func (v *osView) ReadAt(_ context.Context, path string, offset, length int64) ([]byte, error) {
	file, err := v.file(path, false)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, length)
	n, err := file.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

// WriteAt writes a range of a file.
func (v *osView) WriteAt(_ context.Context, path string, offset int64, data []byte) error {
	file, err := v.file(path, true)
	if err != nil {
		return err
	}
	_, err = file.WriteAt(data, offset)
	return err
}

// Close closes every open descriptor.
func (v *osView) Close() error {
	var first error
	for _, file := range v.files {
		if err := file.Close(); err != nil && first == nil {
			first = err
		}
	}
	v.files = nil
	return first
}

// vfsView reads the in-process virtual file system. It is variants B and C and
// keeps the same read-only-until-written rule as osView.
type vfsView struct {
	volume   *vfs.FS
	handles  map[string]*vfs.Handle
	writable map[string]bool
}

// newVFSView wraps a volume.
func newVFSView(volume *vfs.FS) *vfsView {
	return &vfsView{volume: volume, handles: make(map[string]*vfs.Handle), writable: make(map[string]bool)}
}

// List lists a directory.
func (v *vfsView) List(ctx context.Context, path string) ([]string, error) {
	entries, err := v.volume.ReadDir(ctx, path)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	return names, nil
}

// Stat returns the size of a regular file.
func (v *vfsView) Stat(ctx context.Context, path string) (int64, error) {
	attr, err := v.volume.Stat(ctx, path)
	if err != nil {
		return 0, err
	}
	return attr.Size, nil
}

// handle returns a descriptor with the access the caller needs.
func (v *vfsView) handle(ctx context.Context, path string, write bool) (*vfs.Handle, error) {
	if handle, ok := v.handles[path]; ok {
		if !write || v.writable[path] {
			return handle, nil
		}
		if err := handle.Close(); err != nil {
			return nil, err
		}
		delete(v.handles, path)
		delete(v.writable, path)
	}
	flags := os.O_RDONLY
	if write {
		flags = os.O_RDWR
	}
	handle, err := v.volume.Open(ctx, path, flags, 0)
	if err != nil {
		return nil, err
	}
	v.handles[path] = handle
	v.writable[path] = write
	return handle, nil
}

// ReadAt reads a range of a file.
func (v *vfsView) ReadAt(ctx context.Context, path string, offset, length int64) ([]byte, error) {
	handle, err := v.handle(ctx, path, false)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, length)
	n, err := handle.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

// WriteAt writes a range of a file.
func (v *vfsView) WriteAt(ctx context.Context, path string, offset int64, data []byte) error {
	handle, err := v.handle(ctx, path, true)
	if err != nil {
		return err
	}
	_, err = handle.WriteAt(data, offset)
	return err
}

// Close closes every open handle.
func (v *vfsView) Close() error {
	var first error
	for _, handle := range v.handles {
		if err := handle.Close(); err != nil && first == nil {
			first = err
		}
	}
	v.handles = nil
	return first
}
