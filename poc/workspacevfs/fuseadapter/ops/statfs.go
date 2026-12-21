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

package ops

// BlockSize is the block size reported when the spool filesystem does not
// state one.
const BlockSize = uint32(4096)

// StatFS is the transport-independent view of available space.
//
// Blocks counts the spool filesystem plus the snapshot's logical occupancy:
// the snapshot occupies space the mount promises to serve, but its bytes are
// not on the local disk until a file is materialized. Free and available bytes
// come only from the spool, which is what actually bounds writes.
type StatFS struct {
	Blocks uint64
	Bfree  uint64
	Bavail uint64
	Files  uint64
	Ffree  uint64
	Bsize  uint32
}

// StatFS measures the spool filesystem and adds the snapshot's logical size to
// the block count.
func (o *Ops) StatFS() (StatFS, error) {
	if o.cfg.SpoolDir == "" {
		return StatFS{}, ErrNoSpool
	}
	space, err := diskSpaceOf(o.cfg.SpoolDir)
	if err != nil {
		return StatFS{}, err
	}
	bsize := space.Bsize
	if bsize == 0 {
		bsize = BlockSize
	}
	virtual := uint64(0)
	if total := o.provider.TotalBytes(); total > 0 {
		virtual = uint64(total+int64(bsize)-1) / uint64(bsize)
	}
	return StatFS{
		Blocks: space.Blocks + virtual,
		Bfree:  space.Bfree,
		Bavail: space.Bavail,
		Files:  space.Files,
		Ffree:  space.Ffree,
		Bsize:  bsize,
	}, nil
}
