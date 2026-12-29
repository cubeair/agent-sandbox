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

import "fmt"

// Mount options are fixed rather than configurable. Each one compensates for
// something the server does not implement, and a user who drops one gets a
// hang or a silently wrong answer rather than a slower mount.
const (
	// DarwinOptions is the option list for macOS, the primary path.
	// locallocks rather than nolocks: nolocks makes flock and fcntl return
	// ENOTSUP, which breaks tools such as Go and git. The server serves no NLM,
	// so the client satisfies locks locally for this single-user loopback mount.
	DarwinOptions = "vers=3,tcp,locallocks,noacl,nobrowse,nosuid,nodev," +
		"rsize=131072,wsize=131072,hard,intr,actimeo=1"

	// LinuxOptions is for a privileged Linux check. It is not a delivery
	// path; Linux uses the FUSE transport.
	LinuxOptions = "vers=3,tcp,nolock,noacl," +
		"rsize=131072,wsize=131072,hard,intr,actimeo=1"
)

// DurabilityWarning states the one behavior a user is most likely to assume
// wrongly.
const DurabilityWarning = `COMMIT is a no-op: the server pushes every WRITE to the workspace file, but it never calls fsync. A successful fsync() or sync on the client therefore does NOT mean the data is durable. A crash of this process, or a power loss, can still lose it.`

// DarwinMountCommand is the mount command to run on macOS. The mnt and nfs
// programs share one listener, so port and mountport are the same number and
// no rpcbind is involved.
func DarwinMountCommand(port int, mountpoint string) string {
	return fmt.Sprintf("mount -t nfs -o port=%d,mountport=%d,%s localhost:/ %s", port, port, DarwinOptions, mountpoint)
}

// LinuxMountCommand is the equivalent for a privileged Linux host.
func LinuxMountCommand(port int, mountpoint string) string {
	return fmt.Sprintf("mount -t nfs -o port=%d,mountport=%d,%s 127.0.0.1:/ %s", port, port, LinuxOptions, mountpoint)
}

// MountHelp explains the generated command. It is printed by the CLI and is
// quoted in the transport documentation so the reasons stay with the flags.
const MountHelp = `Mount options and why each one is required:

  vers=3       The server enables NFSv3 only. v4 uses COMPOUND and a
               different state machine; it is not implemented here.
  port/mountport  Both name the same listener. Passing them explicitly means
               the client never asks rpcbind, which this server does not run.
  locallocks   The server implements no NLM, so network locks cannot work.
               Locallocks satisfies flock/fcntl in the local VFS instead of
               failing with ENOTSUP; locks are not shared between clients.
  noacl        No NFSACL side program is served.
  nobrowse     Stops Finder and Spotlight from walking the whole tree, which
               would turn a metadata-only mount into a full materialization.
  actimeo=1    NFSv3 has no server-side attribute timeout. One second is the
               balance between seeing another process's change and not
               re-fetching metadata on every call.
  hard,intr    A soft mount returns EIO when the server is slow, which turns
               a stall into silent data corruption.
  rsize/wsize=131072
               Matches the server's advertised transfer sizes and keeps the
               request count down.

Known limitations:

  * ` + DurabilityWarning + `
  * Concurrent O_APPEND from two processes can lose a write. NFSv3 has no
    append primitive, so a client does GETATTR then WRITE.
  * A restart of the server invalidates every handle: the client must unmount
    and mount again.
  * mknod and link are not registered. The procedures answer NFS3ERR_ACCES
    because the upstream server maps "no UnixChange implementation" to that
    status; the design's preferred NFS3ERR_NOTSUPP would need a change in the
    library.
  * chown is refused because a snapshot records no owner. chmod and
    modification times are stored and persist in the snapshot; atime shares
    the same single timestamp.
  * macOS turns xattr/provenance into AppleDouble ._* files because NFSv3 has
    no native xattr operation. They are real workspace files; ignore ._* in
    git if the sidecars are unwanted.
`
