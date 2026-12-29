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

package controllers

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

func workspaceTestSandbox() *sandboxv1beta1.Sandbox {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-sandbox", Namespace: "default"},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				Workspace: &sandboxv1beta1.WorkspaceSpec{
					VFS: &sandboxv1beta1.WorkspaceVFS{
						StoreClaimName: "workspace-store",
						Snapshot:       "snap-initial",
						Image:          "wsvfs-runtime:phase1",
						MountPath:      "/workspaces",
						SnapshotOnExit: true,
					},
				},
			},
		},
	}
	sandbox.Spec.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
		{EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "workspace-store"}},
	}
	return sandbox
}

func TestApplyWorkspaceVFSInjectsSidecarAndSharedMounts(t *testing.T) {
	sandbox := workspaceTestSandbox()
	spec := &corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{
			RunAsUser:  ptr.To[int64](1000),
			RunAsGroup: ptr.To[int64](1001),
		},
		Containers: []corev1.Container{{
			Name:    "chamber",
			Image:   "busybox",
			Command: []string{"sh", "-c", "cat /workspaces/hello"},
		}},
	}
	if err := ApplyWorkspaceVFS(spec, sandbox, "wsvfs-runtime:phase1"); err != nil {
		t.Fatalf("ApplyWorkspaceVFS: %v", err)
	}
	if len(spec.InitContainers) != 1 {
		t.Fatalf("expected one native sidecar init container, got %d", len(spec.InitContainers))
	}
	sidecar := spec.InitContainers[0]
	if sidecar.Name != WorkspaceVFSSidecarName {
		t.Fatalf("sidecar name = %q", sidecar.Name)
	}
	if sidecar.RestartPolicy == nil || *sidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Fatalf("sidecar must be a restartable init container")
	}
	if sidecar.SecurityContext == nil || sidecar.SecurityContext.Privileged == nil || !*sidecar.SecurityContext.Privileged {
		t.Fatalf("sidecar must be privileged for Bidirectional mount propagation")
	}
	if sidecar.SecurityContext.RunAsUser == nil || *sidecar.SecurityContext.RunAsUser != 0 ||
		sidecar.SecurityContext.RunAsGroup == nil || *sidecar.SecurityContext.RunAsGroup != 0 ||
		sidecar.SecurityContext.RunAsNonRoot == nil || *sidecar.SecurityContext.RunAsNonRoot ||
		sidecar.SecurityContext.ReadOnlyRootFilesystem == nil || !*sidecar.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatalf("sidecar security context must be root + read-only root filesystem: %+v", sidecar.SecurityContext)
	}
	if len(spec.Volumes) != 4 {
		t.Fatalf("expected workspace/store/control/local volumes only (no hostPath), got %+v", spec.Volumes)
	}
	for _, v := range spec.Volumes {
		if v.HostPath != nil {
			t.Fatalf("workspace injection must not add hostPath volume: %+v", v)
		}
		if v.Name == workspaceVFSLocalVolumeName && v.EmptyDir == nil {
			t.Fatalf("local spool/cache volume must be EmptyDir: %+v", v)
		}
	}
	if sidecar.StartupProbe == nil {
		t.Fatalf("sidecar needs a startup probe to gate workload start")
	}
	joined := strings.Join(sidecar.Args, " ")
	for _, want := range []string{"--snapshot=snap-initial", "--uid=1000", "--gid=1001", "--snapshot-on-exit", "--allow-other", "--mountpoint=/workspace", "--compress", "--spool=" + workspaceVFSLocalDir + "/spool", "--cache=" + workspaceVFSLocalDir + "/cache"} {
		if !strings.Contains(joined, want) {
			t.Errorf("sidecar args missing %q: %s", want, joined)
		}
	}

	// The sidecar owns the Bidirectional propagation while workload containers
	// only receive the propagated mount and never get privileges or /dev/fuse.
	workload := spec.Containers[0]
	if workload.SecurityContext != nil && workload.SecurityContext.Privileged != nil && *workload.SecurityContext.Privileged {
		t.Fatalf("workload container must remain unprivileged")
	}
	var shared, control bool
	for _, vm := range workload.VolumeMounts {
		if vm.MountPath == "/workspaces" {
			shared = true
			if vm.MountPropagation == nil || *vm.MountPropagation != corev1.MountPropagationHostToContainer {
				t.Errorf("workload workspace mount propagation = %v", vm.MountPropagation)
			}
		}
		if vm.MountPath == "/dev/fuse" {
			t.Errorf("workload container must not mount /dev/fuse")
		}
		if vm.MountPath == workspaceVFSControlPath {
			control = true
		}
	}
	if !shared || !control {
		t.Fatalf("workload mounts shared=%v control=%v; want both", shared, control)
	}
	var sidecarShared, sidecarStore bool
	for _, vm := range sidecar.VolumeMounts {
		switch vm.Name {
		case workspaceVFSVolumeName:
			sidecarShared = true
			if vm.MountPropagation == nil || *vm.MountPropagation != corev1.MountPropagationBidirectional {
				t.Errorf("sidecar workspace mount propagation = %v", vm.MountPropagation)
			}
		case workspaceVFSStoreVolumeName:
			sidecarStore = true
		case "workspace-vfs-fuse":
			t.Errorf("sidecar must not need a hostPath fuse device mount")
		}
	}
	if !sidecarShared || !sidecarStore {
		t.Fatalf("sidecar mounts shared=%v store=%v; want both", sidecarShared, sidecarStore)
	}

	volumes := map[string]corev1.Volume{}
	for _, v := range spec.Volumes {
		volumes[v.Name] = v
	}
	claim := volumes[workspaceVFSStoreVolumeName].PersistentVolumeClaim
	if claim == nil || claim.ClaimName != "workspace-store-ws-sandbox" {
		t.Fatalf("store claim = %+v, want generated workspace-store-ws-sandbox", claim)
	}
}

func TestApplyWorkspaceVFSLiteralClaimAndRejectsBadConfig(t *testing.T) {
	sandbox := workspaceTestSandbox()
	sandbox.Spec.VolumeClaimTemplates = nil
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "chamber"}}}
	if err := ApplyWorkspaceVFS(spec, sandbox, "wsvfs-runtime:phase1"); err != nil {
		t.Fatalf("ApplyWorkspaceVFS: %v", err)
	}
	for _, v := range spec.Volumes {
		if v.Name == workspaceVFSStoreVolumeName && (v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "workspace-store") {
			t.Fatalf("literal claim not used: %+v", v.PersistentVolumeClaim)
		}
	}

	cases := []struct {
		name   string
		mutate func(*sandboxv1beta1.Sandbox, *corev1.PodSpec)
	}{
		{name: "missing claim", mutate: func(s *sandboxv1beta1.Sandbox, _ *corev1.PodSpec) { s.Spec.Workspace.VFS.StoreClaimName = "" }},
		{name: "missing snapshot", mutate: func(s *sandboxv1beta1.Sandbox, _ *corev1.PodSpec) { s.Spec.Workspace.VFS.Snapshot = "" }},
		{name: "missing image", mutate: func(s *sandboxv1beta1.Sandbox, _ *corev1.PodSpec) { s.Spec.Workspace.VFS.Image = "" }},
		{name: "relative mount path", mutate: func(s *sandboxv1beta1.Sandbox, _ *corev1.PodSpec) { s.Spec.Workspace.VFS.MountPath = "workspaces" }},
		{name: "remote cas without scheme", mutate: func(s *sandboxv1beta1.Sandbox, _ *corev1.PodSpec) { s.Spec.Workspace.VFS.RemoteCAS = "cas:9100" }},
		{name: "remote cas unsupported scheme", mutate: func(s *sandboxv1beta1.Sandbox, _ *corev1.PodSpec) { s.Spec.Workspace.VFS.RemoteCAS = "ftp://cas:9100" }},
		{name: "remote cas missing host", mutate: func(s *sandboxv1beta1.Sandbox, _ *corev1.PodSpec) { s.Spec.Workspace.VFS.RemoteCAS = "http:///cas" }},
		{name: "reserved container name", mutate: func(_ *sandboxv1beta1.Sandbox, p *corev1.PodSpec) {
			p.Containers = append(p.Containers, corev1.Container{Name: WorkspaceVFSSidecarName})
		}},
		{name: "conflicting workload mount", mutate: func(_ *sandboxv1beta1.Sandbox, p *corev1.PodSpec) {
			p.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "other", MountPath: "/workspaces"}}
		}},
		{name: "nonroot without uid", mutate: func(_ *sandboxv1beta1.Sandbox, p *corev1.PodSpec) {
			p.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: new(true)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := workspaceTestSandbox()
			spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "chamber"}}}
			tc.mutate(s, spec)
			if err := ApplyWorkspaceVFS(spec, s, "wsvfs-runtime:phase1"); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Read-only workspaces pass the flag through to the sidecar.
	roSandbox := workspaceTestSandbox()
	roSandbox.Spec.Workspace.VFS.ReadOnly = true
	roSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "chamber"}}}
	if err := ApplyWorkspaceVFS(roSpec, roSandbox, "wsvfs-runtime:phase1"); err != nil {
		t.Fatalf("read-only ApplyWorkspaceVFS: %v", err)
	}
	if !strings.Contains(strings.Join(roSpec.InitContainers[0].Args, " "), "--read-only") {
		t.Fatalf("read-only workspace did not pass --read-only: %v", roSpec.InitContainers[0].Args)
	}

	// A configured remote CAS is passed to the sidecar so pods share snapshots.
	remoteSandbox := workspaceTestSandbox()
	remoteSandbox.Spec.Workspace.VFS.RemoteCAS = "http://cas.air.svc:9100"
	remoteSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "chamber"}}}
	if err := ApplyWorkspaceVFS(remoteSpec, remoteSandbox, "wsvfs-runtime:phase1"); err != nil {
		t.Fatalf("remote CAS ApplyWorkspaceVFS: %v", err)
	}
	if !strings.Contains(strings.Join(remoteSpec.InitContainers[0].Args, " "), "--remote-cas=http://cas.air.svc:9100") {
		t.Fatalf("remote CAS not passed to sidecar: %v", remoteSpec.InitContainers[0].Args)
	}

	// Nil workspace leaves the PodSpec untouched.
	plain := &corev1.PodSpec{Containers: []corev1.Container{{Name: "chamber"}}}
	if err := ApplyWorkspaceVFS(plain, &sandboxv1beta1.Sandbox{}, "wsvfs-runtime:phase1"); err != nil {
		t.Fatalf("nil workspace: %v", err)
	}
	if len(plain.InitContainers) != 0 || len(plain.Volumes) != 0 {
		t.Fatalf("nil workspace mutated pod: %+v", plain)
	}
}

func TestComputeWorkspaceStatus(t *testing.T) {
	sandbox := workspaceTestSandbox()
	if got := ComputeWorkspaceStatus(&sandboxv1beta1.Sandbox{}, nil, nil); got != nil {
		t.Fatalf("plain sandbox status = %+v, want nil", got)
	}
	noPod := ComputeWorkspaceStatus(sandbox, nil, nil)
	if noPod == nil || noPod.InitialSnapshot != "snap-initial" || noPod.Phase != sandboxv1beta1.WorkspacePhaseStarting {
		t.Fatalf("no pod status = %+v", noPod)
	}
	running := &corev1.Pod{
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name:  WorkspaceVFSSidecarName,
				Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	if got := ComputeWorkspaceStatus(sandbox, running, nil); got.Phase != sandboxv1beta1.WorkspacePhaseRunning {
		t.Fatalf("running phase = %q", got.Phase)
	}
	snapshottedPod := &corev1.Pod{
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: WorkspaceVFSSidecarName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 0,
					Message:  "snapshot=snap-next\n",
				}},
			}},
		},
	}
	got := ComputeWorkspaceStatus(sandbox, snapshottedPod, nil)
	if got.Phase != sandboxv1beta1.WorkspacePhaseSnapshotted || got.SavedSnapshot != "snap-next" {
		t.Fatalf("snapshotted status = %+v", got)
	}
	failedPod := &corev1.Pod{
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: WorkspaceVFSSidecarName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 1,
					Message:  "error=disk full\n",
				}},
			}},
		},
	}
	if got := ComputeWorkspaceStatus(sandbox, failedPod, nil); got.Phase != sandboxv1beta1.WorkspacePhaseFailed {
		t.Fatalf("failed phase = %q", got.Phase)
	}
	// Once observed, the saved snapshot survives Pod deletion.
	preserved := ComputeWorkspaceStatus(sandbox, nil, got)
	if preserved.SavedSnapshot != "snap-next" {
		t.Fatalf("saved snapshot lost: %+v", preserved)
	}
}

// The sidecar runs privileged, so its image must never be tenant-selected: the
// CR may only name the image the controller was started with.
func TestApplyWorkspaceVFSRejectsTenantSelectedSidecarImage(t *testing.T) {
	sandbox := workspaceTestSandbox()
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "chamber"}}}

	sandbox.Spec.Workspace.VFS.Image = "evil/root:latest"
	if err := ApplyWorkspaceVFS(spec, sandbox, "wsvfs-runtime:phase1"); err == nil ||
		!strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched image err = %v", err)
	}
	if len(spec.InitContainers) != 0 {
		t.Fatalf("a rejected Sandbox must not get a sidecar")
	}

	sandbox.Spec.Workspace.VFS.Image = "wsvfs-runtime:phase1"
	if err := ApplyWorkspaceVFS(spec, sandbox, ""); err == nil ||
		!strings.Contains(err.Error(), "--workspace-vfs-image") {
		t.Fatalf("controller without a trusted image err = %v", err)
	}
}
