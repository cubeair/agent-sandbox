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
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/format"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/store"
	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/vfs"
)

// runSnapshot writes a snapshot of a directory.
func runSnapshot(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	source := fs.String("source", "", "directory to snapshot (required)")
	chunkSize := fs.Int64("chunk-size", format.DefaultChunkSize, "chunk size for files above --small-file-max")
	smallFileMax := fs.Int64("small-file-max", format.DefaultSmallFileMax, "largest file kept in one chunk")
	ignoreMTime := fs.Bool("ignore-mtime", false, "store a zero modification time for every entry")
	compress := fs.Bool("compress", false, "store objects as zstd frames (reads auto-detect the encoding)")
	parent := fs.String("parent", "", "parent snapshot ID recorded in metadata")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	var exclude stringList
	fs.Var(&exclude, "exclude", "path.Match pattern to skip; repeatable")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(false); err != nil {
		return err
	}
	if *source == "" {
		return fmt.Errorf("--source is required")
	}
	local, err := store.OpenLocalWithOptions(globals.store, store.LocalOptions{Compress: *compress})
	if err != nil {
		return err
	}
	result, err := vfs.Build(ctx, local, local, *source, vfs.BuildOptions{
		Layout:      format.Layout{ChunkSize: *chunkSize, SmallFileMax: *smallFileMax},
		IgnoreMTime: *ignoreMTime,
		Exclude:     exclude,
		Source:      *source,
		Parent:      format.Digest(*parent),
		ToolVersion: version,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(result)
	}
	fmt.Printf("snapshot %s\n", result.ID)
	fmt.Printf("  files=%d dirs=%d symlinks=%d bytes=%d\n", result.Stats.Files, result.Stats.Dirs, result.Stats.Symlinks, result.Stats.Bytes)
	fmt.Printf("  chunks=%d chunkBytes=%d\n", result.Stats.Chunks, result.Stats.ChunkBytes)
	fmt.Printf("  newObjects=%d newBytes=%d reusedObjects=%d metaBytes=%d duration=%s\n",
		result.NewObjects, result.NewBytes, result.ReusedObjects, result.MetaBytes, result.Duration.Round(time.Millisecond))
	return nil
}

// runVerify checks every object of a snapshot.
func runVerify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	memoryBytes := fs.Int64("memory-bytes", 256<<20, "in-process cache size")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(true); err != nil {
		return err
	}
	id, err := globals.snapshotID()
	if err != nil {
		return err
	}
	local, err := store.OpenLocal(globals.store)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: *memoryBytes, DiskDir: globals.cache, DiskBytes: 512 << 20, VerifyDiskRead: true})
	if err != nil {
		return err
	}
	defer cache.Close()
	result, err := vfs.Verify(ctx, local, cache, id)
	if err != nil {
		return err
	}
	fmt.Printf("snapshot %s verified: trees=%d files=%d chunks=%d bytes=%d duration=%s\n",
		id, result.Trees, result.Files, result.Chunks, result.Bytes, result.Duration.Round(time.Millisecond))
	return nil
}

// runInspect serves stat, ls, and cat.
func runInspect(ctx context.Context, command string, args []string) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	memoryBytes := fs.Int64("memory-bytes", 64<<20, "in-process cache size")
	offset := fs.Int64("offset", 0, "first byte to read")
	length := fs.Int64("length", 0, "how many bytes to read; zero means to the end")
	showStats := fs.Bool("stats", false, "print what the read cost to stderr")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	path := fs.String("path", ".", "path inside the snapshot; the default is the workspace root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(true); err != nil {
		return err
	}
	id, err := globals.snapshotID()
	if err != nil {
		return err
	}
	local, err := store.OpenLocal(globals.store)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: *memoryBytes, DiskDir: globals.cache, DiskBytes: 512 << 20, VerifyDiskRead: true})
	if err != nil {
		return err
	}
	defer cache.Close()
	observer := &lastReadObserver{}
	volume, err := vfs.Open(ctx, vfs.Options{Snapshots: local, Objects: cache, ID: id, ReadOnly: true, Observer: observer})
	if err != nil {
		return err
	}
	defer volume.Close()

	switch command {
	case "stat":
		attr, err := volume.Stat(ctx, *path)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(attr)
		}
		fmt.Printf("path=%s kind=%s mode=%04o size=%d mtime=%s\n", *path, attr.Kind, attr.Mode, attr.Size, formatTime(attr.ModTime))
		if attr.LinkTarget != "" {
			fmt.Printf("target=%s\n", attr.LinkTarget)
		}
		return nil
	case "ls":
		entries, err := volume.ReadDir(ctx, *path)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(entries)
		}
		for _, entry := range entries {
			kind := "-"
			switch entry.Attr.Kind {
			case vfs.KindDir:
				kind = "d"
			case vfs.KindSymlink:
				kind = "l"
			}
			name := entry.Name
			if entry.Attr.Kind == vfs.KindSymlink {
				name += " -> " + entry.Attr.LinkTarget
			}
			fmt.Printf("%s %04o %10d %s %s\n", kind, entry.Attr.Mode, entry.Attr.Size, formatTime(entry.Attr.ModTime), name)
		}
		return nil
	default:
		handle, err := volume.Open(ctx, *path, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer handle.Close()
		attr, err := handle.Stat()
		if err != nil {
			return err
		}
		// A read at the end of the file yields nothing and succeeds; an offset
		// past the end is a typo, and exit 0 would hide it.
		if *offset < 0 {
			return fmt.Errorf("%w: negative offset %d", format.ErrInvalidRange, *offset)
		}
		if *offset > attr.Size {
			return fmt.Errorf("%w: offset %d is past the end of a %d byte file", format.ErrInvalidRange, *offset, attr.Size)
		}
		buf := make([]byte, 64<<10)
		position := *offset
		remaining := *length
		// --length 0 means "to the end"; a positive limit has to stop at zero,
		// which is not the same thing as a read that reached EOF.
		limited := remaining > 0
		for {
			want := int64(len(buf))
			if limited {
				if remaining <= 0 {
					break
				}
				if remaining < want {
					want = remaining
				}
			}
			n, err := handle.ReadAt(buf[:want], position)
			if n > 0 {
				if _, writeErr := os.Stdout.Write(buf[:n]); writeErr != nil {
					return writeErr
				}
				position += int64(n)
				if limited {
					remaining -= int64(n)
				}
			}
			if err != nil {
				if err == io.EOF {
					break
				}
				return err
			}
			if n == 0 {
				break
			}
		}
		if *showStats {
			stat := observer.last()
			fmt.Fprintf(os.Stderr, "read: bytes=%d fetched=%d blocks=%v cache_hit=%v\n",
				position-*offset, stat.bytes, stat.blocks, stat.hit)
		}
		return nil
	}
}

// lastReadObserver remembers the most recent read.
type lastReadObserver struct {
	mu     sync.Mutex
	latest readSummary
}

// readSummary is one read's cost.
type readSummary struct {
	bytes  int64
	blocks []uint32
	hit    bool
}

// Observe implements vfs.Observer.
func (o *lastReadObserver) Observe(ev vfs.Event) {
	if ev.Op != vfs.OpRead && ev.Op != vfs.OpReadAt {
		return
	}
	// A probe at the end of a file costs nothing and would hide the read that
	// actually moved data.
	if ev.Length == 0 {
		return
	}
	o.mu.Lock()
	o.latest = readSummary{bytes: ev.BytesFetched, blocks: ev.Blocks, hit: ev.CacheHit}
	o.mu.Unlock()
}

// last returns the most recent read summary.
func (o *lastReadObserver) last() readSummary {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.latest
}

// runRestore materializes a snapshot.
func runRestore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	target := fs.String("target", "", "directory to restore into (required)")
	memoryBytes := fs.Int64("memory-bytes", 128<<20, "in-process cache size")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(true); err != nil {
		return err
	}
	if *target == "" {
		return fmt.Errorf("--target is required")
	}
	id, err := globals.snapshotID()
	if err != nil {
		return err
	}
	local, err := store.OpenLocal(globals.store)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: *memoryBytes, DiskDir: globals.cache, DiskBytes: 512 << 20, VerifyDiskRead: true})
	if err != nil {
		return err
	}
	defer cache.Close()
	result, err := vfs.Restore(ctx, local, cache, id, vfs.RestoreOptions{Target: *target})
	if err != nil {
		return err
	}
	fmt.Printf("restored %s into %s: files=%d dirs=%d symlinks=%d bytes=%d duration=%s\n",
		id, *target, result.Files, result.Dirs, result.Symlinks, result.Bytes, result.Duration.Round(time.Millisecond))
	return nil
}

// runDiff compares two snapshots.
func runDiff(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	globals := &globalFlags{}
	globals.register(fs)
	base := fs.String("base", "", "base snapshot ID (required)")
	next := fs.String("next", "", "next snapshot ID (required)")
	memoryBytes := fs.Int64("memory-bytes", 64<<20, "in-process cache size")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := globals.validate(false); err != nil {
		return err
	}
	if *base == "" || *next == "" {
		return fmt.Errorf("--base and --next are required")
	}
	baseID, nextID := format.Digest(*base), format.Digest(*next)
	if !baseID.Valid() || !nextID.Valid() {
		return fmt.Errorf("both snapshot IDs must be SHA-256 digests")
	}
	local, err := store.OpenLocal(globals.store)
	if err != nil {
		return err
	}
	cache, err := store.OpenCache(store.CacheOptions{Source: local, MemoryBytes: *memoryBytes, VerifyDiskRead: true})
	if err != nil {
		return err
	}
	defer cache.Close()
	result, err := vfs.Diff(ctx, local, cache, baseID, nextID)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(result)
	}
	for _, item := range []struct {
		label string
		paths []string
	}{
		{"added", result.Added},
		{"removed", result.Removed},
		{"modified", result.Modified},
		{"type-changed", result.TypeChanged},
	} {
		if len(item.paths) == 0 {
			continue
		}
		fmt.Printf("%s (%d):\n", item.label, len(item.paths))
		for _, path := range item.paths {
			fmt.Printf("  %s\n", path)
		}
	}
	fmt.Printf("bytes: added=%d removed=%d modified=%d\n", result.AddedBytes, result.RemovedBytes, result.ModifiedBytes)
	return nil
}
