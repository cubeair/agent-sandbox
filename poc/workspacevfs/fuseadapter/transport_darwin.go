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

//go:build darwin

package fuseadapter

import "fmt"

// mountPlatform is a placeholder until the transport for macOS is chosen.
//
// The two candidates are a pure Go NFSv3 loopback served by the process and
// mounted with mount_nfs, or macFUSE, which needs cgo and a kernel extension.
// Neither is implemented here. This file exists so the adapter and its node
// logic still compile for darwin without cgo, and so a caller gets a clear
// error instead of a silent no-op.
func mountPlatform(cfg Config, root *Node) (Server, error) {
	return nil, fmt.Errorf("%w: the darwin transport is not implemented; macOS needs the NFS loopback or macFUSE transport", ErrUnsupported)
}
