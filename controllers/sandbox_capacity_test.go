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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

func capacityNode(cpu, memory string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpu),
				corev1.ResourceMemory: resource.MustParse(memory),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

func capacitySandbox(name string, uid types.UID, created time.Time) *sandboxv1beta1.Sandbox {
	return &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			UID:               uid,
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "agent",
							Image: "busybox:1.36",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("128Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("4Gi"),
								},
							},
						}},
					},
				},
			},
		},
	}
}

func capacityCondition(t *testing.T, sandbox *sandboxv1beta1.Sandbox) *metav1.Condition {
	t.Helper()
	condition := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionCapacityAvailable))
	require.NotNil(t, condition, "expected a CapacityAvailable condition")
	return condition
}

// TestAdmitCapacityQueuesBeyondBudget covers the oversubscription this gate
// exists to stop: two Sandboxes that each fit pass the scheduler, but their
// declared limits together exceed the Node.
func TestAdmitCapacityQueuesBeyondBudget(t *testing.T) {
	now := time.Now()
	admitted := capacitySandbox("sb-1", "uid-1", now)
	waiting := capacitySandbox("sb-2", "uid-2", now.Add(500*time.Millisecond))
	queued := capacitySandbox("sb-3", "uid-3", now.Add(time.Second))
	// 6C/7Gi holds one 2C/4Gi Sandbox, but not two.
	c := newFakeClient(capacityNode("6", "7Gi"), admitted, waiting, queued)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}

	first := admitted.DeepCopy()
	pod, _, err := r.reconcilePod(t.Context(), first, NameHash(admitted.Name), nil)
	require.NoError(t, err)
	require.NotNil(t, pod, "the first Sandbox fits and must get a Pod: %+v", first.Status.Conditions)

	// sb-3 is created last but reconciled first. sb-2 is already waiting ahead of
	// it, so sb-3 must not take the capacity sb-2 is queued for.
	last := queued.DeepCopy()
	pod, requeue, err := r.reconcilePod(t.Context(), last, NameHash(last.Name), nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Equal(t, capacityRetryDelays[0], requeue)
	condition := capacityCondition(t, last)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, sandboxv1beta1.SandboxReasonInsufficientCapacity, condition.Reason)
	require.Contains(t, condition.Message, "queue position 2")

	// sb-2 is next in line, and is refused on cost alone.
	next := waiting.DeepCopy()
	pod, _, err = r.reconcilePod(t.Context(), next, NameHash(next.Name), nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Contains(t, capacityCondition(t, next).Message, "queue position 1")
}

func TestAdmitCapacityReportsQueuePosition(t *testing.T) {
	now := time.Now()
	older := capacitySandbox("sb-1", "uid-1", now)
	newer := capacitySandbox("sb-2", "uid-2", now.Add(time.Second))
	c := newFakeClient(capacityNode("2", "4Gi"), older, newer)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}

	// The older Sandbox is exactly the budget, so it is admitted.
	_, _, err := r.reconcilePod(t.Context(), older.DeepCopy(), NameHash(older.Name), nil)
	require.NoError(t, err)

	candidate := newer.DeepCopy()
	_, requeue, err := r.reconcilePod(t.Context(), candidate, NameHash(candidate.Name), nil)
	require.NoError(t, err)
	require.Equal(t, capacityRetryDelays[0], requeue)
	condition := capacityCondition(t, candidate)
	require.Equal(t, sandboxv1beta1.SandboxReasonInsufficientCapacity, condition.Reason)
	require.Contains(t, condition.Message, "queue position 1")

	// A second refusal backs off further.
	_, requeue, err = r.reconcilePod(t.Context(), candidate.DeepCopy(), NameHash(candidate.Name), nil)
	require.NoError(t, err)
	require.Equal(t, capacityRetryDelays[1], requeue)
}

// TestAdmitCapacityRefusesMissingLimits covers the fail-closed rule: a template
// with no limit declares no upper bound, so it cannot be admitted.
func TestAdmitCapacityRefusesMissingLimits(t *testing.T) {
	sandbox := capacitySandbox("sb-1", "uid-1", time.Now())
	sandbox.Spec.PodTemplate.Spec.Containers[0].Resources.Limits = nil
	c := newFakeClient(capacityNode("10", "15Gi"), sandbox)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}

	candidate := sandbox.DeepCopy()
	pod, requeue, err := r.reconcilePod(t.Context(), candidate, NameHash(candidate.Name), nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Equal(t, capacityRetryDelays[0], requeue)

	condition := capacityCondition(t, candidate)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, sandboxv1beta1.SandboxReasonMissingLimits, condition.Reason)
	require.Contains(t, condition.Message, "limit")
}

// TestReconcileReleasesCapacityOnDelete proves a deleted Sandbox frees its share
// once its Pod is gone, which is what admits the Sandboxes queued behind it. The
// Pod outlives the Sandbox by its termination grace period, and until it is gone
// the capacity it occupies is not free.
func TestReconcileReleasesCapacityOnDelete(t *testing.T) {
	now := time.Now()
	first := capacitySandbox("sb-1", "uid-1", now)
	second := capacitySandbox("sb-2", "uid-2", now.Add(time.Second))
	c := newFakeClient(capacityNode("2", "4Gi"), first, second)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}

	_, _, err := r.reconcilePod(t.Context(), first.DeepCopy(), NameHash(first.Name), nil)
	require.NoError(t, err)
	_, _, err = r.reconcilePod(t.Context(), second.DeepCopy(), NameHash(second.Name), nil)
	require.NoError(t, err)

	require.NoError(t, c.Delete(t.Context(), first))
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(first)})
	require.NoError(t, err)
	require.True(t, r.Capacity.ledger.Held("uid-1"),
		"the Pod still terminates, so its capacity is not free yet")

	require.NoError(t, deleteSandboxPods(t.Context(), c, "uid-1"))
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(first)})
	require.NoError(t, err)
	require.False(t, r.Capacity.ledger.Held("uid-1"))

	_, _, err = r.reconcilePod(t.Context(), second.DeepCopy(), NameHash(second.Name), nil)
	require.NoError(t, err)
	require.True(t, r.Capacity.ledger.Held("uid-2"), "the queued Sandbox must be admitted once capacity frees up")
}

// TestReconcileReleasesCapacityWhenSuspended covers an idle Sandbox releasing its
// share so it is not held from an active one, once the Pod the suspension deletes
// is gone.
func TestReconcileReleasesCapacityWhenSuspended(t *testing.T) {
	sandbox := capacitySandbox("sb-1", "uid-1", time.Now())
	c := newFakeClient(capacityNode("2", "4Gi"), sandbox)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}

	_, _, err := r.reconcilePod(t.Context(), sandbox.DeepCopy(), NameHash(sandbox.Name), nil)
	require.NoError(t, err)
	require.True(t, r.Capacity.ledger.Held("uid-1"))

	suspended := sandbox.DeepCopy()
	suspended.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	require.NoError(t, c.Update(t.Context(), suspended))
	require.NoError(t, deleteSandboxPods(t.Context(), c, "uid-1"))
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sandbox)})
	require.NoError(t, err)
	require.False(t, r.Capacity.ledger.Held("uid-1"))
}

// deleteSandboxPods removes the Pods carrying uid's label, standing in for the
// Pod actually disappearing after its termination grace period.
func deleteSandboxPods(ctx context.Context, c client.Client, uid string) error {
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.MatchingLabels{sandboxv1beta1.SandboxUIDLabel: uid}); err != nil {
		return err
	}
	for i := range pods.Items {
		if err := c.Delete(ctx, &pods.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

// TestRebuildCapacitySeedsSandboxesWithPods keeps a controller restart from
// admitting a second burst on top of what is already running.
func TestRebuildCapacitySeedsSandboxesWithPods(t *testing.T) {
	backed := capacitySandbox("sb-1", "uid-1", time.Now())
	orphan := capacitySandbox("sb-2", "uid-2", time.Now())
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "sb-1",
		Namespace: "default",
		Labels:    map[string]string{sandboxv1beta1.SandboxUIDLabel: "uid-1"},
	}}
	c := newFakeClient(capacityNode("10", "15Gi"), backed, orphan, pod)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}

	seeded, err := r.RebuildCapacity(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, seeded)
	require.True(t, r.Capacity.ledger.Held("uid-1"))
	require.False(t, r.Capacity.ledger.Held("uid-2"))
}

// TestComputeReadyConditionReportsInsufficientCapacity keeps a queued Sandbox
// distinguishable from a reconciler failure.
func TestComputeReadyConditionReportsInsufficientCapacity(t *testing.T) {
	sandbox := capacitySandbox("sb-1", "uid-1", time.Now())
	setCapacityCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonInsufficientCapacity,
		"Needs 2/4Gi; 8/12Gi of the 10/15Gi budget is admitted; queue position 3")
	r := &SandboxReconciler{Tracer: asmetrics.NewNoOp()}

	condition := r.computeReadyCondition(sandbox, nil, nil, nil)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, sandboxv1beta1.SandboxReasonInsufficientCapacity, condition.Reason)
	require.Contains(t, condition.Message, "queue position 3")
}
