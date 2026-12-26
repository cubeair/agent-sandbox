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

package v1beta1

// WorkspaceSpec configures how the Sandbox gets its workspace filesystem.
// It is experimental and disabled when nil.
type WorkspaceSpec struct {
	// vfs serves the workspace from a VFS snapshot through a sandbox-owned
	// sidecar. The workload container keeps its unprivileged security context
	// and sees an ordinary directory at mountPath.
	// +optional
	VFS *WorkspaceVFS `json:"vfs,omitempty"`
}

// WorkspaceVFS describes the VFS-backed workspace runtime.
type WorkspaceVFS struct {
	// storeClaimName names the persistent volume holding the VFS object store.
	// If a volumeClaimTemplate with the same name exists in this Sandbox's spec,
	// the controller uses the generated claim "<name>-<sandbox>"; otherwise the
	// value is used as the literal PVC name (for a pre-seeded shared store).
	// +kubebuilder:validation:MinLength=1
	StoreClaimName string `json:"storeClaimName"`

	// snapshot is the immutable VFS snapshot ID mounted when the Sandbox starts.
	// It is required in single-mount mode and ignored in session mode, where a
	// driver mounts and snapshots each session workspace on demand.
	// +optional
	Snapshot string `json:"snapshot,omitempty"`

	// image is the container image that provides the ws-vfs-fuse runtime.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// mountPath is where workload containers see the mounted workspace.
	// Defaults to /workspace. In session mode it is the root directory under
	// which per-session workspaces are mounted.
	// +kubebuilder:validation:Pattern=`^/`
	// +kubebuilder:default=/workspace
	// +optional
	MountPath string `json:"mountPath,omitempty"`

	// sessionMode starts the sidecar without a fixed snapshot and lets an
	// external workspace driver mount and snapshot one workspace per session
	// over the control socket. Used by multi-session runtimes such as Chamber.
	// +optional
	SessionMode bool `json:"sessionMode,omitempty"`

	// readOnly mounts the snapshot read-only and rejects mutations.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`

	// snapshotOnExit saves the overlay as a new snapshot when the runtime
	// terminates. The resulting snapshot ID is reported in status.workspace.
	// +optional
	SnapshotOnExit bool `json:"snapshotOnExit,omitempty"`

	// remoteCAS is the HTTP URL of a shared content-addressed store. When set,
	// the sidecar reads objects from it and pushes new objects and snapshot
	// headers there, so pods with separate local stores can mount snapshots
	// written by each other. The local store stays the per-pod write cache.
	// +kubebuilder:validation:Pattern=`^https?://`
	// +optional
	RemoteCAS string `json:"remoteCas,omitempty"`
}

// WorkspacePhase summarizes the lifecycle of a VFS-backed workspace.
type WorkspacePhase string

const (
	WorkspacePhaseStarting    WorkspacePhase = "Starting"
	WorkspacePhaseRunning     WorkspacePhase = "Running"
	WorkspacePhaseSnapshotted WorkspacePhase = "Snapshotted"
	WorkspacePhaseCompleted   WorkspacePhase = "Completed"
	WorkspacePhaseFailed      WorkspacePhase = "Failed"
)

// WorkspaceStatus reports the observed workspace snapshot state.
type WorkspaceStatus struct {
	// initialSnapshot is the snapshot the Sandbox was created with.
	// +optional
	InitialSnapshot string `json:"initialSnapshot,omitempty"`

	// savedSnapshot is the snapshot written when the VFS runtime exited.
	// +optional
	SavedSnapshot string `json:"savedSnapshot,omitempty"`

	// phase is Starting, Running, Snapshotted, Completed, or Failed.
	// +optional
	Phase WorkspacePhase `json:"phase,omitempty"`
}
