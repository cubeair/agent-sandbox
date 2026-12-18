#!/usr/bin/env python3
# Per-operation latency probe for the workspace VFS profiling round.
# It walks whatever tree it is pointed at, so the same file runs on the source
# directory and on the mount. Timings are per syscall in nanoseconds.
import json
import os
import statistics
import sys
import time

ROOT = sys.argv[1] if len(sys.argv) > 1 else "."
OUT = sys.argv[2] if len(sys.argv) > 2 else "/tmp/opprobe.json"


def pct(values, p):
    if not values:
        return 0
    ordered = sorted(values)
    rank = max(1, min(len(ordered), int(round(len(ordered) * p + 0.5))))
    return ordered[rank - 1]


def summarize(values):
    return {
        "n": len(values),
        "p50us": pct(values, 0.50) / 1000.0,
        "p90us": pct(values, 0.90) / 1000.0,
        "p99us": pct(values, 0.99) / 1000.0,
        "maxus": (max(values) / 1000.0) if values else 0,
        "meanus": (statistics.fmean(values) / 1000.0) if values else 0,
    }


def timed(fn, repeat):
    samples = []
    for _ in range(repeat):
        start = time.perf_counter_ns()
        fn()
        samples.append(time.perf_counter_ns() - start)
    return samples


def timed_each(fn, paths):
    samples = []
    for path in paths:
        start = time.perf_counter_ns()
        fn(path)
        samples.append(time.perf_counter_ns() - start)
    return samples


# Pick probe targets from the tree. Sort names so both paths see the same files.
top_dirs = sorted(e for e in os.listdir(ROOT) if os.path.isdir(os.path.join(ROOT, e)))
files = []
for dirpath, dirnames, filenames in os.walk(ROOT):
    dirnames.sort()
    for name in sorted(filenames):
        path = os.path.join(dirpath, name)
        if os.path.islink(path):
            continue
        try:
            size = os.path.getsize(path)
        except OSError:
            continue
        files.append((os.path.relpath(path, ROOT), size))
    if len(files) > 4000:
        break
files.sort()
small = next((f for f in files if 1024 <= f[1] <= 65536), files[0] if files else None)
large = next((f for f in files if f[1] >= 1 << 20), small)
readdir_dir = top_dirs[0] if top_dirs else "."

result = {"root": os.path.abspath(ROOT), "files": len(files), "topDirs": len(top_dirs)}

# stat on many distinct files: metadata lookup, the cost a directory cache can hide.
stat_paths = [os.path.join(ROOT, f[0]) for f in files[:400]]
result["stat"] = summarize(timed_each(os.stat, stat_paths))

if small:
    small_path = os.path.join(ROOT, small[0])
    result["open"] = summarize(timed(lambda: os.close(os.open(small_path, os.O_RDONLY)), 200))
    fd = os.open(small_path, os.O_RDONLY)
    result["read4k"] = summarize(timed(lambda: (os.lseek(fd, 0, 0), os.read(fd, 4096)), 200))
    os.close(fd)

if large:
    large_path = os.path.join(ROOT, large[0])
    result["read1m"] = summarize(timed(lambda: open(large_path, "rb").read(1 << 20), 30))

result["readdir"] = summarize(timed(lambda: list(os.scandir(os.path.join(ROOT, readdir_dir))), 200))
result["lstat"] = summarize(timed_each(os.lstat, stat_paths[:500]))

# Cold path: one open+read+close per distinct file, the pattern a recursive
# search such as rg produces. Nothing is reused, so the kernel page cache and
# the FUSE page cache are both cold for every sample.
once_paths = [os.path.join(ROOT, f[0]) for f in files[:300]]


def read_once(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.read(fd, 65536)
    finally:
        os.close(fd)


result["read_once"] = summarize(timed_each(read_once, once_paths))
result["open_once"] = summarize(timed_each(lambda p: os.close(os.open(p, os.O_RDONLY)), once_paths))

with open(OUT, "w") as handle:
    json.dump(result, handle, indent=2, sort_keys=True)
print(json.dumps(result, sort_keys=True))
