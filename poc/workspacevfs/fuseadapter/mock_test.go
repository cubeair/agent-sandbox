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
	"io"
	"os"
	pathpkg "path"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// fakeEntry is one file, directory, or symlink in the mock workspace.
type fakeEntry struct {
	kind  vfs.Kind
	mode  int
	data  []byte
	link  string
	mtime time.Time
}

// fakeProvider is an in-memory Provider. It lets the node, ops, and file tests
// run without a snapshot store or /dev/fuse.
type fakeProvider struct {
	mu       sync.Mutex
	entries  map[string]*fakeEntry
	total    int64
	readOnly bool

	opens        int
	closes       int
	syncs        int
	lastOpenFlag int

	// writeDelay widens the window between reading a size and writing, so a test
	// can tell a mount-wide append lock from a per-handle one.
	writeDelay time.Duration
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{
		entries: map[string]*fakeEntry{
			"":          {kind: vfs.KindDir, mode: 0o755, mtime: time.Unix(1000, 0)},
			"a.txt":     {kind: vfs.KindFile, mode: 0o644, data: []byte("hello world"), mtime: time.Unix(1001, 0)},
			"link":      {kind: vfs.KindSymlink, mode: 0o777, link: "a.txt", mtime: time.Unix(1002, 0)},
			"dir":       {kind: vfs.KindDir, mode: 0o750, mtime: time.Unix(1003, 0)},
			"dir/b.txt": {kind: vfs.KindFile, mode: 0o600, data: []byte("nested"), mtime: time.Unix(1004, 0)},
		},
		total: 1 << 40,
	}
}

func (p *fakeProvider) attr(e *fakeEntry) vfs.Attr {
	return vfs.Attr{
		Kind:       e.kind,
		Mode:       e.mode,
		Size:       int64(len(e.data)),
		ModTime:    e.mtime,
		LinkTarget: e.link,
	}
}

func (p *fakeProvider) Stat(_ context.Context, path string) (vfs.Attr, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, err := p.resolveLocked(path, 8)
	if err != nil {
		return vfs.Attr{}, err
	}
	return p.attr(e), nil
}

func (p *fakeProvider) Lstat(_ context.Context, path string) (vfs.Attr, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[path]
	if !ok {
		return vfs.Attr{}, vfs.ErrNotFound
	}
	return p.attr(e), nil
}

// resolveLocked follows a symlink the way core's Stat does, so a test cannot
// pass by having Stat and Lstat behave alike.
func (p *fakeProvider) resolveLocked(path string, hops int) (*fakeEntry, error) {
	e, ok := p.entries[path]
	if !ok {
		return nil, vfs.ErrNotFound
	}
	if e.kind != vfs.KindSymlink {
		return e, nil
	}
	if hops == 0 {
		return nil, vfs.ErrSymlinkLoop
	}
	target := e.link
	if !strings.HasPrefix(target, "/") {
		target = slashJoin(slashDir(path), target)
	}
	return p.resolveLocked(strings.TrimPrefix(pathpkg.Clean(target), "/"), hops-1)
}

func slashDir(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i]
	}
	return ""
}

func slashJoin(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func (p *fakeProvider) ReadDir(_ context.Context, path string) ([]vfs.DirEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[path]
	if !ok {
		return nil, vfs.ErrNotFound
	}
	if e.kind != vfs.KindDir {
		return nil, vfs.ErrNotDir
	}
	prefix := ""
	if path != "" {
		prefix = path + "/"
	}
	var names []string
	for candidate := range p.entries {
		if candidate == "" || !strings.HasPrefix(candidate, prefix) {
			continue
		}
		rest := strings.TrimPrefix(candidate, prefix)
		if rest == "" || strings.Contains(rest, "/") {
			continue
		}
		names = append(names, rest)
	}
	slices.Sort(names)
	out := make([]vfs.DirEntry, 0, len(names))
	for _, name := range names {
		out = append(out, vfs.DirEntry{Name: name, Attr: p.attr(p.entries[prefix+name])})
	}
	return out, nil
}

func (p *fakeProvider) Open(_ context.Context, path string, flag int, perm os.FileMode) (Handle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	p.lastOpenFlag = flag
	access := flag & syscall.O_ACCMODE
	if p.readOnly && access != os.O_RDONLY {
		return nil, vfs.ErrReadOnly
	}
	e, ok := p.entries[path]
	if !ok {
		if flag&os.O_CREATE == 0 {
			return nil, vfs.ErrNotFound
		}
		e = &fakeEntry{kind: vfs.KindFile, mode: int(perm), mtime: time.Unix(2000, 0)}
		p.entries[path] = e
	} else if flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0 {
		return nil, vfs.ErrExists
	}
	if e.kind == vfs.KindDir {
		return nil, vfs.ErrIsDir
	}
	if flag&os.O_TRUNC != 0 {
		e.data = nil
	}
	return &fakeHandle{provider: p, path: path, entry: e}, nil
}

func (p *fakeProvider) Mkdir(_ context.Context, path string, mode os.FileMode) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.entries[path]; ok {
		return vfs.ErrExists
	}
	p.entries[path] = &fakeEntry{kind: vfs.KindDir, mode: int(mode), mtime: time.Unix(2001, 0)}
	return nil
}

func (p *fakeProvider) Symlink(_ context.Context, path, target string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.entries[path]; ok {
		return vfs.ErrExists
	}
	p.entries[path] = &fakeEntry{kind: vfs.KindSymlink, mode: 0o777, link: target, mtime: time.Unix(2002, 0)}
	return nil
}

func (p *fakeProvider) Chmod(_ context.Context, path string, mode os.FileMode) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[path]
	if !ok {
		return vfs.ErrNotFound
	}
	e.mode = int(mode.Perm())
	return nil
}

func (p *fakeProvider) Chtimes(_ context.Context, path string, _, mtime time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[path]
	if !ok {
		return vfs.ErrNotFound
	}
	e.mtime = mtime
	return nil
}

func (p *fakeProvider) Link(_ context.Context, _, _ string) error {
	return vfs.ErrUnsupported
}

func (p *fakeProvider) Remove(_ context.Context, path string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[path]
	if !ok {
		return vfs.ErrNotFound
	}
	if e.kind == vfs.KindDir {
		for candidate := range p.entries {
			if strings.HasPrefix(candidate, path+"/") {
				return vfs.ErrNotEmpty
			}
		}
	}
	delete(p.entries, path)
	return nil
}

func (p *fakeProvider) Rename(_ context.Context, from, to string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[from]
	if !ok {
		return vfs.ErrNotFound
	}
	delete(p.entries, from)
	p.entries[to] = e
	prefix := from + "/"
	for candidate, child := range p.entries {
		if strings.HasPrefix(candidate, prefix) {
			delete(p.entries, candidate)
			p.entries[to+"/"+strings.TrimPrefix(candidate, prefix)] = child
		}
	}
	return nil
}

func (p *fakeProvider) Truncate(_ context.Context, path string, size int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[path]
	if !ok {
		return vfs.ErrNotFound
	}
	if e.kind == vfs.KindDir {
		return vfs.ErrIsDir
	}
	e.data = resize(e.data, size)
	return nil
}

func (p *fakeProvider) TotalBytes() int64 { return p.total }

func (p *fakeProvider) SnapshotID() string { return "snap-test" }

func (p *fakeProvider) entry(path string) (*fakeEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[path]
	return e, ok
}

func (p *fakeProvider) counts() (closes, syncs int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closes, p.syncs
}

func resize(data []byte, size int64) []byte {
	if size <= int64(len(data)) {
		return data[:size]
	}
	out := make([]byte, size)
	copy(out, data)
	return out
}

// fakeHandle is one open file in the mock workspace.
type fakeHandle struct {
	provider *fakeProvider
	path     string
	entry    *fakeEntry

	closed bool
}

func (h *fakeHandle) ReadAt(p []byte, off int64) (int, error) {
	h.provider.mu.Lock()
	data := h.entry.data
	h.provider.mu.Unlock()
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(p, data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (h *fakeHandle) WriteAt(p []byte, off int64) (int, error) {
	if h.provider.writeDelay > 0 {
		time.Sleep(h.provider.writeDelay)
	}
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	end := off + int64(len(p))
	if end > int64(len(h.entry.data)) {
		h.entry.data = resize(h.entry.data, end)
	}
	copy(h.entry.data[off:], p)
	return len(p), nil
}

func (h *fakeHandle) Truncate(size int64) error {
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	h.entry.data = resize(h.entry.data, size)
	return nil
}

func (h *fakeHandle) Chmod(mode os.FileMode) error {
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	h.entry.mode = int(mode.Perm())
	return nil
}

func (h *fakeHandle) Chtimes(_, mtime time.Time) error {
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	h.entry.mtime = mtime
	return nil
}

func (h *fakeHandle) Sync() error {
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	h.provider.syncs++
	return nil
}

func (h *fakeHandle) Close() error {
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	h.provider.closes++
	return nil
}

func (h *fakeHandle) Stat() (vfs.Attr, error) {
	h.provider.mu.Lock()
	defer h.provider.mu.Unlock()
	return h.provider.attr(h.entry), nil
}

func (h *fakeHandle) Path() string { return h.path }
