# NFS transport: macOS acceptance checklist

This checklist is the only evidence that the NFS transport works on macOS.
A successful `GOOS=darwin go build`, passing unit tests on Linux, or a protocol
test against a loopback server does **not** count as evidence for any item
below. Every box needs a recorded run on a real Mac.

Record before starting:

| Field | Value |
| --- | --- |
| macOS version | |
| Chip (Apple silicon or Intel) | |
| Volume type and case sensitivity (`diskutil info /`) | |
| go-nfs version | v0.1.0 |
| `rsize` / `wsize` actually in effect (`nfsstat -m`) | |
| `actimeo` actually in effect | |
| Server commit | |

## Mount and metadata

- [ ] 1. `mount -t nfs -o port=P,mountport=P,vers=3,tcp,nolocks,noacl,nobrowse,nosuid,nodev,rsize=131072,wsize=131072,hard,intr,actimeo=1 localhost:/ /Volumes/wsvfs` succeeds, and `mount` shows `nfs` with those options. Record the actual `rsize`/`wsize`/`actimeo` from `nfsstat -m`.
- [ ] 2. `ls -la /Volumes/wsvfs` shows the complete virtual tree, including files that were never materialized, and the spool directory gains **no** files. This is the metadata-only claim: a new spool file means a listing read content.
- [ ] 3. `cat` the first 1 KiB of a 64 MiB file with `dd if=... bs=1024 count=1`; the spool grows by at most one chunk.

## Operations

- [ ] 4. `echo >> f`, `cp`, `mv`, `rm`, and `mkdir -p a/b/c` behave as they do on local APFS. Record any difference.
- [ ] 5. `truncate -s 0 f` takes effect. `chmod 600 f` succeeds and `ls -l` shows `600`; after remounting the same snapshot the mode is still `600`. `chown` fails with a permission error rather than succeeding silently. `touch`, `touch -m`, and `touch -t` succeed and the requested timestamp persists after remount and snapshot restore.
- [ ] 6. `git init && git add . && git commit` succeeds on the mount, and `git status` is correct afterwards.
- [ ] 7. `python3 -c "open('f').read()"`, `grep -r`, and `head -1` all work.
- [ ] 8. `find . -name '*.go' | head` does not trigger a full materialization. Record the spool size before and after, and the bytes fetched if the server reports them.
- [ ] 9. Case behavior matches the choice recorded in the design: with the case-fold switch on, `readme.md` finds `README.md`; with it off, it returns `ENOENT`. Record which happened; do not accept "it depends".
- [ ] 10. Durability: write with `sync`, then `kill -9` the server process before unmounting. The data loss follows the documented claim that COMMIT has no barrier. This item checks that the documentation is honest, not that data survives.

## Concurrency and teardown

- [ ] 11. Two processes append to the same file concurrently. The result may lose a write (documented), but the file must not be structurally corrupt and `cat` must still succeed.
- [ ] 12. `umount /Volumes/wsvfs` (or `diskutil unmount`) succeeds with no `Resource busy` left behind, and no process needs to be killed.
- [ ] 13. After unmounting, `snapshot` and `restore` absorb the spool correctly: every file written through the mount is present with the right bytes, and `restore` produces no case collision or symlink escape.
- [ ] 14. A second mount after restarting the server fails with stale handles until the client remounts; after remounting, the tree is readable again. This confirms the documented handle lifetime.

## Rules

- Any item that fails blocks the claim "macOS is supported". Record the command,
  the output, and the server log line; do not summarize a failure as "works".
- Do not tick an item that was only inferred from Linux behavior.
- Attach the filled table and the server log to the report that cites this
  checklist.
