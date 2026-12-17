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

// Package capacity bounds the capacity the controller hands out.
//
// The scheduler places a Pod on its requests, but a Sandbox may then use up to
// its limits. A burst of Sandboxes therefore schedules cleanly and then competes
// for the same CPU and memory on the Nodes. This package keeps a reservation
// table of the limits already admitted, so the controller can refuse to create a
// Pod beyond what the Nodes can carry.
package capacity

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

// Resource is a CPU and memory pair.
type Resource struct {
	MilliCPU int64
	Memory   int64
}

// Add returns r plus o.
func (r Resource) Add(o Resource) Resource {
	return Resource{MilliCPU: r.MilliCPU + o.MilliCPU, Memory: r.Memory + o.Memory}
}

// LessOrEqual reports whether r fits within o.
func (r Resource) LessOrEqual(o Resource) bool {
	return r.MilliCPU <= o.MilliCPU && r.Memory <= o.Memory
}

// Subtract returns r minus o, never below zero. A cluster that is over-committed
// by non-sandbox Pods has no capacity left to hand out, not a negative one.
func (r Resource) Subtract(o Resource) Resource {
	return Resource{
		MilliCPU: max(0, r.MilliCPU-o.MilliCPU),
		Memory:   max(0, r.Memory-o.Memory),
	}
}

// Slots returns how many Pods of cost fit into available, bounded by the scarcer
// of the two dimensions. A cost that declares nothing is unbounded.
func Slots(available, cost Resource) int {
	slots := math.MaxInt32
	if cost.MilliCPU > 0 {
		slots = min(slots, int(available.MilliCPU/cost.MilliCPU))
	}
	if cost.Memory > 0 {
		slots = min(slots, int(available.Memory/cost.Memory))
	}
	return max(0, slots)
}

// IsZero reports whether r declares nothing.
func (r Resource) IsZero() bool {
	return r.MilliCPU == 0 && r.Memory == 0
}

// String renders r as "2/4Gi" for a status message.
func (r Resource) String() string {
	return resource.NewMilliQuantity(r.MilliCPU, resource.DecimalSI).String() + "/" +
		resource.NewQuantity(r.Memory, resource.BinarySI).String()
}

// MissingLimitsError reports a Pod template with no declared upper bound. A
// container without both a CPU and a memory limit can consume any amount, so
// admitting it would make the reservation table meaningless.
type MissingLimitsError struct {
	Container string
	Resources []string
}

func (e *MissingLimitsError) Error() string {
	return fmt.Sprintf("container %q sets no %s limit", e.Container, strings.Join(e.Resources, " or "))
}

// PodRequirements returns the capacity spec declares. It sums, over the init
// containers and containers, the larger of each container's requests and
// limits, and fails when a container leaves a limit unset.
func PodRequirements(spec *corev1.PodSpec) (Resource, error) {
	total := Resource{}
	for _, container := range slices.Concat(spec.InitContainers, spec.Containers) {
		var missing []string
		cpuLimit, hasCPULimit := container.Resources.Limits[corev1.ResourceCPU]
		if !hasCPULimit {
			missing = append(missing, "CPU")
		}
		memoryLimit, hasMemoryLimit := container.Resources.Limits[corev1.ResourceMemory]
		if !hasMemoryLimit {
			missing = append(missing, "memory")
		}
		if len(missing) > 0 {
			return Resource{}, &MissingLimitsError{Container: container.Name, Resources: missing}
		}
		total.MilliCPU += max(cpuLimit.MilliValue(), container.Resources.Requests.Cpu().MilliValue())
		total.Memory += max(memoryLimit.Value(), container.Resources.Requests.Memory().Value())
	}
	return total, nil
}

// TemplateCost returns the capacity a Pod template declares, treating a missing
// limit as the request. The ledger uses it for Sandboxes that exist already: a
// Sandbox that cannot be admitted today must still be accounted for.
func TemplateCost(spec *corev1.PodSpec) Resource {
	total := Resource{}
	for _, container := range slices.Concat(spec.InitContainers, spec.Containers) {
		total.MilliCPU += max(container.Resources.Limits.Cpu().MilliValue(), container.Resources.Requests.Cpu().MilliValue())
		total.Memory += max(container.Resources.Limits.Memory().Value(), container.Resources.Requests.Memory().Value())
	}
	return total
}

// PodRequests returns the capacity a Pod reserves on its Node: the sum of its
// container requests.
func PodRequests(pod *corev1.Pod) Resource {
	total := Resource{}
	for _, container := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		total.MilliCPU += container.Resources.Requests.Cpu().MilliValue()
		total.Memory += container.Resources.Requests.Memory().Value()
	}
	return total
}

// Budget returns the capacity Sandboxes may declare: the allocatable CPU and
// memory of the schedulable, Ready Nodes, scaled by factor.
//
// Allocatable already excludes kube-reserved and eviction thresholds. Pods that
// do not back a Sandbox are subtracted separately, by ExternalUsage.
func Budget(nodes []corev1.Node, factor float64) Resource {
	total := Resource{}
	for i := range nodes {
		node := &nodes[i]
		if node.Spec.Unschedulable || !nodeReady(node) {
			continue
		}
		total.MilliCPU += node.Status.Allocatable.Cpu().MilliValue()
		total.Memory += node.Status.Allocatable.Memory().Value()
	}
	if factor > 0 && factor != 1 {
		total.MilliCPU = int64(float64(total.MilliCPU) * factor)
		total.Memory = int64(float64(total.Memory) * factor)
	}
	return total
}

// nodeReady reports whether the Node reports Ready=True.
func nodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// ExternalUsage returns the capacity that Pods which do not back a Sandbox
// reserve. Sandbox Pods are counted through their reservation instead, so this
// skips them; terminal Pods hold nothing.
func ExternalUsage(pods []corev1.Pod) Resource {
	total := Resource{}
	for i := range pods {
		pod := &pods[i]
		if _, backsSandbox := pod.Labels[sandboxv1beta1.SandboxUIDLabel]; backsSandbox {
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		total = total.Add(PodRequests(pod))
	}
	return total
}

// UnreservedSandboxPodUsage returns the declared capacity of Sandbox Pods that
// have no ledger reservation. A controller restart seeds reservations for live
// Sandboxes only, so Pods whose Sandbox is already deleted (or being deleted)
// still occupy the Node without a reservation; counting them here keeps the
// budget accurate until the Pod disappears. Terminal Pods hold nothing.
func UnreservedSandboxPodUsage(pods []corev1.Pod, held func(types.UID) bool) Resource {
	total := Resource{}
	for i := range pods {
		pod := &pods[i]
		uid, backsSandbox := pod.Labels[sandboxv1beta1.SandboxUIDLabel]
		if !backsSandbox {
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if held != nil && held(types.UID(uid)) {
			continue
		}
		total = total.Add(TemplateCost(&pod.Spec))
	}
	return total
}

// Ledger is the reservation table. It records the capacity each admitted
// Sandbox declares, keyed by the Sandbox UID, and releases it when the Sandbox
// is deleted or suspended.
//
// The reservation covers the Sandbox's whole life rather than only the window
// before its Pod appears, so the accounting does not depend on informer lag: a
// Pod the cache has not observed yet already holds its share.
type Ledger struct {
	mu   sync.Mutex
	held map[types.UID]entry
}

type entry struct {
	key  types.NamespacedName
	cost Resource
}

// NewLedger returns an empty reservation table.
func NewLedger() *Ledger {
	return &Ledger{held: map[types.UID]entry{}}
}

// Hold records cost for the Sandbox uid. Repeated calls keep the first cost.
func (l *Ledger) Hold(uid types.UID, key types.NamespacedName, cost Resource) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, exists := l.held[uid]; exists {
		return
	}
	l.held[uid] = entry{key: key, cost: cost}
}

// Release drops the reservation for uid.
func (l *Ledger) Release(uid types.UID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.held, uid)
}

// ReleaseKey drops the reservation for key. Callers use it where only a request
// key is available, such as a Sandbox that is already gone.
func (l *Ledger) ReleaseKey(key types.NamespacedName) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for uid, held := range l.held {
		if held.key == key {
			delete(l.held, uid)
		}
	}
}

// UIDForKey returns the uid holding the reservation for key. Callers use it where
// a Sandbox is already gone and only the request key is known, but they still
// need the uid to decide whether the Sandbox's Pod is gone too.
func (l *Ledger) UIDForKey(key types.NamespacedName) (types.UID, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for uid, held := range l.held {
		if held.key == key {
			return uid, true
		}
	}
	return "", false
}

// Held reports whether uid holds a reservation.
func (l *Ledger) Held(uid types.UID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, held := l.held[uid]
	return held
}

// Len returns the number of reservations.
func (l *Ledger) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.held)
}

// Total returns the sum of all reservations.
func (l *Ledger) Total() Resource {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.totalLocked()
}

// ReservedExcept returns the sum of the reservations held by every Sandbox but
// the ones in except. A pool calls it with its own members: the pool sizes
// itself by how many slots the budget can carry in total, so counting its own
// members on both sides would halve the target.
func (l *Ledger) ReservedExcept(except []types.UID) Resource {
	l.mu.Lock()
	defer l.mu.Unlock()
	skip := make(map[types.UID]struct{}, len(except))
	for _, uid := range except {
		skip[uid] = struct{}{}
	}
	total := Resource{}
	for uid, held := range l.held {
		if _, skipped := skip[uid]; skipped {
			continue
		}
		total = total.Add(held.cost)
	}
	return total
}

func (l *Ledger) totalLocked() Resource {
	total := Resource{}
	for _, held := range l.held {
		total = total.Add(held.cost)
	}
	return total
}

// Reset drops every reservation. The controller calls it when it seeds the
// table from the Sandboxes that already exist.
func (l *Ledger) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = map[types.UID]entry{}
}

// Peer is a Sandbox waiting for capacity.
type Peer struct {
	UID     types.UID
	Key     types.NamespacedName
	Created time.Time
	Cost    Resource
	// WaitSince is when the peer started waiting; zero falls back to Created.
	WaitSince time.Time
	// Owner groups Sandboxes for fair-share admission; empty falls back to the
	// namespace.
	Owner string
	// Pool marks a WarmPool member, which yields to waiting user Sandboxes.
	Pool bool
}

// Request is one Sandbox asking to be admitted.
type Request struct {
	// UID identifies the Sandbox and keys its reservation.
	UID types.UID
	// Key is the Sandbox namespace and name, which breaks creation-time ties.
	Key types.NamespacedName
	// Created is the Sandbox creation time. Queue order is by (Created, Key), so
	// every waiting Sandbox sees the same order.
	Created time.Time
	// Cost is what this Sandbox declares.
	Cost Resource
	// Waiting are the other Sandboxes that are waiting for capacity.
	Waiting []Peer
	// Committed is the capacity already used by things this ledger does not
	// track: Pods that do not back a Sandbox.
	Committed Resource
	// Budget is the capacity Sandboxes may declare in total.
	Budget Resource
	// WaitSince is when this Sandbox started waiting; zero falls back to Created.
	WaitSince time.Time
	// Owner groups Sandboxes for fair-share admission; empty falls back to the
	// namespace.
	Owner string
	// Pool marks a WarmPool member, which yields to waiting user Sandboxes.
	Pool bool
	// OwnerUsage is the current per-owner allocation for fair-share decisions.
	OwnerUsage map[string]Resource
	// Now is the clock used for aging; zero uses time.Now().
	Now time.Time
}

// Decision reports the outcome of one admission attempt.
type Decision struct {
	Admitted bool
	// Rank is the Sandbox position in the queue: 1 means no waiting Sandbox was
	// created earlier.
	Rank int
	// Used is the capacity committed before this request: reservations and
	// non-Sandbox Pods.
	Used   Resource
	Budget Resource
}

// Admit decides whether req fits and, when it does, records the reservation.
// Peers that already hold a reservation are skipped because their capacity is
// already part of Used.
//
// A Sandbox never overtakes an earlier one: admission requires the whole queue
// ahead of it to fit as well, so a sequence of small requests cannot starve a
// large one that is still waiting.
func (l *Ledger) Admit(req Request) Decision {
	return l.AdmitWithPolicy(req, PolicyStrictFIFO, PolicyOptions{})
}

// AdmitWithPolicy decides whether req fits under policy and, when it does,
// records the reservation. The strict-FIFO path matches Admit; non-strict
// policies evaluate req together with the waiting peers using the same selector
// as AdmitBatch, but only reserve req itself. Peers selected earlier in the
// simulated batch are not reserved here; holding req alone is always within
// budget because the selected prefix plus req fit.
func (l *Ledger) AdmitWithPolicy(req Request, policy Policy, opts PolicyOptions) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()

	used := l.totalLocked().Add(req.Committed)
	if _, held := l.held[req.UID]; held {
		return Decision{Admitted: true, Rank: 1, Used: used, Budget: req.Budget}
	}

	waitingPeers := make([]Peer, 0, len(req.Waiting))
	for _, peer := range req.Waiting {
		if peer.UID == req.UID {
			continue
		}
		if _, held := l.held[peer.UID]; held {
			continue
		}
		waitingPeers = append(waitingPeers, peer)
	}

	if policy == "" || policy == PolicyStrictFIFO {
		var ahead []Peer
		for _, peer := range waitingPeers {
			if !aheadOf(peer.Created, peer.Key, req.Created, req.Key) {
				continue
			}
			ahead = append(ahead, peer)
		}
		slices.SortFunc(ahead, func(a, b Peer) int {
			return compareQueue(a.Created, a.Key, b.Created, b.Key)
		})
		need := used.Add(req.Cost)
		for _, peer := range ahead {
			need = need.Add(peer.Cost)
		}
		decision := Decision{Rank: len(ahead) + 1, Used: used, Budget: req.Budget}
		if !need.LessOrEqual(req.Budget) {
			return decision
		}
		decision.Admitted = true
		l.held[req.UID] = entry{key: req.Key, cost: req.Cost}
		return decision
	}

	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	candidates := make([]Candidate, 0, len(waitingPeers)+1)
	for _, peer := range waitingPeers {
		candidates = append(candidates, candidateFromPeer(peer))
	}
	self := Candidate{
		UID:       req.UID,
		Key:       req.Key,
		Cost:      req.Cost,
		Created:   req.Created,
		WaitSince: req.WaitSince,
		Owner:     req.Owner,
		Pool:      req.Pool,
	}
	candidates = append(candidates, self)
	selected := selectAdmissions(candidates, used, req.Budget, req.OwnerUsage, policy, opts, now)

	rank := 1
	for _, peer := range waitingPeers {
		if aheadOf(peer.Created, peer.Key, req.Created, req.Key) {
			rank++
		}
	}
	decision := Decision{Rank: rank, Used: used, Budget: req.Budget}
	for i := range selected {
		if selected[i].UID != req.UID {
			continue
		}
		decision.Admitted = true
		l.held[req.UID] = entry{key: req.Key, cost: req.Cost}
		return decision
	}
	return decision
}

func candidateFromPeer(peer Peer) Candidate {
	return Candidate{
		UID:       peer.UID,
		Key:       peer.Key,
		Cost:      peer.Cost,
		Created:   peer.Created,
		WaitSince: peer.WaitSince,
		Owner:     peer.Owner,
		Pool:      peer.Pool,
	}
}

// compareQueue orders two Sandboxes by creation time, breaking ties by name so
// every waiting Sandbox sees the same total order.
//
// The API server records creation timestamps with second precision, while a
// caller holds the object it is admitting without that truncation. Comparing the
// raw values would let a sub-second difference make a later Sandbox look earlier,
// so both sides are truncated first.
func compareQueue(aCreated time.Time, aKey types.NamespacedName, bCreated time.Time, bKey types.NamespacedName) int {
	if c := aCreated.Truncate(time.Second).Compare(bCreated.Truncate(time.Second)); c != 0 {
		return c
	}
	return strings.Compare(aKey.String(), bKey.String())
}

// aheadOf reports whether the Sandbox at (created, key) is ordered before
// (otherCreated, otherKey).
func aheadOf(created time.Time, key types.NamespacedName, otherCreated time.Time, otherKey types.NamespacedName) bool {
	return compareQueue(created, key, otherCreated, otherKey) < 0
}
