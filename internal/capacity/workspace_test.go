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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

func workspaceTestPodSpec() *corev1.PodSpec {
	return &corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "workload",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
		}},
	}
}

func TestWorkspaceVFSResourcesAndCost(t *testing.T) {
	pod := workspaceTestPodSpec()
	baseReq, err := PodRequirements(pod)
	if err != nil {
		t.Fatalf("PodRequirements: %v", err)
	}
	plainReq, err := PodRequirementsWithWorkspace(pod, nil)
	if err != nil || plainReq != baseReq {
		t.Fatalf("nil workspace changed requirements: got %+v err=%v want %+v", plainReq, err, baseReq)
	}
	vfs := &sandboxv1beta1.WorkspaceSpec{VFS: &sandboxv1beta1.WorkspaceVFS{StoreClaimName: "s", Snapshot: "x", Image: "i"}}
	withReq, err := PodRequirementsWithWorkspace(pod, vfs)
	if err != nil {
		t.Fatalf("PodRequirementsWithWorkspace: %v", err)
	}
	wantReq := baseReq.Add(WorkspaceSidecarCost())
	if withReq != wantReq {
		t.Fatalf("requirements = %+v, want %+v", withReq, wantReq)
	}
	if got := withReq.MilliCPU - baseReq.MilliCPU; got != WorkspaceVFSSidecarCPULimitMilli {
		t.Fatalf("sidecar cpu delta = %d, want %d", got, WorkspaceVFSSidecarCPULimitMilli)
	}
	if got := withReq.Memory - baseReq.Memory; got != WorkspaceVFSSidecarMemoryLimitBytes {
		t.Fatalf("sidecar memory delta = %d, want %d", got, WorkspaceVFSSidecarMemoryLimitBytes)
	}
	baseTemplate := TemplateCost(pod)
	if got := TemplateCostWithWorkspace(pod, nil); got != baseTemplate {
		t.Fatalf("nil workspace changed template cost: got %+v want %+v", got, baseTemplate)
	}
	if got := TemplateCostWithWorkspace(pod, vfs); got != baseTemplate.Add(WorkspaceSidecarCost()) {
		t.Fatalf("template cost = %+v, want %+v", got, baseTemplate.Add(WorkspaceSidecarCost()))
	}
	sidecar := WorkspaceVFSSidecarResources()
	if sidecar.Requests.Cpu().MilliValue() != WorkspaceVFSSidecarCPURequestMilli ||
		sidecar.Limits.Cpu().MilliValue() != WorkspaceVFSSidecarCPULimitMilli ||
		sidecar.Requests.Memory().Value() != WorkspaceVFSSidecarMemoryRequestBytes ||
		sidecar.Limits.Memory().Value() != WorkspaceVFSSidecarMemoryLimitBytes {
		t.Fatalf("unexpected sidecar resources: %+v", sidecar)
	}
}
