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

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
	"sigs.k8s.io/agent-sandbox/internal/termination"
)

const (
	terminationSandboxName = "sb-terminating"
	terminationSandboxNS   = "default"
	// terminationSandboxUID is the UID sandboxControllerRef stamps on the Pod, so
	// the ownership checks in the deletion path accept it.
	terminationSandboxUID = sandboxUID
	terminationTemplate   = "test-template"
)

func terminationSandbox() *sandboxv1beta1.Sandbox {
	return &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      terminationSandboxName,
			Namespace: terminationSandboxNS,
			UID:       terminationSandboxUID,
			Annotations: map[string]string{
				sandboxv1beta1.SandboxTemplateRefAnnotation: terminationTemplate,
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "test-container",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				}}},
			},
		}},
	}
}

// terminatingSandbox is the state a deletion leaves behind: the deletion
// timestamp, the cleanup finalizer, and a Pod that is still running.
func terminatingSandbox() *sandboxv1beta1.Sandbox {
	sandbox := terminationSandbox()
	sandbox.DeletionTimestamp = new(metav1.NewTime(time.Now()))
	sandbox.Finalizers = []string{sandboxv1beta1.SandboxCleanupFinalizer}
	return sandbox
}

func terminationPod(sandbox *sandboxv1beta1.Sandbox) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandbox.Name,
			Namespace:       sandbox.Namespace,
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
			Labels: map[string]string{
				sandboxv1beta1.SandboxNameHashLabel: NameHash(sandbox.Name),
				sandboxv1beta1.SandboxUIDLabel:      string(sandbox.UID),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
	}
}

func terminationRequest() ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: terminationSandboxName, Namespace: terminationSandboxNS}}
}

// TestReconcileAddsCleanupFinalizer: the controller can only delete the Pod with
// an adapted grace period if it owns that deletion, and a finalizer cannot be
// added once the deletion has started.
func TestReconcileAddsCleanupFinalizer(t *testing.T) {
	sandbox := terminationSandbox()
	r := &SandboxReconciler{
		Client: newFakeClient(sandbox),
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}

	_, err := r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)

	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), terminationRequest().NamespacedName, live))
	require.Contains(t, live.Finalizers, sandboxv1beta1.SandboxCleanupFinalizer)

	// A second pass keeps exactly one, so the finalizer write is not repeated.
	_, err = r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.NoError(t, r.Get(t.Context(), terminationRequest().NamespacedName, live))
	require.Equal(t, []string{sandboxv1beta1.SandboxCleanupFinalizer}, live.Finalizers)
}

// TestRemoveCleanupFinalizerRecordsDeletionLatency ensures the deletion latency
// observation happens exactly when the cleanup finalizer is actually removed.
func TestRemoveCleanupFinalizerRecordsDeletionLatency(t *testing.T) {
	asmetrics.SandboxDeletionLatency.Reset()
	defer asmetrics.SandboxDeletionLatency.Reset()

	sandbox := terminationSandbox()
	sandbox.DeletionTimestamp = new(metav1.NewTime(time.Now().Add(-2 * time.Second)))
	sandbox.Finalizers = []string{sandboxv1beta1.SandboxCleanupFinalizer}
	r := &SandboxReconciler{
		Client: newFakeClient(sandbox),
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	require.NoError(t, r.removeCleanupFinalizer(t.Context(), sandbox))
	require.Equal(t, 1, testutil.CollectAndCount(asmetrics.SandboxDeletionLatency),
		"removing the cleanup finalizer should record one deletion latency sample")

	// The finalizer is already gone in memory; a repeat must not record again.
	require.NoError(t, r.removeCleanupFinalizer(t.Context(), sandbox))
	require.Equal(t, 1, testutil.CollectAndCount(asmetrics.SandboxDeletionLatency))
}

// TestPlanTerminationDecision covers the three-layer rule: a declared grace
// period wins, then "nothing can be running", then the learner.
func TestPlanTerminationDecision(t *testing.T) {
	claimOwned := terminationSandbox()
	claimOwned.Labels = map[string]string{sandboxv1beta1.SandboxWarmPoolLabel: "pool-hash"}
	claimOwned.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: extensionsv1beta1.GroupVersion.String(),
		Kind:       extensionsv1beta1.SandboxClaimKind,
		Name:       "claim",
		UID:        "claim-uid",
		Controller: new(true),
	}}

	poolSpare := terminationSandbox()
	poolSpare.Labels = map[string]string{sandboxv1beta1.SandboxWarmPoolLabel: "pool-hash"}
	poolSpare.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: extensionsv1beta1.GroupVersion.String(),
		Kind:       extensionsv1beta1.SandboxWarmPoolKind,
		Name:       "pool",
		UID:        "pool-uid",
		Controller: new(true),
	}}

	terminatedPod := terminationPod(terminationSandbox())
	terminatedPod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "test-container",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
	}}

	declared := terminationSandbox()
	declared.Spec.PodTemplate.Spec.TerminationGracePeriodSeconds = new(int64(5))

	testCases := []struct {
		name         string
		sandbox      *sandboxv1beta1.Sandbox
		pod          *corev1.Pod
		learner      *termination.Learner
		wantGrace    time.Duration
		wantOverride bool
		wantLearn    bool
	}{
		{
			name:      "declared grace period wins",
			sandbox:   declared,
			pod:       terminationPod(declared),
			learner:   termination.NewLearner(termination.Options{}),
			wantGrace: 5 * time.Second,
		},
		{
			name:         "warm pool spare has nothing to flush",
			sandbox:      poolSpare,
			pod:          terminationPod(poolSpare),
			learner:      termination.NewLearner(termination.Options{}),
			wantGrace:    0,
			wantOverride: true,
		},
		{
			name:         "terminated containers have nothing to flush",
			sandbox:      terminationSandbox(),
			pod:          terminatedPod,
			learner:      termination.NewLearner(termination.Options{}),
			wantGrace:    0,
			wantOverride: true,
		},
		{
			name:         "adopted pod member is learned",
			sandbox:      claimOwned,
			pod:          terminationPod(claimOwned),
			learner:      termination.NewLearner(termination.Options{}),
			wantGrace:    30 * time.Second,
			wantOverride: true,
			wantLearn:    true,
		},
		{
			name:      "sandbox with work and no learner keeps its own grace period",
			sandbox:   terminationSandbox(),
			pod:       terminationPod(terminationSandbox()),
			wantGrace: 30 * time.Second,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := &SandboxReconciler{Termination: tc.learner}
			plan := r.planTermination(tc.sandbox, tc.pod)
			require.Equal(t, tc.wantGrace, plan.grace)
			require.Equal(t, tc.wantOverride, plan.override)
			require.Equal(t, tc.wantLearn, plan.learn)
			require.Equal(t, tc.wantLearn, plan.learnerKey != "")
		})
	}
}

// TestReconcileTerminatingSandboxDeletesPodWithLearnedGrace: the delete is the
// controller's, not the garbage collector's, and it carries the learner's value.
func TestReconcileTerminatingSandboxDeletesPodWithLearnedGrace(t *testing.T) {
	sandbox := terminatingSandbox()
	pod := terminationPod(sandbox)

	var deletedGrace []int64
	fc := newFakeClientWithInterceptor(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				options := &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(options)
				}
				deletedGrace = append(deletedGrace, ptr.Deref(options.GracePeriodSeconds, -1))
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, sandbox, pod)
	learner := termination.NewLearner(termination.Options{})
	for range 3 {
		learner.Observe(terminationSandboxNS+"/"+terminationTemplate, termination.Sample{}, false)
	}
	r := &SandboxReconciler{Client: fc, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Termination: learner}

	result, err := r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.Equal(t, []int64{15}, deletedGrace, "the Pod is deleted with the learned grace period")
	require.NotZero(t, result.RequeueAfter, "the Sandbox waits for the Pod instead of going away")

	// The Pod is gone, so the next pass finishes the deletion.
	_, err = r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	live := &sandboxv1beta1.Sandbox{}
	err = r.Get(t.Context(), terminationRequest().NamespacedName, live)
	require.True(t, k8serrors.IsNotFound(err), "the Sandbox is gone once its Pod is")
}

// TestReconcileTerminatingSandboxWaitsForThePod keeps the Sandbox around while
// the Pod terminates, and lets it go when the Pod does.
func TestReconcileTerminatingSandboxWaitsForThePod(t *testing.T) {
	sandbox := terminatingSandbox()
	pod := terminationPod(sandbox)
	// The Pod stays terminating, the way a real Pod does until the kubelet has
	// reported its terminal state.
	pod.Finalizers = []string{"test.agents.x-k8s.io/hold"}

	fc := newFakeClient(sandbox, pod)
	r := &SandboxReconciler{Client: fc, Scheme: Scheme, Tracer: asmetrics.NewNoOp()}

	result, err := r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.NotZero(t, result.RequeueAfter)

	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), terminationRequest().NamespacedName, live))
	require.Contains(t, live.Finalizers, sandboxv1beta1.SandboxCleanupFinalizer,
		"the Sandbox must not disappear before its Pod")

	terminating := &corev1.Pod{}
	require.NoError(t, r.Get(t.Context(), terminationRequest().NamespacedName, terminating))
	require.False(t, terminating.DeletionTimestamp.IsZero(), "the Pod was deleted by the controller")

	terminating.Finalizers = nil
	require.NoError(t, fc.Update(t.Context(), terminating))

	_, err = r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	err = r.Get(t.Context(), terminationRequest().NamespacedName, live)
	require.True(t, k8serrors.IsNotFound(err))
}

// TestReconcileTerminatingSandboxReleasesCapacityWhenPodIsGone: the reservation
// that keeps the next Sandbox out is held until the Pod no longer occupies the
// Node.
func TestReconcileTerminatingSandboxReleasesCapacityWhenPodIsGone(t *testing.T) {
	sandbox := terminatingSandbox()
	pod := terminationPod(sandbox)
	fc := newFakeClient(capacityNode("2", "4Gi"), sandbox, pod)
	r := &SandboxReconciler{Client: fc, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Capacity: NewCapacityGate(1)}
	admitted, _, err := r.admitCapacity(t.Context(), sandbox.DeepCopy())
	require.NoError(t, err)
	require.True(t, admitted)

	_, err = r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.True(t, r.Capacity.ledger.Held(sandbox.UID), "the Pod still terminates")

	require.NoError(t, deleteSandboxPods(t.Context(), fc, string(sandbox.UID)))
	_, err = r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.False(t, r.Capacity.ledger.Held(sandbox.UID))
}

// TestReconcileTerminatingSandboxAbandonsStuckPod bounds the wait: a Pod whose
// kubelet is gone must not keep the Sandbox in Terminating forever.
func TestReconcileTerminatingSandboxAbandonsStuckPod(t *testing.T) {
	sandbox := terminatingSandbox()
	pod := terminationPod(sandbox)
	longAgo := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	pod.DeletionTimestamp = &longAgo
	pod.Finalizers = []string{"test.agents.x-k8s.io/hold"}

	r := &SandboxReconciler{Client: newFakeClient(sandbox, pod), Scheme: Scheme, Tracer: asmetrics.NewNoOp()}

	_, err := r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)

	live := &sandboxv1beta1.Sandbox{}
	err = r.Get(t.Context(), terminationRequest().NamespacedName, live)
	require.True(t, k8serrors.IsNotFound(err), "the Sandbox is released and the Pod left to the garbage collector")
}

// TestObserveTerminationFeedsTheLearner covers the classification: a Pod that
// disappears well inside its grace period exited on its own, one that reaches
// the deadline was truncated and says nothing about how much time it needed.
func TestObserveTerminationFeedsTheLearner(t *testing.T) {
	key := terminationSandboxNS + "/" + terminationTemplate

	t.Run("truncated", func(t *testing.T) {
		learner := termination.NewLearner(termination.Options{})
		r := &SandboxReconciler{Termination: learner}
		for range 3 {
			r.terminations.put(terminationSandboxUID, pendingTermination{
				learnerKey: key,
				grace:      30 * time.Second,
				issuedAt:   time.Now().Add(-31 * time.Second),
			})
			r.observeTermination(terminationSandboxUID, time.Now())
		}
		require.Equal(t, 15*time.Second, learner.Next(key).Grace)
	})

	t.Run("clean", func(t *testing.T) {
		learner := termination.NewLearner(termination.Options{})
		r := &SandboxReconciler{Termination: learner}
		r.terminations.put(terminationSandboxUID, pendingTermination{
			learnerKey: key,
			grace:      30 * time.Second,
			issuedAt:   time.Now().Add(-6 * time.Second),
		})
		r.observeTermination(terminationSandboxUID, time.Now())
		// 6s of measured elapsed time, rounded up to whole seconds by 1.5x.
		require.Equal(t, 10*time.Second, learner.Next(key).Grace)
	})

	t.Run("no sample without a deletion this controller issued", func(t *testing.T) {
		learner := termination.NewLearner(termination.Options{})
		r := &SandboxReconciler{Termination: learner}
		r.observeTermination(terminationSandboxUID, time.Now())
		require.Equal(t, 30*time.Second, learner.Next(key).Grace)
	})
}

// suspendedSandbox is the state .Spec.OperatingMode=Suspended leaves behind: the
// Sandbox object stays, its backing Pod has to go.
func suspendedSandbox() *sandboxv1beta1.Sandbox {
	sandbox := terminationSandbox()
	sandbox.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	return sandbox
}

// expiredSandbox is a retained Sandbox whose shutdownTime has passed and which is
// already marked expired, so the pass reaches the teardown in handleSandboxExpiry.
func expiredSandbox() *sandboxv1beta1.Sandbox {
	sandbox := terminationSandbox()
	sandbox.Spec.ShutdownTime = new(metav1.NewTime(time.Now().Add(-time.Minute)))
	sandbox.Spec.ShutdownPolicy = ptr.To(sandboxv1beta1.ShutdownPolicyRetain)
	setSandboxExpiredCondition(sandbox)
	return sandbox
}

// learnedGraceRecorder returns a reconciler over initialObjs whose learner already
// sits at 15s (three truncations in a row), and records the grace period of every
// Pod deletion the reconciler issues.
func learnedGraceRecorder(t *testing.T, initialObjs ...runtime.Object) (*SandboxReconciler, *termination.Learner, *[]int64) {
	t.Helper()
	deletedGrace := new([]int64)
	fc := newFakeClientWithInterceptor(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				options := &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(options)
				}
				*deletedGrace = append(*deletedGrace, ptr.Deref(options.GracePeriodSeconds, -1))
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, initialObjs...)
	learner := termination.NewLearner(termination.Options{})
	for range 3 {
		learner.Observe(terminationSandboxNS+"/"+terminationTemplate, termination.Sample{}, false)
	}
	r := &SandboxReconciler{Client: fc, Scheme: Scheme, Tracer: asmetrics.NewNoOp(), Termination: learner}
	return r, learner, deletedGrace
}

// TestReconcileSuspendedSandboxDeletesPodWithLearnedGrace: suspension is the
// hottest teardown in a pooled deployment — every idle Sandbox goes through it —
// so it must not pay the Pod's declared 30s.
func TestReconcileSuspendedSandboxDeletesPodWithLearnedGrace(t *testing.T) {
	sandbox := suspendedSandbox()
	r, learner, deletedGrace := learnedGraceRecorder(t, sandbox, terminationPod(sandbox))

	_, err := r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.Equal(t, []int64{15}, *deletedGrace, "suspension deletes the Pod with the learned grace period")

	// The Pod is gone, so this pass is where its disappearance gets sampled.
	_, err = r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.Equal(t, time.Second, learner.Next(terminationSandboxNS+"/"+terminationTemplate).Grace,
		"the suspension path feeds the learner")
}

// TestHandleSandboxExpiryDeletesPodWithLearnedGrace: expiry tears the Pod down
// with the same learned window, and its disappearance is sampled the same way.
func TestHandleSandboxExpiryDeletesPodWithLearnedGrace(t *testing.T) {
	sandbox := expiredSandbox()
	r, learner, deletedGrace := learnedGraceRecorder(t, sandbox, terminationPod(sandbox))

	_, err := r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.Equal(t, []int64{15}, *deletedGrace, "expiry deletes the Pod with the learned grace period")

	_, err = r.Reconcile(t.Context(), terminationRequest())
	require.NoError(t, err)
	require.Equal(t, time.Second, learner.Next(terminationSandboxNS+"/"+terminationTemplate).Grace,
		"the expiry path feeds the learner")
}

// TestTerminationDeadlineIsBounded keeps the abandonment bound deterministic.
func TestTerminationDeadlineIsBounded(t *testing.T) {
	since := metav1.NewTime(time.Now())
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &since}}
	require.WithinDuration(t, since.Add(defaultPodTerminationGrace+terminationWaitSlack), terminationDeadline(pod), time.Millisecond)

	pod.Spec.TerminationGracePeriodSeconds = new(int64(5))
	require.WithinDuration(t, since.Add(5*time.Second+terminationWaitSlack), terminationDeadline(pod), time.Millisecond)
}
