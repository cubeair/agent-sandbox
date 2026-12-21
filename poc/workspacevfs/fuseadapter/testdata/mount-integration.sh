#!/bin/sh
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Mounts a workspace snapshot through /dev/fuse and checks it with system calls.
#
# The mount is only visible inside one user and mount namespace, so the test
# binary runs under unshare -Urm. That namespace has no fusermount helper, which
# is why the adapter mounts /dev/fuse directly.
set -eu

cd "$(dirname "$0")/.."

if [ ! -e /dev/fuse ]; then
	sudo -n mknod /dev/fuse c 10 229
fi
sudo -n chmod 666 /dev/fuse

binary="${TMPDIR:-/tmp}/wsvfs-fuse-mount.test"
CGO_ENABLED=0 go test -tags wsvfsfuse -c -o "$binary" . || exit 1
# subshell so the exit status of the test is the exit status of the script
unshare -Urm sh -c "WSVFS_IN_USERNS=1 '$binary' -test.run TestMountIntegration -test.v -test.timeout 180s"

# Run the whole test again through the helper path. With no fusermount installed
# the first attempt fails on the missing binary, so this pass is what exercises
# the direct-mount fallback end to end.
if ! command -v fusermount3 >/dev/null 2>&1 && ! command -v fusermount >/dev/null 2>&1 &&
	[ ! -x /bin/fusermount3 ] && [ ! -x /bin/fusermount ]; then
	echo "no fusermount installed; mounting through the helper path to exercise the direct-mount fallback"
	unshare -Urm sh -c "WSVFS_IN_USERNS=1 WSVFS_MOUNT_VIA_HELPER=1 '$binary' -test.run TestMountIntegration -test.v -test.timeout 180s"
else
	echo "fusermount is installed; the fallback branch runs in TestMountRetriesDirectWhenHelperIsMissing"
fi
