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

package format

import (
	"errors"
	"fmt"
)

// Layout is the chunking rule of a snapshot. Small files are one chunk so a
// change anywhere in them still matches an identical file elsewhere. Larger
// files are sliced at fixed offsets, which makes a range read a division and
// keeps an in-place edit of one region from rewriting the rest.
type Layout struct {
	// ChunkSize slices files larger than SmallFileMax. It is also the largest
	// amount of data a single read can fetch per chunk.
	ChunkSize int64

	// SmallFileMax is the largest file kept in one chunk.
	SmallFileMax int64
}

// DefaultLayout returns the layout a snapshot gets when the caller does not
// choose one.
func DefaultLayout() Layout {
	return Layout{ChunkSize: DefaultChunkSize, SmallFileMax: DefaultSmallFileMax}
}

// Validate reports whether the layout can be used.
func (l Layout) Validate() error {
	switch {
	case l.ChunkSize <= 0:
		return fmt.Errorf("%w: chunk size %d must be positive", ErrCorrupt, l.ChunkSize)
	case l.ChunkSize > MaxChunkSize:
		return fmt.Errorf("%w: chunk size %d exceeds %d", ErrCorrupt, l.ChunkSize, MaxChunkSize)
	case l.SmallFileMax < 0:
		return fmt.Errorf("%w: small file max %d must not be negative", ErrCorrupt, l.SmallFileMax)
	case l.SmallFileMax > l.ChunkSize:
		return fmt.Errorf("%w: small file max %d exceeds chunk size %d", ErrCorrupt, l.SmallFileMax, l.ChunkSize)
	}
	return nil
}

// ChunkCount returns how many chunks a file of size bytes has.
func (l Layout) ChunkCount(size int64) int {
	if size <= 0 {
		return 0
	}
	if size <= l.SmallFileMax {
		return 1
	}
	return int((size + l.ChunkSize - 1) / l.ChunkSize)
}

// ChunkLength returns the length of chunk index in a file of size bytes.
func (l Layout) ChunkLength(size int64, index int) int64 {
	count := l.ChunkCount(size)
	if index < 0 || index >= count {
		return 0
	}
	if count == 1 {
		return size
	}
	start := int64(index) * l.ChunkSize
	return min(l.ChunkSize, size-start)
}

// ChunkOffset returns the file offset of chunk index. A single small chunk
// starts at zero, which is also what the fixed-offset rule gives.
func (l Layout) ChunkOffset(index int) int64 {
	return int64(index) * l.ChunkSize
}

// ChunkRange returns the inclusive chunk indices that cover
// [off, off+length) of a file of size bytes.
//
// A request that runs past the end of the file is clamped the way a read is:
// the caller gets the bytes that exist. An empty result is reported as
// first=0, last=-1 with no error. The number of chunks fetched for a read is
// therefore exactly last-first+1, which the tests assert against a counting
// source.
func (l Layout) ChunkRange(size, off, length int64) (first, last int, err error) {
	if off < 0 || length < 0 {
		return 0, -1, fmt.Errorf("%w: negative offset %d or length %d", ErrInvalidRange, off, length)
	}
	if off > size {
		return 0, -1, fmt.Errorf("%w: offset %d is past the end of a %d byte file", ErrInvalidRange, off, size)
	}
	length = min(length, size-off)
	if length == 0 {
		return 0, -1, nil
	}
	if l.ChunkCount(size) == 1 {
		return 0, 0, nil
	}
	first = int(off / l.ChunkSize)
	last = int((off + length - 1) / l.ChunkSize)
	return first, last, nil
}

// ErrInvalidRange reports a read range that cannot exist in the file.
var ErrInvalidRange = errors.New("invalid read range")
