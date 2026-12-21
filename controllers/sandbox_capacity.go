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
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/internal/capacity"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

// capacityRetryDelays is how long a Sandbox that was not admitted waits before
// it asks again. The delays grow because every queued Sandbox retries through
// this controller, and a cluster that is short of capacity is exactly the case
// where a fixed 30s interval would produce a retry storm. A Node capacity change
// or another Sandbox's deletion wakes the queue immediately instead.
var capacityRetryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// CapacityGate bounds Sandbox admission by the capacity the Nodes can carry.
//
// A Sandbox that is admitted keeps its reservation until it is deleted or
// suspended, so the accounting does not depend on the Sandbox's Pod being
// visible in the informer cache yet.
type CapacityGate struct {
	ledger *capacity.Ledger
	// overcommitFactor scales the Node allocatable budget. 1 admits declared
	// capacity up to the allocatable total.
	overcommitFactor float64

	mu       sync.Mutex
	attempts map[types.NamespacedName]int
	// seeded reports whether the ledger has been built from the existing
	// inventory. A startup gate waits for RebuildCapacity before admitting,
	// so a restart cannot admit a burst against an empty ledger.
	seeded bool
	seedCh chan struct{}
	// policy selects which waiting Sandboxes may be admitted. Empty means
	// strict FIFO, matching the historical behavior.
	policy        capacity.Policy
	policyOptions capacity.PolicyOptions
}

// NewCapacityGate returns a gate that admits declared capacity up to
// overcommitFactor times the Nodes' allocatable total.
func NewCapacityGate(overcommitFactor float64) *CapacityGate {
	return &CapacityGate{
		ledger:           capacity.NewLedger(),
		overcommitFactor: overcommitFactor,
		attempts:         map[types.NamespacedName]int{},
		seeded:           true,
		policy:           capacity.PolicyStrictFIFO,
	}
}

// SetAdmissionPolicy selects the admission policy used for new decisions.
// It is intended to be called once during controller startup, before
// reconcilers run.
func (g *CapacityGate) SetAdmissionPolicy(policy capacity.Policy, opts capacity.PolicyOptions) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.policy = policy
	g.policyOptions = opts
}

func (g *CapacityGate) admissionPolicy() (capacity.Policy, capacity.PolicyOptions) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.policy == "" {
		return capacity.PolicyStrictFIFO, capacity.PolicyOptions{}
	}
	return g.policy, g.policyOptions
}

// RequireSeed makes admission wait for RebuildCapacity to seed the ledger.
// The controller calls it once before starting the reconcilers; tests and
// callers that construct a gate around a known-empty ledger keep the default
// already-seeded behavior.
func (g *CapacityGate) RequireSeed() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seeded = false
	g.seedCh = make(chan struct{})
}

// markSeeded releases admission waiters once the ledger has been built.
func (g *CapacityGate) markSeeded() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seeded {
		return
	}
	g.seeded = true
	if g.seedCh != nil {
		close(g.seedCh)
		g.seedCh = nil
	}
}

// waitForSeed blocks until the initial ledger seed completes or ctx is done.
func (g *CapacityGate) waitForSeed(ctx context.Context) error {
	g.mu.Lock()
	if g.seeded {
		g.mu.Unlock()
		return nil
	}
	ch := g.seedCh
	g.mu.Unlock()
	log.FromContext(ctx).Info("Waiting for the capacity ledger seed before admission")
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// admitCapacity decides whether sandbox may create its Pod, and records its
// reservation when it may. When it may not, the returned duration is how long to
// wait before asking again.
func (r *SandboxReconciler) admitCapacity(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) (bool, time.Duration, error) {
	gate := r.Capacity
	if gate == nil {
		return true, 0, nil
	}
	if err := gate.waitForSeed(ctx); err != nil {
		return false, 0, err
	}
	key := client.ObjectKeyFromObject(sandbox)
	start := time.Now()
	result := asmetrics.CapacityResultError
	defer func() {
		asmetrics.RecordCapacityDecision(time.Since(start), sandbox.Namespace, result)
	}()

	cost, err := capacity.PodRequirementsWithWorkspace(&sandbox.Spec.PodTemplate.Spec, sandbox.Spec.Workspace)
	if err != nil {
		// No declared upper bound means the Sandbox could take the whole Node,
		// so it cannot be admitted and there is nothing to reserve.
		result = asmetrics.CapacityResultMissingLimits
		setCapacityCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonMissingLimits, err.Error())
		return false, gate.retryDelay(key), nil
	}

	budget, external, err := gate.budget(ctx, r.Client)
	if err != nil {
		return false, 0, err
	}
	waiting, ownerUsage, err := r.waitingSandboxes(ctx, sandbox)
	if err != nil {
		return false, 0, err
	}
	policy, policyOptions := gate.admissionPolicy()
	now := time.Now()
	waitSince, queued := sandboxWaitSince(sandbox)
	wasHeld := gate.hasReservation(sandbox.UID)

	decision := gate.ledger.AdmitWithPolicy(capacity.Request{
		UID:        sandbox.UID,
		Key:        key,
		Created:    sandbox.CreationTimestamp.Time,
		Cost:       cost,
		Waiting:    waiting,
		Committed:  external,
		Budget:     budget,
		WaitSince:  waitSince,
		Owner:      sandbox.Namespace,
		Pool:       isPoolSandbox(sandbox),
		OwnerUsage: ownerUsage,
		Now:        now,
	}, policy, policyOptions)
	if policy != capacity.PolicyStrictFIFO {
		asmetrics.RecordAdmissionPolicyDecision(sandbox.Namespace, string(policy), decisionResult(decision.Admitted))
		// Only an admission that actually went through the InsufficientCapacity
		// queue records a wait sample. A Sandbox admitted immediately, or resumed
		// after a previous admission, has no wait start and must not report its
		// whole lifetime since creation.
		if decision.Admitted && !wasHeld && queued {
			if waited := now.Sub(waitSince); waited >= 0 {
				asmetrics.RecordAdmissionWait(waited, sandbox.Namespace, asmetrics.CapacityResultAdmitted)
			}
		}
	}
	if decision.Admitted {
		result = asmetrics.CapacityResultAdmitted
		gate.forget(key)
		setCapacityCondition(sandbox, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonSufficientCapacity,
			fmt.Sprintf("Admitted %s of the %s budget", cost, decision.Budget))
		return true, 0, nil
	}

	result = asmetrics.CapacityResultInsufficient
	setCapacityCondition(sandbox, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonInsufficientCapacity,
		fmt.Sprintf("Needs %s; %s of the %s budget is admitted; queue position %d",
			cost, decision.Used, decision.Budget, decision.Rank))
	return false, gate.retryDelay(key), nil
}

// budget returns the capacity Sandboxes may declare and the capacity that Pods
// outside the sandbox path already reserve.
func (g *CapacityGate) budget(ctx context.Context, reader client.Reader) (capacity.Resource, capacity.Resource, error) {
	nodes := &corev1.NodeList{}
	if err := reader.List(ctx, nodes); err != nil {
		return capacity.Resource{}, capacity.Resource{}, fmt.Errorf("list Nodes for the capacity budget: %w", err)
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods); err != nil {
		return capacity.Resource{}, capacity.Resource{}, fmt.Errorf("list Pods for the committed capacity: %w", err)
	}
	// Sandbox Pods whose Sandbox is already gone (or was deleted before a restart
	// seed) have no ledger reservation; charge them as external usage until the
	// Pod disappears instead of treating their capacity as free.
	external := capacity.ExternalUsage(pods.Items)
	external = external.Add(capacity.UnreservedSandboxPodUsage(pods.Items, g.ledger.Held))
	return capacity.Budget(nodes.Items, g.overcommitFactor), external, nil
}

// Snapshot returns the capacity no Sandbox has claimed yet, and the total budget
// it is drawn from. Reservations held by the Sandboxes in except are set aside:
// a warm pool asks with its own members, because it sizes itself against the
// whole budget rather than against what is left after itself.
func (g *CapacityGate) Snapshot(ctx context.Context, reader client.Reader, except []types.UID) (available, budget capacity.Resource, err error) {
	if err := g.waitForSeed(ctx); err != nil {
		return capacity.Resource{}, capacity.Resource{}, err
	}
	budget, external, err := g.budget(ctx, reader)
	if err != nil {
		return capacity.Resource{}, capacity.Resource{}, err
	}
	return budget.Subtract(external).Subtract(g.ledger.ReservedExcept(except)), budget, nil
}

// waitingSandboxes returns the Sandboxes that are waiting for capacity. They
// cover the Sandboxes that hold no reservation and have no backing Pod, so their
// declared capacity is nowhere else in the accounting, and they queue ahead of
// any Sandbox created after them.
func (r *SandboxReconciler) waitingSandboxes(ctx context.Context, sandbox *sandboxv1beta1.Sandbox) ([]capacity.Peer, map[string]capacity.Resource, error) {
	sandboxes := &sandboxv1beta1.SandboxList{}
	if err := r.List(ctx, sandboxes); err != nil {
		return nil, nil, fmt.Errorf("list Sandboxes for the capacity queue: %w", err)
	}
	waiting := make([]capacity.Peer, 0, len(sandboxes.Items))
	ownerUsage := make(map[string]capacity.Resource)
	for i := range sandboxes.Items {
		peer := &sandboxes.Items[i]
		if peer.UID == sandbox.UID {
			continue
		}
		if r.Capacity.hasReservation(peer.UID) || hasBackingPod(peer) {
			// Suspended and deleting Sandboxes keep their reservation until the
			// Pod is gone, so their owner still occupies that capacity for
			// fair-share accounting.
			ownerUsage[peer.Namespace] = ownerUsage[peer.Namespace].Add(capacity.TemplateCostWithWorkspace(&peer.Spec.PodTemplate.Spec, peer.Spec.Workspace))
			continue
		}
		if !peer.DeletionTimestamp.IsZero() || peer.Spec.OperatingMode == sandboxv1beta1.SandboxOperatingModeSuspended {
			continue
		}
		cost, err := capacity.PodRequirementsWithWorkspace(&peer.Spec.PodTemplate.Spec, peer.Spec.Workspace)
		if err != nil {
			// A Sandbox that cannot be admitted does not hold capacity back.
			continue
		}
		waitSince, _ := sandboxWaitSince(peer)
		waiting = append(waiting, capacity.Peer{
			UID:       peer.UID,
			Key:       client.ObjectKeyFromObject(peer),
			Created:   peer.CreationTimestamp.Time,
			Cost:      cost,
			WaitSince: waitSince,
			Owner:     peer.Namespace,
			Pool:      isPoolSandbox(peer),
		})
	}
	return waiting, ownerUsage, nil
}

// sandboxWaitSince returns when the Sandbox entered the InsufficientCapacity
// queue. The boolean is false when the Sandbox is not currently queued, so
// callers can avoid treating creation time as a wait start.
func sandboxWaitSince(sandbox *sandboxv1beta1.Sandbox) (time.Time, bool) {
	condition := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionCapacityAvailable))
	if condition != nil && condition.Status == metav1.ConditionFalse &&
		condition.Reason == sandboxv1beta1.SandboxReasonInsufficientCapacity &&
		!condition.LastTransitionTime.IsZero() {
		return condition.LastTransitionTime.Time, true
	}
	return time.Time{}, false
}

func isPoolSandbox(sandbox *sandboxv1beta1.Sandbox) bool {
	return sandbox.Labels[sandboxv1beta1.SandboxWarmPoolLabel] != ""
}

func decisionResult(admitted bool) string {
	if admitted {
		return asmetrics.CapacityResultAdmitted
	}
	return asmetrics.CapacityResultInsufficient
}

// hasBackingPod reports whether the Sandbox status shows a backing Pod.
func hasBackingPod(sandbox *sandboxv1beta1.Sandbox) bool {
	condition := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	return condition != nil && condition.Reason != sandboxv1beta1.SandboxReasonPodAbsent
}

// releaseCapacityIfDrained frees the Sandbox's share of the budget once nothing
// is left running for it.
//
// A deleted or suspended Sandbox outlives its own deletion by its Pod's
// termination grace period (Kubernetes defaults to 30s), and releasing at the
// Sandbox's deletion would admit the next Sandbox onto capacity that the still
// terminating Pod occupies. So the reservation is held until the Pod carrying
// this Sandbox's UID is gone; the Pod watch (Owns) re-triggers the reconcile
// that finally releases it.
func (r *SandboxReconciler) releaseCapacityIfDrained(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, key types.NamespacedName) {
	if r.Capacity == nil {
		return
	}
	uid := types.UID("")
	if sandbox != nil {
		uid = sandbox.UID
	}
	if uid == "" {
		if held, ok := r.Capacity.ledger.UIDForKey(key); ok {
			uid = held
		}
	}
	if uid != "" {
		pods := &corev1.PodList{}
		if err := r.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabels{
			sandboxv1beta1.SandboxUIDLabel: string(uid),
		}); err != nil {
			// Keep the reservation: over-counting capacity delays an admission,
			// admitting twice can take a Node down.
			log.FromContext(ctx).Error(err, "Failed to check for a lingering Pod; holding the capacity reservation",
				"sandbox", key)
			return
		}
		if len(pods.Items) > 0 {
			return
		}
	}
	r.Capacity.forget(key)
	if uid != "" {
		r.Capacity.ledger.Release(uid)
		return
	}
	r.Capacity.ledger.ReleaseKey(key)
}

// RebuildCapacity seeds the reservation table from the Sandboxes that already
// back a Pod. A controller restart would otherwise start from an empty table and
// admit a second full burst on top of what is already running. It runs once,
// after the caches have synced.
func (r *SandboxReconciler) RebuildCapacity(ctx context.Context) (int, error) {
	gate := r.Capacity
	if gate == nil {
		return 0, nil
	}
	sandboxes := &sandboxv1beta1.SandboxList{}
	if err := r.List(ctx, sandboxes); err != nil {
		return 0, fmt.Errorf("list Sandboxes: %w", err)
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods); err != nil {
		return 0, fmt.Errorf("list Pods: %w", err)
	}
	backed := make(map[types.UID]struct{}, len(pods.Items))
	for i := range pods.Items {
		if uid, ok := pods.Items[i].Labels[sandboxv1beta1.SandboxUIDLabel]; ok {
			backed[types.UID(uid)] = struct{}{}
		}
	}
	gate.ledger.Reset()
	seeded := 0
	for i := range sandboxes.Items {
		sandbox := &sandboxes.Items[i]
		if _, ok := backed[sandbox.UID]; !ok || !sandbox.DeletionTimestamp.IsZero() {
			continue
		}
		gate.ledger.Hold(sandbox.UID, client.ObjectKeyFromObject(sandbox), capacity.TemplateCostWithWorkspace(&sandbox.Spec.PodTemplate.Spec, sandbox.Spec.Workspace))
		seeded++
	}
	// Pods of deleted Sandboxes are intentionally not held here; budget charges
	// unreserved Sandbox Pods as external usage until they disappear.
	gate.markSeeded()
	return seeded, nil
}

// queuedSandboxes maps a cluster-wide capacity change to every Sandbox that is
// waiting for capacity: a queued Sandbox has no child resources, so nothing else
// wakes it when capacity frees up.
func (r *SandboxReconciler) queuedSandboxes(ctx context.Context, _ client.Object) []reconcile.Request {
	sandboxes := &sandboxv1beta1.SandboxList{}
	if err := r.List(ctx, sandboxes); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(sandboxes.Items))
	for i := range sandboxes.Items {
		sandbox := &sandboxes.Items[i]
		condition := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionCapacityAvailable))
		if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != sandboxv1beta1.SandboxReasonInsufficientCapacity {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sandbox)})
	}
	return requests
}

// nodeCapacityChangePredicate filters Node events down to the ones that can move
// the budget: a Node appearing or leaving, becoming unschedulable, changing
// Ready state, or changing its allocatable total.
func nodeCapacityChangePredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, oldOK := e.ObjectOld.(*corev1.Node)
			newNode, newOK := e.ObjectNew.(*corev1.Node)
			if !oldOK || !newOK {
				return false
			}
			return oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable ||
				nodeIsReady(oldNode) != nodeIsReady(newNode) ||
				!apiequality.Semantic.DeepEqual(oldNode.Status.Allocatable, newNode.Status.Allocatable)
		},
	}
}

// podGonePredicate passes only the deletion of a Pod that belongs to a Sandbox:
// that is the moment the capacity its reservation held actually frees up.
func podGonePredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		DeleteFunc: func(e event.DeleteEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			if !ok {
				return false
			}
			_, sandboxPod := pod.Labels[sandboxv1beta1.SandboxUIDLabel]
			return sandboxPod
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
	}
}

// sandboxDeletedPredicate passes only deletions: a deleted Sandbox releases its
// reservation, which can admit the Sandboxes queued behind it.
func sandboxDeletedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
	}
}

// nodeIsReady reports whether the Node reports Ready=True.
func nodeIsReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// setCapacityCondition records the admission verdict on the Sandbox.
func setCapacityCondition(sandbox *sandboxv1beta1.Sandbox, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&sandbox.Status.Conditions, metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionCapacityAvailable),
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: sandbox.Generation,
	})
}

// hasReservation reports whether the Sandbox already holds capacity.
func (g *CapacityGate) hasReservation(uid types.UID) bool {
	return g.ledger.Held(uid)
}

// HasReservation reports whether uid currently holds a reservation. WarmPool
// sizing uses it to distinguish queued Sandboxes from admitted ones.
func (g *CapacityGate) HasReservation(uid types.UID) bool {
	if g == nil {
		return false
	}
	return g.hasReservation(uid)
}

// retryDelay returns how long to wait before retrying admission, growing the
// delay with each consecutive refusal.
func (g *CapacityGate) retryDelay(key types.NamespacedName) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.attempts == nil {
		g.attempts = map[types.NamespacedName]int{}
	}
	attempt := g.attempts[key]
	g.attempts[key] = attempt + 1
	if attempt >= len(capacityRetryDelays) {
		attempt = len(capacityRetryDelays) - 1
	}
	return capacityRetryDelays[attempt]
}

// forget clears the retry delay of a key.
func (g *CapacityGate) forget(key types.NamespacedName) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.attempts, key)
}
