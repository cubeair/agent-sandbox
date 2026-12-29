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
	"fmt"
	"net/url"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/internal/capacity"
)

const (
	// WorkspaceVFSSidecarName is the native sidecar container that owns the VFS mount.
	WorkspaceVFSSidecarName = "workspace-vfs"
	// WorkspaceVFSDefaultMountPath is the workload-visible workspace path when unset.
	WorkspaceVFSDefaultMountPath = "/workspace"
	// WorkspaceVFSDebugAnnotation enables go-fuse debug logging for troubleshooting.
	WorkspaceVFSDebugAnnotation = "agents.x-k8s.io/workspace-vfs-debug"
	workspaceVFSVolumeName      = "workspace-vfs-workspace"
	workspaceVFSStoreVolumeName = "workspace-vfs-store"
	workspaceVFSControlVolume   = "workspace-vfs-control"
	workspaceVFSLocalVolumeName = "workspace-vfs-local"
	workspaceVFSControlPath     = "/run/ws-vfs"
	workspaceVFSRuntimeDir      = "/var/lib/ws-vfs"
	// The spool and cache are pod-local scratch; keeping them on an EmptyDir
	// avoids putting write amplification and tens of thousands of spool files
	// on the shared workspace PVC.
	workspaceVFSLocalDir = "/var/lib/ws-vfs-local"
)

// ApplyWorkspaceVFS injects the VFS sidecar and shared volumes into a Sandbox
// PodSpec when spec.workspace.vfs is set. The workload containers keep their
// existing security context; only the trusted sidecar mounts FUSE.
func ApplyWorkspaceVFS(spec *corev1.PodSpec, sandbox *sandboxv1beta1.Sandbox, trustedImage string) error {
	if sandbox == nil || sandbox.Spec.Workspace == nil || sandbox.Spec.Workspace.VFS == nil {
		return nil
	}
	vfs := sandbox.Spec.Workspace.VFS
	if vfs.StoreClaimName == "" {
		return fmt.Errorf("workspace.vfs.storeClaimName is required")
	}
	if vfs.Snapshot == "" && !vfs.SessionMode {
		return fmt.Errorf("workspace.vfs.snapshot is required unless sessionMode is set")
	}
	if vfs.SessionMode && vfs.SnapshotOnExit {
		return fmt.Errorf("workspace.vfs.snapshotOnExit is not supported in sessionMode")
	}
	if vfs.Image == "" {
		return fmt.Errorf("workspace.vfs.image is required")
	}
	// The sidecar runs privileged, so the image must never be tenant-chosen: the
	// controller only ever runs the image it was started with, and a CR naming
	// anything else is rejected instead of silently trusted.
	trusted := strings.TrimSpace(trustedImage)
	if trusted == "" {
		return fmt.Errorf("workspace.vfs requires the controller to be started with --workspace-vfs-image")
	}
	if vfs.Image != trusted {
		return fmt.Errorf("workspace.vfs.image %q does not match the controller workspace VFS image %q", vfs.Image, trusted)
	}
	if vfs.RemoteCAS != "" {
		parsed, err := url.Parse(vfs.RemoteCAS)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("workspace.vfs.remoteCas %q must be an http(s) URL with a host", vfs.RemoteCAS)
		}
	}
	mountPath := vfs.MountPath
	if mountPath == "" {
		mountPath = WorkspaceVFSDefaultMountPath
	}
	if !path.IsAbs(mountPath) || path.Clean(mountPath) != mountPath {
		return fmt.Errorf("workspace.vfs.mountPath %q must be an absolute clean path", vfs.MountPath)
	}
	if spec == nil {
		return fmt.Errorf("pod spec is nil")
	}
	for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
		if c.Name == WorkspaceVFSSidecarName {
			return fmt.Errorf("container name %q is reserved for the workspace VFS sidecar", WorkspaceVFSSidecarName)
		}
	}
	if len(spec.Containers) == 0 {
		return fmt.Errorf("workspace.vfs requires at least one workload container")
	}
	for _, volume := range spec.Volumes {
		switch volume.Name {
		case workspaceVFSVolumeName, workspaceVFSStoreVolumeName, workspaceVFSControlVolume, workspaceVFSLocalVolumeName:
			return fmt.Errorf("volume name %q is reserved for workspace.vfs", volume.Name)
		}
	}
	for i := range spec.Containers {
		for _, vm := range spec.Containers[i].VolumeMounts {
			if vm.MountPath == mountPath {
				return fmt.Errorf("container %q already mounts %q; choose a different workspace.vfs.mountPath", spec.Containers[i].Name, mountPath)
			}
		}
	}

	uid, gid, err := workspaceWorkloadIdentity(spec)
	if err != nil {
		return err
	}
	claimName := workspaceVFSClaimName(sandbox, vfs.StoreClaimName)

	spec.Volumes = append(spec.Volumes,
		corev1.Volume{
			Name: workspaceVFSVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		corev1.Volume{
			Name: workspaceVFSStoreVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName},
			},
		},
		corev1.Volume{
			Name: workspaceVFSControlVolume,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		corev1.Volume{
			Name: workspaceVFSLocalVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
	)

	args := []string{
		"--store=" + workspaceVFSRuntimeDir + "/store",
		"--spool=" + workspaceVFSLocalDir + "/spool",
		"--cache=" + workspaceVFSLocalDir + "/cache",
		// Compression is a property of the VFS store rather than a separate
		// knob: objects are small and mostly JSON or text, a compressed zstd
		// frame per object halves the PVC footprint, and the encoding is
		// self-describing per object, so an existing uncompressed store keeps
		// working.
		"--compress",
		fmt.Sprintf("--uid=%d", uid),
		fmt.Sprintf("--gid=%d", gid),
		"--allow-other",
		"--direct-mount",
		"--ready-file=" + workspaceVFSControlPath + "/ready",
		"--control-socket=" + workspaceVFSControlPath,
		"--termination-message-file=" + corev1.TerminationMessagePathDefault,
	}
	if vfs.SessionMode {
		args = append(args, "--session-root="+mountPath)
	} else {
		args = append(args,
			"--snapshot="+vfs.Snapshot,
			"--mountpoint="+mountPath,
			"--snapshot-id-file="+workspaceVFSRuntimeDir+"/out/snapshot.id",
		)
	}
	if vfs.ReadOnly {
		args = append(args, "--read-only")
	}
	if vfs.SnapshotOnExit {
		args = append(args, "--snapshot-on-exit")
	}
	if vfs.RemoteCAS != "" {
		args = append(args, "--remote-cas="+vfs.RemoteCAS)
	}
	if sandbox.Annotations[WorkspaceVFSDebugAnnotation] == "true" {
		args = append(args, "--debug")
	}

	binary := []string{"/bin/sh", "-c", "test -f " + workspaceVFSControlPath + "/ready"}
	sidecar := corev1.Container{
		Name:            WorkspaceVFSSidecarName,
		Image:           trusted,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/usr/local/bin/ws-vfs-fuse"},
		Args:            args,
		RestartPolicy:   ptr.To(corev1.ContainerRestartPolicyAlways),
		SecurityContext: &corev1.SecurityContext{
			// Bidirectional mount propagation is rejected by Kubernetes unless
			// the propagating container is privileged. The sidecar is a trusted
			// system component isolated from user workloads; production clusters
			// can later replace it with a CSI/device-plugin workspace volume.
			// It must also override any pod-level runAsNonRoot/runAsUser so the
			// mount and the persistent store are accessed as root. A privileged
			// container already receives /dev/fuse, so no hostPath device mount
			// is needed, and the sidecar root filesystem stays read-only.
			Privileged:             new(true),
			RunAsUser:              ptr.To[int64](0),
			RunAsGroup:             ptr.To[int64](0),
			RunAsNonRoot:           new(false),
			ReadOnlyRootFilesystem: new(true),
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: binary},
			},
			PeriodSeconds:    1,
			TimeoutSeconds:   2,
			FailureThreshold: 120,
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: binary},
			},
			PeriodSeconds:  2,
			TimeoutSeconds: 2,
		},
		Resources:                capacity.WorkspaceVFSSidecarResources(),
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      workspaceVFSStoreVolumeName,
				MountPath: workspaceVFSRuntimeDir,
			},
			{
				Name:      workspaceVFSControlVolume,
				MountPath: workspaceVFSControlPath,
			},
			{
				Name:      workspaceVFSLocalVolumeName,
				MountPath: workspaceVFSLocalDir,
			},
			{
				Name:             workspaceVFSVolumeName,
				MountPath:        mountPath,
				MountPropagation: ptr.To(corev1.MountPropagationBidirectional),
			},
		},
	}
	spec.InitContainers = append([]corev1.Container{sidecar}, spec.InitContainers...)

	for i := range spec.Containers {
		spec.Containers[i].VolumeMounts = append(spec.Containers[i].VolumeMounts,
			corev1.VolumeMount{
				Name:             workspaceVFSVolumeName,
				MountPath:        mountPath,
				MountPropagation: ptr.To(corev1.MountPropagationHostToContainer),
			},
			corev1.VolumeMount{
				Name:      workspaceVFSControlVolume,
				MountPath: workspaceVFSControlPath,
			},
		)
	}
	return nil
}

// workspaceVFSClaimName follows the Sandbox volumeClaimTemplate convention when
// the configured name is a template name; otherwise it is a literal PVC name.
func workspaceVFSClaimName(sandbox *sandboxv1beta1.Sandbox, name string) string {
	for _, tmpl := range sandbox.Spec.VolumeClaimTemplates {
		if tmpl.Name == name {
			return tmpl.Name + "-" + sandbox.Name
		}
	}
	return name
}

// workspaceWorkloadIdentity returns the uid/gid that FUSE should report for
// workspace entries so the unprivileged workload can read and write them.
func workspaceWorkloadIdentity(spec *corev1.PodSpec) (int64, int64, error) {
	var uid, gid *int64
	if spec.SecurityContext != nil {
		uid = spec.SecurityContext.RunAsUser
		gid = spec.SecurityContext.RunAsGroup
	}
	if len(spec.Containers) > 0 && spec.Containers[0].SecurityContext != nil {
		if spec.Containers[0].SecurityContext.RunAsUser != nil {
			uid = spec.Containers[0].SecurityContext.RunAsUser
		}
		if spec.Containers[0].SecurityContext.RunAsGroup != nil {
			gid = spec.Containers[0].SecurityContext.RunAsGroup
		}
	}
	if uid == nil {
		runAsNonRoot := false
		if spec.SecurityContext != nil && spec.SecurityContext.RunAsNonRoot != nil {
			runAsNonRoot = *spec.SecurityContext.RunAsNonRoot
		}
		if len(spec.Containers) > 0 && spec.Containers[0].SecurityContext != nil && spec.Containers[0].SecurityContext.RunAsNonRoot != nil {
			runAsNonRoot = *spec.Containers[0].SecurityContext.RunAsNonRoot
		}
		if runAsNonRoot {
			return 0, 0, fmt.Errorf("workspace.vfs requires an explicit runAsUser when runAsNonRoot is true")
		}
		uid = ptr.To[int64](0)
	}
	if gid == nil {
		gid = uid
	}
	return *uid, *gid, nil
}

// ComputeWorkspaceStatus derives status.workspace from the Pod's sidecar state
// and preserves a previously observed saved snapshot if the Pod is already gone.
func ComputeWorkspaceStatus(sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod, previous *sandboxv1beta1.WorkspaceStatus) *sandboxv1beta1.WorkspaceStatus {
	if sandbox == nil || sandbox.Spec.Workspace == nil || sandbox.Spec.Workspace.VFS == nil {
		return nil
	}
	status := &sandboxv1beta1.WorkspaceStatus{
		InitialSnapshot: sandbox.Spec.Workspace.VFS.Snapshot,
		Phase:           sandboxv1beta1.WorkspacePhaseStarting,
	}
	if previous != nil {
		if previous.SavedSnapshot != "" {
			status.SavedSnapshot = previous.SavedSnapshot
		}
		if previous.Phase != "" {
			status.Phase = previous.Phase
		}
	}
	if pod == nil {
		return status
	}
	sidecar := findContainerStatus(pod, WorkspaceVFSSidecarName)
	if sidecar == nil {
		if pod.Status.Phase == corev1.PodFailed {
			status.Phase = sandboxv1beta1.WorkspacePhaseFailed
		}
		return status
	}
	if sidecar.State.Terminated != nil {
		msg := strings.TrimSpace(sidecar.State.Terminated.Message)
		switch {
		case strings.HasPrefix(msg, "snapshot="):
			status.SavedSnapshot = strings.TrimPrefix(msg, "snapshot=")
			status.Phase = sandboxv1beta1.WorkspacePhaseSnapshotted
		case strings.HasPrefix(msg, "error="):
			status.Phase = sandboxv1beta1.WorkspacePhaseFailed
		case sidecar.State.Terminated.ExitCode != 0:
			status.Phase = sandboxv1beta1.WorkspacePhaseFailed
		default:
			if pod.Status.Phase == corev1.PodSucceeded {
				status.Phase = sandboxv1beta1.WorkspacePhaseCompleted
			}
		}
		return status
	}
	if sidecar.State.Running != nil && sidecar.Ready {
		status.Phase = sandboxv1beta1.WorkspacePhaseRunning
		return status
	}
	if sidecar.State.Waiting != nil && sidecar.State.Waiting.Reason == "CrashLoopBackOff" {
		status.Phase = sandboxv1beta1.WorkspacePhaseFailed
	}
	// A failed Pod without a successful sidecar snapshot is a failed workspace.
	if pod.Status.Phase == corev1.PodFailed && status.Phase != sandboxv1beta1.WorkspacePhaseSnapshotted {
		status.Phase = sandboxv1beta1.WorkspacePhaseFailed
	}
	if pod.Status.Phase == corev1.PodSucceeded && status.Phase != sandboxv1beta1.WorkspacePhaseSnapshotted {
		status.Phase = sandboxv1beta1.WorkspacePhaseCompleted
	}
	return status
}

func findContainerStatus(pod *corev1.Pod, name string) *corev1.ContainerStatus {
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == name {
			return &pod.Status.InitContainerStatuses[i]
		}
	}
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == name {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}
