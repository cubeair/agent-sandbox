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
	"os"
	"sync"

	gonfs "github.com/willscott/go-nfs"

	wops "sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter/ops"
)

// Config controls one NFS export.
type Config struct {
	// Provider serves the workspace. Required.
	Provider wops.Provider

	// SpoolDir is where core materializes files. FSStat reports that
	// filesystem's free space. Empty makes FSSTAT fail rather than claim
	// space the mount cannot provide.
	SpoolDir string

	// ReadOnly refuses every mutation.
	ReadOnly bool

	// CaseFold resolves a lookup whose exact spelling is missing by matching
	// one entry case-insensitively. A case-insensitive macOS volume needs it;
	// a case-sensitive one must not have it.
	CaseFold bool

	// UID and GID are reported for every entry. When both are zero the
	// server reports the uid and gid of its own process.
	UID uint32
	GID uint32

	// HandleLimit bounds the opaque handle cache. Zero uses DefaultHandleLimit.
	HandleLimit int

	// ConcurrentHandlers is how many requests one connection may have in
	// flight. Zero uses DefaultConcurrentHandlers.
	ConcurrentHandlers int

	// Addr is the listen address. The default binds one loopback port; there
	// is no option to listen elsewhere on purpose: the protocol has no
	// transport encryption and authenticates nobody.
	Addr string
}

// Defaults for one export.
const (
	DefaultHandleLimit        = 4096
	DefaultConcurrentHandlers = 8
	DefaultAddr               = "127.0.0.1:0"
)

func (c Config) withDefaults() Config {
	if c.HandleLimit == 0 {
		c.HandleLimit = DefaultHandleLimit
	}
	if c.ConcurrentHandlers == 0 {
		c.ConcurrentHandlers = DefaultConcurrentHandlers
	}
	if c.Addr == "" {
		c.Addr = DefaultAddr
	}
	if c.UID == 0 && c.GID == 0 {
		c.UID = uint32(os.Getuid())
		c.GID = uint32(os.Getgid())
	}
	return c
}

// Server is one running export.
type Server struct {
	listener net.Listener
	srv      *gonfs.Server
	done     chan struct{}

	once     sync.Once
	shutdown error
}

// Serve starts an NFSv3 server on cfg.Addr and returns once it is listening.
//
// Only v3 is enabled. The library also carries v4 code, but its README does
// not claim v4 support and the macOS path this transport exists for mounts v3.
func Serve(ctx context.Context, cfg Config) (*Server, error) {
	cfg = cfg.withDefaults()
	handler, err := newHandler(ctx, cfg.Provider, cfg)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("nfsmount: listen on %s: %w", cfg.Addr, err)
	}
	srv := &gonfs.Server{
		Handler:            handler,
		EnabledNFSVersions: []uint32{3},
		ConcurrentHandlers: cfg.ConcurrentHandlers,
		Context:            ctx,
	}
	s := &Server{listener: ln, srv: srv, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		if err := srv.Serve(ln); err != nil && err != gonfs.ErrServerClosed {
			// The listener is gone; there is no caller left to report to.
			fmt.Fprintf(os.Stderr, "nfsmount: serve: %v\n", err)
		}
	}()
	return s, nil
}

// Addr is the address the server listens on, with the port the kernel chose.
func (s *Server) Addr() string { return s.listener.Addr().String() }

// Port is the port a client must pass as both port and mountport.
func (s *Server) Port() int {
	if addr, ok := s.listener.Addr().(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

// Shutdown stops accepting connections and waits for the requests in flight.
// It is safe to call more than once.
func (s *Server) Shutdown(ctx context.Context) error {
	s.once.Do(func() {
		s.shutdown = s.srv.Shutdown(ctx)
	})
	return s.shutdown
}

// Wait blocks until the serving goroutine returns.
func (s *Server) Wait() { <-s.done }
