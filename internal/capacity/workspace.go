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

package capacity

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

const (
	// WorkspaceVFSSidecarCPURequestMilli is the sidecar CPU request.
	WorkspaceVFSSidecarCPURequestMilli int64 = 100
	// WorkspaceVFSSidecarMemoryRequestBytes is the sidecar memory request.
	WorkspaceVFSSidecarMemoryRequestBytes int64 = 128 << 20
	// WorkspaceVFSSidecarCPULimitMilli is the sidecar CPU limit. Snapshotting
	// hashes and writes workspace content; 100m throttled a 10MB+200-file
	// snapshot to ~640ms. 300m leaves burst headroom while keeping a 4-member
	// fanout within a 10-CPU node's admission budget: the template already
	// admits 3 x 2000m plus the workbench pod, and 4 members at 2200m no longer
	// fit (measured: 4th claim InsufficientCapacity at 500m).
	WorkspaceVFSSidecarCPULimitMilli int64 = 300
	// WorkspaceVFSSidecarMemoryLimitBytes is the sidecar memory limit. The
	// process holds a 64MiB memory cache plus snapshot packs and concurrent
	// chunk buffers; 128MiB caused GC pressure, while 256MiB still fits four
	// members on a 16GiB node.
	WorkspaceVFSSidecarMemoryLimitBytes int64 = 256 << 20
)

// WorkspaceVFSSidecarResources returns the resources the controller injects
// for the VFS sidecar. Capacity accounting must reserve the same cost that the
// Pod created by the controller actually declares.
func WorkspaceVFSSidecarResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewMilliQuantity(WorkspaceVFSSidecarCPURequestMilli, resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(WorkspaceVFSSidecarMemoryRequestBytes, resource.BinarySI),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewMilliQuantity(WorkspaceVFSSidecarCPULimitMilli, resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(WorkspaceVFSSidecarMemoryLimitBytes, resource.BinarySI),
		},
	}
}

// WorkspaceSidecarCost is the ledger cost of the injected VFS sidecar: the
// larger of its request and limit on each dimension.
func WorkspaceSidecarCost() Resource {
	return Resource{
		MilliCPU: max(WorkspaceVFSSidecarCPULimitMilli, WorkspaceVFSSidecarCPURequestMilli),
		Memory:   max(WorkspaceVFSSidecarMemoryLimitBytes, WorkspaceVFSSidecarMemoryRequestBytes),
	}
}

// PodRequirementsWithWorkspace is PodRequirements plus the resources injected
// for spec.workspace.vfs. Without a VFS workspace it matches PodRequirements.
func PodRequirementsWithWorkspace(spec *corev1.PodSpec, workspace *sandboxv1beta1.WorkspaceSpec) (Resource, error) {
	req, err := PodRequirements(spec)
	if err != nil {
		return Resource{}, err
	}
	if workspace != nil && workspace.VFS != nil {
		req = req.Add(WorkspaceSidecarCost())
	}
	return req, nil
}

// TemplateCostWithWorkspace is TemplateCost plus the resources injected for
// spec.workspace.vfs.
func TemplateCostWithWorkspace(spec *corev1.PodSpec, workspace *sandboxv1beta1.WorkspaceSpec) Resource {
	cost := TemplateCost(spec)
	if workspace != nil && workspace.VFS != nil {
		cost = cost.Add(WorkspaceSidecarCost())
	}
	return cost
}
