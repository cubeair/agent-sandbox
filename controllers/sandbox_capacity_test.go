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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/internal/capacity"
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

// TestAdmitCapacityWaitsForInitialSeed proves admission cannot run against an
// empty ledger while a controller restart is still seeding its reservations.
func TestAdmitCapacityWaitsForInitialSeed(t *testing.T) {
	sandbox := capacitySandbox("sb-1", "uid-1", time.Now())
	c := newFakeClient(capacityNode("2", "4Gi"), sandbox)
	gate := NewCapacityGate(1)
	gate.RequireSeed()
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: gate}

	type result struct {
		pod *corev1.Pod
		err error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		pod, _, err := r.reconcilePod(ctx, sandbox.DeepCopy(), NameHash(sandbox.Name), nil)
		done <- result{pod: pod, err: err}
	}()

	select {
	case got := <-done:
		t.Fatalf("admission must wait for the initial seed, returned pod=%v err=%v", got.pod, got.err)
	case <-time.After(20 * time.Millisecond):
	}

	seeded, err := r.RebuildCapacity(t.Context())
	require.NoError(t, err)
	require.Zero(t, seeded)

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.NotNil(t, got.pod, "admission must proceed after the ledger is seeded")
	case <-time.After(2 * time.Second):
		t.Fatal("admission did not resume after RebuildCapacity")
	}
	require.True(t, gate.hasReservation(sandbox.UID))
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

// TestAdmitCapacityDecisionMetrics verifies every admission outcome is counted
// under the matching result label so queueing can be distinguished from other
// admission failures.
func TestAdmitCapacityDecisionMetrics(t *testing.T) {
	asmetrics.CapacityDecisionDuration.Reset()
	defer asmetrics.CapacityDecisionDuration.Reset()

	now := time.Now()
	admitted := capacitySandbox("sb-1", "uid-1", now)
	queued := capacitySandbox("sb-2", "uid-2", now.Add(500*time.Millisecond))
	missingLimits := capacitySandbox("sb-3", "uid-3", now.Add(time.Second))
	missingLimits.Spec.PodTemplate.Spec.Containers[0].Resources.Limits = nil
	c := newFakeClient(capacityNode("2", "4Gi"), admitted, queued)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}

	_, _, err := r.reconcilePod(t.Context(), admitted.DeepCopy(), NameHash(admitted.Name), nil)
	require.NoError(t, err)
	_, _, err = r.reconcilePod(t.Context(), queued.DeepCopy(), NameHash(queued.Name), nil)
	require.NoError(t, err)
	_, _, err = r.reconcilePod(t.Context(), missingLimits.DeepCopy(), NameHash(missingLimits.Name), nil)
	require.NoError(t, err)

	counts := map[string]uint64{}
	metricsCh := make(chan prometheus.Metric, 10)
	asmetrics.CapacityDecisionDuration.Collect(metricsCh)
	close(metricsCh)
	for metric := range metricsCh {
		collected := &dto.Metric{}
		require.NoError(t, metric.Write(collected))
		labels := map[string]string{}
		for _, label := range collected.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		require.Equal(t, "default", labels["namespace"])
		counts[labels["result"]] += collected.GetHistogram().GetSampleCount()
	}
	require.Equal(t, uint64(1), counts[asmetrics.CapacityResultAdmitted])
	require.Equal(t, uint64(1), counts[asmetrics.CapacityResultInsufficient])
	require.Equal(t, uint64(1), counts[asmetrics.CapacityResultMissingLimits])
}

// TestAdmitCapacityFairShareBackfillsAroundQueuedHead proves the controller
// uses the configured non-strict policy for admission and records admission
// wait only on the first admission of a Sandbox.
func TestAdmitCapacityFairShareBackfillsAroundQueuedHead(t *testing.T) {
	asmetrics.AdmissionPolicyDecisionsTotal.Reset()
	asmetrics.AdmissionWaitDuration.Reset()
	defer asmetrics.AdmissionPolicyDecisionsTotal.Reset()
	defer asmetrics.AdmissionWaitDuration.Reset()

	now := time.Now().Add(-10 * time.Second)
	head := capacitySandbox("sb-head", "uid-head", now)
	head.Namespace = "tenant-a"
	head.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("4")
	head.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("9Gi")
	small := capacitySandbox("sb-small", "uid-small", now.Add(time.Second))
	small.Namespace = "tenant-b"
	setCapacityCondition(small, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonInsufficientCapacity, "waiting for capacity")
	// Node fits the small Sandbox, but not the earlier large head together with it.
	c := newFakeClient(capacityNode("6", "8Gi"), head, small)
	gate := NewCapacityGate(1)
	gate.SetAdmissionPolicy(capacity.PolicyFairShare, capacity.PolicyOptions{PoolGuard: true})
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: gate}

	admitted, _, err := r.admitCapacity(t.Context(), small.DeepCopy())
	require.NoError(t, err)
	require.True(t, admitted, "fair-share should let the small Sandbox backfill around the non-fitting head")
	require.True(t, gate.hasReservation(small.UID))
	require.False(t, gate.hasReservation(head.UID))

	// A second reconcile of the already-held Sandbox must not add another wait sample.
	admitted, _, err = r.admitCapacity(t.Context(), small.DeepCopy())
	require.NoError(t, err)
	require.True(t, admitted)

	var admittedDecisions uint64
	metricsCh := make(chan prometheus.Metric, 20)
	asmetrics.AdmissionPolicyDecisionsTotal.Collect(metricsCh)
	close(metricsCh)
	for metric := range metricsCh {
		collected := &dto.Metric{}
		require.NoError(t, metric.Write(collected))
		labels := map[string]string{}
		for _, label := range collected.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		if labels["namespace"] == "tenant-b" && labels["policy"] == string(capacity.PolicyFairShare) && labels["result"] == asmetrics.CapacityResultAdmitted {
			admittedDecisions += uint64(collected.GetCounter().GetValue())
		}
	}
	require.Equal(t, uint64(2), admittedDecisions)

	var waitSamples uint64
	waitCh := make(chan prometheus.Metric, 20)
	asmetrics.AdmissionWaitDuration.Collect(waitCh)
	close(waitCh)
	for metric := range waitCh {
		collected := &dto.Metric{}
		require.NoError(t, metric.Write(collected))
		labels := map[string]string{}
		for _, label := range collected.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		if labels["namespace"] == "tenant-b" {
			waitSamples += collected.GetHistogram().GetSampleCount()
		}
	}
	require.Equal(t, uint64(1), waitSamples, "wait must only be recorded on the first admission")
}

// TestAdmitCapacityFairSharePoolGuardYieldsToUser proves queued user demand
// takes precedence over a WarmPool member under the controller's configured policy.
func TestAdmitCapacityFairSharePoolGuardYieldsToUser(t *testing.T) {
	now := time.Now()
	user := capacitySandbox("sb-user", "uid-user", now.Add(time.Second))
	pool := capacitySandbox("sb-pool", "uid-pool", now)
	pool.Labels = map[string]string{sandboxv1beta1.SandboxWarmPoolLabel: "pool-1"}
	c := newFakeClient(capacityNode("2", "4Gi"), user, pool)
	gate := NewCapacityGate(1)
	gate.SetAdmissionPolicy(capacity.PolicyFairShare, capacity.PolicyOptions{PoolGuard: true})
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: gate}

	admitted, _, err := r.admitCapacity(t.Context(), pool.DeepCopy())
	require.NoError(t, err)
	require.False(t, admitted, "pool member must yield while a user Sandbox is waiting")
	require.False(t, gate.hasReservation(pool.UID))

	admitted, _, err = r.admitCapacity(t.Context(), user.DeepCopy())
	require.NoError(t, err)
	require.True(t, admitted)
	require.True(t, gate.hasReservation(user.UID))
}

func TestAdmitCapacitySkipsWaitMetricWithoutQueuedCondition(t *testing.T) {
	asmetrics.AdmissionWaitDuration.Reset()
	defer asmetrics.AdmissionWaitDuration.Reset()

	sandbox := capacitySandbox("sb-now", "uid-now", time.Now().Add(-time.Hour))
	c := newFakeClient(capacityNode("6", "8Gi"), sandbox)
	gate := NewCapacityGate(1)
	gate.SetAdmissionPolicy(capacity.PolicyFairShare, capacity.PolicyOptions{PoolGuard: true})
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: gate}

	admitted, _, err := r.admitCapacity(t.Context(), sandbox.DeepCopy())
	require.NoError(t, err)
	require.True(t, admitted)
	require.Zero(t, testutil.CollectAndCount(asmetrics.AdmissionWaitDuration),
		"an immediate admission has no wait start and must not sample its lifetime since creation")
}

func TestAdmitCapacityPoolGuardAllowsPoolForImpossibleWaiter(t *testing.T) {
	pool := capacitySandbox("sb-pool", "uid-pool", time.Now())
	pool.Labels = map[string]string{sandboxv1beta1.SandboxWarmPoolLabel: "pool-1"}
	pool.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("1")
	pool.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
	impossible := capacitySandbox("sb-user", "uid-user", time.Now().Add(time.Second))
	impossible.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("8")
	impossible.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("8Gi")
	c := newFakeClient(capacityNode("2", "4Gi"), pool, impossible)
	gate := NewCapacityGate(1)
	gate.SetAdmissionPolicy(capacity.PolicyFairShare, capacity.PolicyOptions{PoolGuard: true})
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: gate}

	admitted, _, err := r.admitCapacity(t.Context(), pool.DeepCopy())
	require.NoError(t, err)
	require.True(t, admitted, "a user Sandbox larger than the budget can never fit and must not block the pool")
	require.True(t, gate.hasReservation(pool.UID))
}

func TestAdmitCapacityChargesUnreservedSandboxPodAfterRestart(t *testing.T) {
	requester := capacitySandbox("sb-new", "uid-new", time.Now())
	requester.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("3")
	requester.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("3Gi")
	orphanPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "orphan-pod",
			Namespace: "default",
			Labels:    map[string]string{sandboxv1beta1.SandboxUIDLabel: "uid-deleted"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "main",
			Image: "busybox:1.36",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := newFakeClient(capacityNode("4", "4Gi"), requester, orphanPod)
	gate := NewCapacityGate(1)
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: gate}

	candidate := requester.DeepCopy()
	admitted, _, err := r.admitCapacity(t.Context(), candidate)
	require.NoError(t, err)
	require.False(t, admitted, "a terminating Sandbox Pod without a ledger reservation still occupies its declared capacity")
	require.Equal(t, sandboxv1beta1.SandboxReasonInsufficientCapacity, capacityCondition(t, candidate).Reason)
}

func TestWaitingSandboxesCountsSuspendedReservationInOwnerUsage(t *testing.T) {
	owner := capacitySandbox("sb-owner", "uid-owner", time.Now())
	owner.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	requester := capacitySandbox("sb-requester", "uid-requester", time.Now())
	c := newFakeClient(capacityNode("6", "8Gi"), owner)
	gate := NewCapacityGate(1)
	gate.ledger.Hold(owner.UID, client.ObjectKeyFromObject(owner), capacity.Resource{MilliCPU: 2000, Memory: 4 << 30})
	r := &SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: gate}

	waiting, ownerUsage, err := r.waitingSandboxes(t.Context(), requester)
	require.NoError(t, err)
	require.Empty(t, waiting)
	require.Equal(t, capacity.Resource{MilliCPU: 2000, Memory: 4 << 30}, ownerUsage["default"],
		"a suspended Sandbox still holding its reservation must count against its owner")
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
