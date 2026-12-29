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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// applyEphemeralStorageDefault writes value as both the request and the limit of
// every container that declares neither, in the Pod about to be created.
//
// emptyDir sizeLimit is not a substitute: measured on this project's k3d Node
// (ext4 backing /var/lib/kubelet), a 64Mi sizeLimit accepted a 128Mi write and
// the Pod stayed Running, while a container-level ephemeral-storage limit
// evicted the same Pod. A container with no limit can therefore fill the Node's
// disk and take the kubelet — and every Sandbox on that Node — with it.
//
// Only the "declares neither" case is defaulted. Filling a limit in next to a
// user's larger request would make the Pod invalid, and the point here is a
// floor for unconfigured templates, not a policy over configured ones.
// The Sandbox object is left untouched: this shapes the Pod, so a later change
// to the flag does not rewrite the spec the user submitted.
func applyEphemeralStorageDefault(spec *corev1.PodSpec, value *resource.Quantity) {
	if spec == nil || value == nil || value.IsZero() {
		return
	}
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range containers {
			container := &containers[i]
			if declaresEphemeralStorage(container.Resources.Requests) ||
				declaresEphemeralStorage(container.Resources.Limits) {
				continue
			}
			if container.Resources.Requests == nil {
				container.Resources.Requests = corev1.ResourceList{}
			}
			if container.Resources.Limits == nil {
				container.Resources.Limits = corev1.ResourceList{}
			}
			request := value.DeepCopy()
			limit := value.DeepCopy()
			container.Resources.Requests[corev1.ResourceEphemeralStorage] = request
			container.Resources.Limits[corev1.ResourceEphemeralStorage] = limit
		}
	}
}

// declaresEphemeralStorage reports whether the resource list carries an
// ephemeral-storage entry.
func declaresEphemeralStorage(resources corev1.ResourceList) bool {
	_, declared := resources[corev1.ResourceEphemeralStorage]
	return declared
}
