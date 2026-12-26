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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func ephemeralStorageQuantity(t *testing.T, value string) *resource.Quantity {
	t.Helper()
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		t.Fatalf("parse %q: %v", value, err)
	}
	return &quantity
}

// TestApplyEphemeralStorageDefaultFillsUndeclared covers the floor itself: a
// container that declares neither a request nor a limit gets both, so it cannot
// fill the Node's disk unnoticed.
func TestApplyEphemeralStorageDefaultFillsUndeclared(t *testing.T) {
	limit := ephemeralStorageQuantity(t, "512Mi")
	spec := &corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init"}},
		Containers:     []corev1.Container{{Name: "agent"}},
	}

	applyEphemeralStorageDefault(spec, limit)

	for _, container := range append(spec.InitContainers, spec.Containers...) {
		if got := container.Resources.Requests[corev1.ResourceEphemeralStorage]; got.Cmp(*limit) != 0 {
			t.Errorf("%s request = %s, want %s", container.Name, got.String(), limit.String())
		}
		if got := container.Resources.Limits[corev1.ResourceEphemeralStorage]; got.Cmp(*limit) != 0 {
			t.Errorf("%s limit = %s, want %s", container.Name, got.String(), limit.String())
		}
	}
}

// TestApplyEphemeralStorageDefaultLeavesDeclaredContainersAlone covers the
// user-configured case: writing a smaller limit next to a larger request (or
// overriding a deliberate value) would either make the Pod invalid or silently
// change what the template asked for.
func TestApplyEphemeralStorageDefaultLeavesDeclaredContainersAlone(t *testing.T) {
	limit := ephemeralStorageQuantity(t, "512Mi")
	declared := ephemeralStorageQuantity(t, "2Gi")
	spec := &corev1.PodSpec{Containers: []corev1.Container{
		{
			Name: "request-only",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: *declared},
			},
		},
		{
			Name: "limit-only",
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceEphemeralStorage: *declared},
			},
		},
	}}

	applyEphemeralStorageDefault(spec, limit)

	for _, container := range spec.Containers {
		if got, ok := container.Resources.Limits[corev1.ResourceEphemeralStorage]; ok && got.Cmp(*declared) != 0 {
			t.Errorf("%s limit = %s, want the declared %s", container.Name, got.String(), declared.String())
		}
		if got, ok := container.Resources.Requests[corev1.ResourceEphemeralStorage]; ok && got.Cmp(*declared) != 0 {
			t.Errorf("%s request = %s, want the declared %s", container.Name, got.String(), declared.String())
		}
	}
	if _, ok := spec.Containers[0].Resources.Limits[corev1.ResourceEphemeralStorage]; ok {
		t.Errorf("a container that declared only a request must not get a limit")
	}
	if _, ok := spec.Containers[1].Resources.Requests[corev1.ResourceEphemeralStorage]; ok {
		t.Errorf("a container that declared only a limit must not get a request")
	}
}

// TestApplyEphemeralStorageDefaultDisabled covers the off switch: an unset or
// zero value must leave the Pod spec byte-identical to the template.
func TestApplyEphemeralStorageDefaultDisabled(t *testing.T) {
	zero := resource.Quantity{}
	for _, value := range []*resource.Quantity{nil, &zero} {
		spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "agent"}}}
		applyEphemeralStorageDefault(spec, value)
		if len(spec.Containers[0].Resources.Requests) != 0 || len(spec.Containers[0].Resources.Limits) != 0 {
			t.Errorf("value %v must not touch the container resources", value)
		}
	}
}
