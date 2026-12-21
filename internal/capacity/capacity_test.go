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
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

func container(cpuRequest, cpuLimit, memoryRequest, memoryLimit string) corev1.Container {
	limits := corev1.ResourceList{}
	requests := corev1.ResourceList{}
	if cpuLimit != "" {
		limits[corev1.ResourceCPU] = resource.MustParse(cpuLimit)
	}
	if memoryLimit != "" {
		limits[corev1.ResourceMemory] = resource.MustParse(memoryLimit)
	}
	if cpuRequest != "" {
		requests[corev1.ResourceCPU] = resource.MustParse(cpuRequest)
	}
	if memoryRequest != "" {
		requests[corev1.ResourceMemory] = resource.MustParse(memoryRequest)
	}
	resources := corev1.ResourceRequirements{Limits: limits, Requests: requests}
	return corev1.Container{Name: "c", Resources: resources}
}

func TestPodRequirementsUsesLargerOfRequestsAndLimits(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{
		container("250m", "4", "384Mi", "6Gi"),
	}}
	got, err := PodRequirements(spec)
	require.NoError(t, err)
	require.Equal(t, Resource{MilliCPU: 4000, Memory: 6 << 30}, got)
}

func TestPodRequirementsCountsInitContainers(t *testing.T) {
	spec := &corev1.PodSpec{
		InitContainers: []corev1.Container{container("", "1", "", "2Gi")},
		Containers:     []corev1.Container{container("", "2", "", "1Gi")},
	}
	got, err := PodRequirements(spec)
	require.NoError(t, err)
	require.Equal(t, Resource{MilliCPU: 3000, Memory: 3 << 30}, got)
}

func TestPodRequirementsRefusesMissingLimits(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{container("250m", "", "384Mi", "6Gi")}}
	_, err := PodRequirements(spec)
	var missing *MissingLimitsError
	require.ErrorAs(t, err, &missing)
	require.Equal(t, []string{"CPU"}, missing.Resources)

	spec = &corev1.PodSpec{Containers: []corev1.Container{container("", "", "", "")}}
	_, err = PodRequirements(spec)
	require.ErrorAs(t, err, &missing)
	require.Equal(t, []string{"CPU", "memory"}, missing.Resources)
}

func TestTemplateCostFallsBackToRequests(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{container("500m", "", "1Gi", "")}}
	require.Equal(t, Resource{MilliCPU: 500, Memory: 1 << 30}, TemplateCost(spec))
}

func TestBudgetSkipsUnschedulableAndNotReadyNodes(t *testing.T) {
	ready := corev1.Node{
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("16Gi"),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	unschedulable := *ready.DeepCopy()
	unschedulable.Spec.Unschedulable = true
	notReady := *ready.DeepCopy()
	notReady.Status.Conditions = nil

	nodes := []corev1.Node{ready, unschedulable, notReady}
	require.Equal(t, Resource{MilliCPU: 8000, Memory: 16 << 30}, Budget(nodes, 1))
	require.Equal(t, Resource{MilliCPU: 12000, Memory: 24 << 30}, Budget(nodes, 1.5))
}

func TestExternalUsageSkipsSandboxAndTerminalPods(t *testing.T) {
	pod := func(name string, requests corev1.ResourceList, phase corev1.PodPhase, labels map[string]string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{Requests: requests}}}},
			Status:     corev1.PodStatus{Phase: phase},
		}
	}
	requests := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("250m"),
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	}
	pods := []corev1.Pod{
		pod("other", requests, corev1.PodRunning, nil),
		pod("sandbox", requests, corev1.PodRunning, map[string]string{sandboxv1beta1.SandboxUIDLabel: "uid"}),
		pod("finished", requests, corev1.PodSucceeded, nil),
	}
	require.Equal(t, Resource{MilliCPU: 250, Memory: 128 << 20}, ExternalUsage(pods))
}

func TestLedgerAdmitsUpToBudget(t *testing.T) {
	ledger := NewLedger()
	budget := Resource{MilliCPU: 10_000, Memory: 15 * (1 << 30)}
	cost := Resource{MilliCPU: 4000, Memory: 6 << 30}

	first := ledger.Admit(Request{UID: "a", Key: types.NamespacedName{Name: "a"}, Cost: cost, Budget: budget})
	require.True(t, first.Admitted)
	require.Equal(t, 1, first.Rank)

	second := ledger.Admit(Request{UID: "b", Key: types.NamespacedName{Name: "b"}, Cost: cost, Budget: budget})
	require.True(t, second.Admitted)
	require.Equal(t, Resource{MilliCPU: 4000, Memory: 6 << 30}, second.Used)

	// 3 x 6Gi exceeds the 15Gi memory budget even though 3 x 4C fits the CPU one.
	third := ledger.Admit(Request{UID: "c", Key: types.NamespacedName{Name: "c"}, Cost: cost, Budget: budget})
	require.False(t, third.Admitted)
	require.Equal(t, Resource{MilliCPU: 8000, Memory: 12 << 30}, third.Used)
	require.Equal(t, 1, third.Rank)

	// An admitted Sandbox retries idempotently.
	again := ledger.Admit(Request{UID: "a", Key: types.NamespacedName{Name: "a"}, Cost: cost, Budget: budget})
	require.True(t, again.Admitted)
	require.Len(t, ledger.held, 2)
}

func TestLedgerCountsCommittedCapacity(t *testing.T) {
	ledger := NewLedger()
	decision := ledger.Admit(Request{
		UID:       "a",
		Key:       types.NamespacedName{Name: "a"},
		Cost:      Resource{MilliCPU: 4000, Memory: 4 << 30},
		Committed: Resource{MilliCPU: 2000, Memory: 4 << 30},
		Budget:    Resource{MilliCPU: 10_000, Memory: 6 << 30},
	})
	require.False(t, decision.Admitted)
	require.Equal(t, Resource{MilliCPU: 2000, Memory: 4 << 30}, decision.Used)
}

func TestLedgerRefusesToOvertakeAnEarlierSandbox(t *testing.T) {
	ledger := NewLedger()
	budget := Resource{MilliCPU: 5000, Memory: 5 << 30}
	now := time.Now()

	// A Sandbox larger than the whole budget can never be admitted, and the
	// smaller one created after it must not slip ahead of it.
	waiting := []Peer{{
		UID:     "big",
		Key:     types.NamespacedName{Name: "big"},
		Created: now,
		Cost:    Resource{MilliCPU: 6000, Memory: 6 << 30},
	}}
	small := Request{
		UID:     "small",
		Key:     types.NamespacedName{Name: "small"},
		Created: now.Add(time.Second),
		Cost:    Resource{MilliCPU: 100, Memory: 128 << 20},
		Waiting: waiting,
		Budget:  budget,
	}
	decision := ledger.Admit(small)
	require.False(t, decision.Admitted)
	require.Equal(t, 2, decision.Rank)

	// An earlier Sandbox is admitted first. The later one is then queued on
	// cost rather than on order, so its rank is 1.
	earlier := Request{
		UID:     "earlier",
		Key:     types.NamespacedName{Name: "earlier"},
		Created: now,
		Cost:    Resource{MilliCPU: 3000, Memory: 3 << 30},
		Budget:  budget,
	}
	require.True(t, ledger.Admit(earlier).Admitted)
	decision = ledger.Admit(Request{
		UID:     "later",
		Key:     types.NamespacedName{Name: "later"},
		Created: now.Add(2 * time.Second),
		Cost:    Resource{MilliCPU: 3000, Memory: 3 << 30},
		Waiting: []Peer{{UID: earlier.UID, Key: earlier.Key, Created: earlier.Created, Cost: earlier.Cost}},
		Budget:  budget,
	})
	require.False(t, decision.Admitted)
	require.Equal(t, 1, decision.Rank)
}

// TestLedgerSameSecondTieBreaksByName pins the known ordering limitation:
// Kubernetes CreationTimestamp has second precision, so two Sandboxes created
// in the same second are ordered by namespace/name. A lexicographically
// earlier name can therefore be admitted ahead of a same-second peer that was
// actually submitted first. Cross-second FIFO is covered by
// TestLedgerRefusesToOvertakeAnEarlierSandbox.
func TestLedgerSameSecondTieBreaksByName(t *testing.T) {
	created := time.Unix(1_700_000_000, 0) // K8s timestamp precision: whole seconds
	budget := Resource{MilliCPU: 4000, Memory: 4 << 30}
	cost := Resource{MilliCPU: 4000, Memory: 4 << 30}
	waiting := Peer{
		UID:     "m-uid",
		Key:     types.NamespacedName{Namespace: "default", Name: "m-waiting"},
		Created: created,
		Cost:    cost,
	}

	// "a-new" sorts before "m-waiting" and takes the capacity, even though the
	// same-second peer was already waiting.
	first := NewLedger()
	decision := first.Admit(Request{
		UID:     "a-uid",
		Key:     types.NamespacedName{Namespace: "default", Name: "a-new"},
		Created: created,
		Cost:    cost,
		Waiting: []Peer{waiting},
		Budget:  budget,
	})
	require.True(t, decision.Admitted)
	require.Equal(t, 1, decision.Rank)

	// The inverse name order queues behind the same-second peer.
	second := NewLedger()
	decision = second.Admit(Request{
		UID:     "z-uid",
		Key:     types.NamespacedName{Namespace: "default", Name: "z-new"},
		Created: created,
		Cost:    cost,
		Waiting: []Peer{waiting},
		Budget:  budget,
	})
	require.False(t, decision.Admitted)
	require.Equal(t, 2, decision.Rank)
}

func TestLedgerReleaseFreesCapacity(t *testing.T) {
	ledger := NewLedger()
	budget := Resource{MilliCPU: 4000, Memory: 4 << 30}
	cost := Resource{MilliCPU: 4000, Memory: 4 << 30}
	key := types.NamespacedName{Namespace: "ns", Name: "a"}

	require.True(t, ledger.Admit(Request{UID: "a", Key: key, Cost: cost, Budget: budget}).Admitted)
	require.False(t, ledger.Admit(Request{UID: "b", Key: types.NamespacedName{Name: "b"}, Cost: cost, Budget: budget}).Admitted)

	require.True(t, ledger.Held("a"))
	uid, ok := ledger.UIDForKey(key)
	require.True(t, ok)
	require.Equal(t, types.UID("a"), uid)
	_, ok = ledger.UIDForKey(types.NamespacedName{Name: "absent"})
	require.False(t, ok)
	ledger.ReleaseKey(key)
	require.False(t, ledger.Held("a"))
	require.True(t, ledger.Admit(Request{UID: "b", Key: types.NamespacedName{Name: "b"}, Cost: cost, Budget: budget}).Admitted)

	ledger.Hold("c", types.NamespacedName{Name: "c"}, cost)
	ledger.Release("b")
	ledger.Release("c")
	require.True(t, ledger.Total().IsZero())
}

func TestLedgerHoldKeepsFirstCost(t *testing.T) {
	ledger := NewLedger()
	key := types.NamespacedName{Name: "a"}
	ledger.Hold("a", key, Resource{MilliCPU: 1000, Memory: 1 << 30})
	ledger.Hold("a", key, Resource{MilliCPU: 2000, Memory: 2 << 30})
	require.Equal(t, Resource{MilliCPU: 1000, Memory: 1 << 30}, ledger.Total())
}

func TestUnreservedSandboxPodUsageCountsOrphanPods(t *testing.T) {
	sandboxPod := func(uid string, phase corev1.PodPhase, cpu, memory string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "pod-" + uid,
				Labels: map[string]string{sandboxv1beta1.SandboxUIDLabel: uid},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{container("1", cpu, "1Gi", memory)},
			},
			Status: corev1.PodStatus{Phase: phase},
		}
	}
	pods := []corev1.Pod{
		sandboxPod("held", corev1.PodRunning, "2", "2Gi"),
		sandboxPod("orphan", corev1.PodRunning, "3", "3Gi"),
		sandboxPod("finished", corev1.PodSucceeded, "4", "4Gi"),
		{ObjectMeta: metav1.ObjectMeta{Name: "external"}, Spec: corev1.PodSpec{
			Containers: []corev1.Container{container("1", "5", "1Gi", "5Gi")},
		}},
	}
	usage := UnreservedSandboxPodUsage(pods, func(uid types.UID) bool { return uid == "held" })
	require.Equal(t, Resource{MilliCPU: 3000, Memory: 3 << 30}, usage)
}

func TestResourceString(t *testing.T) {
	require.Equal(t, "4/6Gi", Resource{MilliCPU: 4000, Memory: 6 << 30}.String())
	require.Equal(t, "250m/128Mi", Resource{MilliCPU: 250, Memory: 128 << 20}.String())
}

func TestResourceSubtractClampsAtZero(t *testing.T) {
	budget := Resource{MilliCPU: 4000, Memory: 4 << 30}
	require.Equal(t, Resource{MilliCPU: 2000, Memory: 2 << 30}, budget.Subtract(Resource{MilliCPU: 2000, Memory: 2 << 30}))
	require.Equal(t, Resource{}, budget.Subtract(Resource{MilliCPU: 8000, Memory: 8 << 30}))
	require.Equal(t, Resource{MilliCPU: 3000}, budget.Subtract(Resource{MilliCPU: 1000, Memory: 8 << 30}),
		"an over-committed dimension leaves no capacity, not a negative one")
}

func TestSlotsTakesTheScarcerDimension(t *testing.T) {
	slot := Resource{MilliCPU: 2000, Memory: 4 << 30}
	require.Equal(t, 3, Slots(Resource{MilliCPU: 10000, Memory: 12 << 30}, slot))
	require.Equal(t, 2, Slots(Resource{MilliCPU: 4000, Memory: 12 << 30}, slot), "CPU is the limit here")
	require.Equal(t, 0, Slots(Resource{}, slot))
	require.Equal(t, 0, Slots(Resource{MilliCPU: 1999, Memory: 12 << 30}, slot))
	require.Equal(t, math.MaxInt32, Slots(Resource{}, Resource{}), "a slot that declares nothing is unbounded")
}

func TestLedgerReservedExcept(t *testing.T) {
	ledger := NewLedger()
	ledger.Hold("a", types.NamespacedName{Name: "a"}, Resource{MilliCPU: 1000, Memory: 1 << 30})
	ledger.Hold("b", types.NamespacedName{Name: "b"}, Resource{MilliCPU: 2000, Memory: 2 << 30})
	require.Equal(t, Resource{MilliCPU: 3000, Memory: 3 << 30}, ledger.ReservedExcept(nil))
	require.Equal(t, Resource{MilliCPU: 2000, Memory: 2 << 30}, ledger.ReservedExcept([]types.UID{"a"}),
		"a pool sets its own members aside")
	require.Equal(t, Resource{}, ledger.ReservedExcept([]types.UID{"a", "b"}))
}
