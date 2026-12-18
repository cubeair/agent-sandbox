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
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/internal/termination"
)

const (
	// defaultPodTerminationGrace is the grace period the API server gives a Pod
	// that declares none.
	defaultPodTerminationGrace = 30 * time.Second

	// terminationObserveSlack is how far below the grace period a Pod's
	// disappearance has to land to count as a clean exit. The Pod is deleted by
	// the API server and disappears through the kubelet and the garbage
	// collector, so a few hundred milliseconds of that path are not evidence
	// that the container needed the time.
	terminationObserveSlack = 500 * time.Millisecond

	// terminationWaitSlack is how long past its own grace period a Pod may keep
	// the deleting Sandbox around. A Pod whose kubelet or Node is gone never
	// reports its exit, and the Sandbox must not be stuck in Terminating
	// forever: past this bound the Pod is left to the garbage collector.
	terminationWaitSlack = time.Minute

	// terminationWaitPoll caps how long the deletion path waits without news
	// from the Pod. The Pod watch normally wakes the request the moment the Pod
	// is gone; the poll is what makes the bound above reachable.
	terminationWaitPoll = 30 * time.Second
)

// terminationPlan is how one Pod deletion is carried out.
type terminationPlan struct {
	// grace is the termination grace period to delete the Pod with.
	grace time.Duration
	// override is false when the Pod is deleted with the grace period it
	// already carries (the template declared one, or the adaptation is off).
	override bool

	learnerKey string
	// learn is true when this deletion produces a sample for the learner.
	learn bool
	probe bool
}

// terminationTracker remembers the Pod deletions this controller issued, so the
// Pod's disappearance can be turned into a learner sample. It is in memory
// only: a restarted controller loses at most the samples in flight.
type terminationTracker struct {
	mu      sync.Mutex
	pending map[types.UID]pendingTermination
}

type pendingTermination struct {
	learnerKey string
	grace      time.Duration
	probe      bool
	issuedAt   time.Time
}

func (t *terminationTracker) put(uid types.UID, pending pendingTermination) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil {
		t.pending = map[types.UID]pendingTermination{}
	}
	t.pending[uid] = pending
}

func (t *terminationTracker) take(uid types.UID) (pendingTermination, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	pending, ok := t.pending[uid]
	delete(t.pending, uid)
	return pending, ok
}

func (t *terminationTracker) forget(uid types.UID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pending, uid)
}

// ensureCleanupFinalizer makes the Sandbox controller the one that deletes the
// backing Pod. The Pod's grace period is fixed when the Pod is created, so the
// only way to delete it with a value that fits the workload is to own the
// delete.
func (r *SandboxReconciler) ensureCleanupFinalizer(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) error {
	if controllerutil.ContainsFinalizer(sandbox, sandboxv1beta1.SandboxCleanupFinalizer) {
		return nil
	}
	patch := client.MergeFrom(sandbox.DeepCopy())
	controllerutil.AddFinalizer(sandbox, sandboxv1beta1.SandboxCleanupFinalizer)
	if err := r.Patch(ctx, sandbox, patch); err != nil {
		return fmt.Errorf("failed to add the %s finalizer: %w", sandboxv1beta1.SandboxCleanupFinalizer, err)
	}
	return nil
}

func (r *SandboxReconciler) removeCleanupFinalizer(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) error {
	if !controllerutil.ContainsFinalizer(sandbox, sandboxv1beta1.SandboxCleanupFinalizer) {
		return nil
	}
	patch := client.MergeFrom(sandbox.DeepCopy())
	controllerutil.RemoveFinalizer(sandbox, sandboxv1beta1.SandboxCleanupFinalizer)
	if err := r.Patch(ctx, sandbox, patch); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to remove the %s finalizer: %w", sandboxv1beta1.SandboxCleanupFinalizer, err)
		}
		return nil
	}
	r.recordSandboxDeletionLatency(ctx, sandbox)
	return nil
}

// reconcileTerminatingSandbox deletes the backing Pod with a grace period that
// fits the workload, and only lets the Sandbox go once the Pod is gone.
func (r *SandboxReconciler) reconcileTerminatingSandbox(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, key types.NamespacedName) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(sandbox, sandboxv1beta1.SandboxCleanupFinalizer) {
		// Nothing to coordinate: a Sandbox created before the controller added
		// the finalizer, or one an operator released. The garbage collector
		// deletes the Pod on its own.
		r.terminations.forget(sandbox.UID)
		r.releaseCapacityIfDrained(ctx, sandbox, key)
		return reconcile.Result{}, nil
	}

	pod := &corev1.Pod{}
	err := r.Get(ctx, types.NamespacedName{Namespace: sandbox.Namespace, Name: resolvePodName(sandbox)}, pod)
	if k8serrors.IsNotFound(err) {
		// The Pod is gone: this is the sample that teaches the learner how much
		// time the workload needed, and the point where the capacity it held is
		// free again.
		r.observeTermination(sandbox.UID, time.Now())
		r.releaseCapacityIfDrained(ctx, sandbox, key)
		return reconcile.Result{}, r.removeCleanupFinalizer(ctx, sandbox)
	}
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get pod: %w", err)
	}

	ownership, controllerRef := checkOwnership(pod, sandbox)
	if ownership != resourceOwnedBySandbox {
		owner := "none"
		if controllerRef != nil {
			owner = controllerRef.Kind + "/" + controllerRef.Name
		}
		logger.V(4).Info("Skipping pod deletion while terminating: the Pod does not belong to this Sandbox",
			"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name, "Owner", owner)
		// Whatever runs in that Pod is not this Sandbox's work, so neither a
		// sample nor a capacity reservation applies to it.
		r.terminations.forget(sandbox.UID)
		r.releaseCapacity(sandbox, key)
		return reconcile.Result{}, r.removeCleanupFinalizer(ctx, sandbox)
	}

	if pod.DeletionTimestamp.IsZero() {
		if err := r.deletePodWithPlannedGrace(ctx, sandbox, pod, "sandbox-terminating"); err != nil {
			return reconcile.Result{}, err
		}
	}

	// The Pod watch wakes this request when the Pod disappears; the requeue
	// below is what reaches the bound if it never reports back.
	deadline := terminationDeadline(pod)
	now := time.Now()
	if now.After(deadline) {
		logger.Info("Giving up waiting for a terminating Pod; leaving it to the garbage collector",
			"Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name, "deletingSince", pod.DeletionTimestamp)
		r.terminations.forget(sandbox.UID)
		r.releaseCapacity(sandbox, key)
		return reconcile.Result{}, r.removeCleanupFinalizer(ctx, sandbox)
	}
	return reconcile.Result{RequeueAfter: min(deadline.Sub(now), terminationWaitPoll)}, nil
}

// deletePodWithPlannedGrace deletes a Pod this controller owns with the grace
// period planTermination decides, and records the deletion so the Pod's
// disappearance becomes a learner sample.
//
// Every teardown path that leaves a Pod behind goes through here — the Sandbox
// being deleted, suspended, or expiring — because the cost of a runtime that
// ignores SIGTERM is the grace period itself, not the reason the Pod is going
// away. A path that called r.Delete directly would pay the Pod's declared 30s
// every time, which is exactly what the suspension path used to do.
func (r *SandboxReconciler) deletePodWithPlannedGrace(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod, reason string) error {
	logger := log.FromContext(ctx)
	plan := r.planTermination(sandbox, pod)
	graceSeconds := int64(plan.grace / time.Second)
	if plan.learn {
		r.terminations.put(sandbox.UID, pendingTermination{
			learnerKey: plan.learnerKey,
			grace:      plan.grace,
			probe:      plan.probe,
			issuedAt:   time.Now(),
		})
	}
	var opts []client.DeleteOption
	if plan.override {
		opts = append(opts, client.GracePeriodSeconds(int(graceSeconds)))
	}
	logger.Info("Deleting the backing Pod",
		"Pod.Namespace", pod.Namespace, "Pod.Name", pod.Name, "Sandbox.Name", sandbox.Name,
		"reason", reason, "graceSeconds", graceSeconds, "adapted", plan.override, "probe", plan.probe)
	if plan.learn && r.Recorder != nil {
		r.Recorder.Eventf(sandbox, nil, corev1.EventTypeNormal, "GracePeriodAdapted", "Terminating",
			"Deleting Pod %q with a %ds termination grace period", pod.Name, graceSeconds)
	}
	if err := r.Delete(ctx, pod, opts...); err != nil && !k8serrors.IsNotFound(err) {
		r.terminations.forget(sandbox.UID)
		return fmt.Errorf("failed to delete pod: %w", err)
	}
	return nil
}

// releaseCapacity frees the Sandbox's reservation without waiting for a Pod:
// the caller established that nothing of this Sandbox is left running.
func (r *SandboxReconciler) releaseCapacity(sandbox *sandboxv1beta1.Sandbox, key types.NamespacedName) {
	if r.Capacity == nil || sandbox == nil {
		return
	}
	r.Capacity.forget(key)
	r.Capacity.ledger.Release(sandbox.UID)
}

// terminationDeadline is the latest the Sandbox waits for pod to disappear.
func terminationDeadline(pod *corev1.Pod) time.Time {
	grace := defaultPodTerminationGrace
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		grace = time.Duration(*pod.Spec.TerminationGracePeriodSeconds) * time.Second
	}
	since := pod.DeletionTimestamp
	if since == nil {
		since = &metav1.Time{Time: time.Now()}
	}
	return since.Add(grace + terminationWaitSlack)
}

// planTermination decides how long the Pod gets between SIGTERM and SIGKILL.
func (r *SandboxReconciler) planTermination(sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod) terminationPlan {
	if declared := sandbox.Spec.PodTemplate.Spec.TerminationGracePeriodSeconds; declared != nil {
		// The author declared the window, and the Pod already carries it.
		return terminationPlan{grace: time.Duration(*declared) * time.Second}
	}
	if !sandboxHasWork(sandbox, pod) {
		return terminationPlan{grace: 0, override: true}
	}
	if r.Termination == nil {
		return terminationPlan{grace: defaultPodTerminationGrace}
	}
	key := terminationLearnerKey(sandbox)
	decision := r.Termination.Next(key)
	return terminationPlan{
		grace:      decision.Grace,
		override:   true,
		learnerKey: key,
		learn:      true,
		probe:      decision.Probe,
	}
}

// sandboxHasWork reports whether a SIGTERM could still have work to flush.
func sandboxHasWork(sandbox *sandboxv1beta1.Sandbox, pod *corev1.Pod) bool {
	if len(pod.Status.ContainerStatuses) > 0 {
		terminated := true
		for _, status := range pod.Status.ContainerStatuses {
			if status.State.Terminated == nil {
				terminated = false
				break
			}
		}
		if terminated {
			return false
		}
	}
	// A warm pool member no claim has adopted is a spare: nothing inside it has
	// ever been handed to a user. Adoption replaces the pool's controller
	// reference with the claim's and drops the pool label.
	if _, spare := sandbox.Labels[sandboxv1beta1.SandboxWarmPoolLabel]; spare {
		controllerRef := metav1.GetControllerOf(sandbox)
		if controllerRef == nil || controllerRef.Kind != extensionsv1beta1.SandboxClaimKind {
			return false
		}
	}
	return true
}

// terminationLearnerKey groups the samples of one template, so learning on a
// busy template cannot shorten the grace period of another one.
func terminationLearnerKey(sandbox *sandboxv1beta1.Sandbox) string {
	return sandbox.Namespace + "/" + sandbox.Annotations[sandboxv1beta1.SandboxTemplateRefAnnotation]
}

// observeTermination turns the disappearance of a Pod this controller deleted
// into a learner sample.
func (r *SandboxReconciler) observeTermination(sandboxUID types.UID, now time.Time) {
	if r.Termination == nil {
		return
	}
	pending, ok := r.terminations.take(sandboxUID)
	if !ok {
		return
	}
	elapsed := now.Sub(pending.issuedAt)
	clean := pending.grace > 0 && elapsed+terminationObserveSlack < pending.grace
	r.Termination.Observe(pending.learnerKey, termination.Sample{Clean: clean, Elapsed: elapsed}, pending.probe)
}
