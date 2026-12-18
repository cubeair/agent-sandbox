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
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

func candidate(name string, cpu int64, mem int64, created time.Time) Candidate {
	return Candidate{
		UID:     types.UID(name),
		Key:     types.NamespacedName{Namespace: "default", Name: name},
		Cost:    Resource{MilliCPU: cpu, Memory: mem},
		Created: created,
	}
}

func admittedNames(result BatchResult) []string {
	names := make([]string, 0, len(result.Admitted))
	for _, candidate := range result.Admitted {
		names = append(names, candidate.Key.Name)
	}
	return names
}

func TestBatchPolicyStrictFIFOBlocksBehindNonFittingHead(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	ledger := NewLedger()
	budget := Resource{MilliCPU: 5000, Memory: 5 << 30}
	big := candidate("a-big", 6000, 6<<30, now)
	small := candidate("z-small", 1000, 1<<30, now.Add(time.Second))

	result := ledger.AdmitBatch(BatchRequest{Waiting: []Candidate{small, big}, Budget: budget, Now: now.Add(time.Second)}, PolicyStrictFIFO, PolicyOptions{})
	require.Empty(t, admittedNames(result))
	require.True(t, result.UsedAfter.IsZero())
}

func TestBatchPolicyBestEffortBackfillsAroundNonFittingHead(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	ledger := NewLedger()
	budget := Resource{MilliCPU: 5000, Memory: 5 << 30}
	big := candidate("a-big", 6000, 6<<30, now)
	small := candidate("z-small", 1000, 1<<30, now.Add(time.Second))

	result := ledger.AdmitBatch(BatchRequest{Waiting: []Candidate{small, big}, Budget: budget, Now: now.Add(time.Second)}, PolicyBestEffort, PolicyOptions{})
	require.Equal(t, []string{"z-small"}, admittedNames(result))
	require.Equal(t, Resource{MilliCPU: 1000, Memory: 1 << 30}, result.UsedAfter)
	require.True(t, ledger.Held("z-small"))
	require.False(t, ledger.Held("a-big"))
}

func TestBatchPolicyAgingReservationFreezesBackfillForAgedHead(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	budget := Resource{MilliCPU: 8000, Memory: 8 << 30}
	existing := Resource{MilliCPU: 4000, Memory: 4 << 30}

	newBatch := func(bigWaitSince time.Time) BatchRequest {
		big := candidate("a-big", 6000, 6<<30, now.Add(-10*time.Second))
		big.WaitSince = bigWaitSince
		small := candidate("z-small", 1000, 1<<30, now.Add(-time.Second))
		return BatchRequest{Waiting: []Candidate{small, big}, Budget: budget, Now: now}
	}

	// The head is older than the threshold and cannot fit: do not backfill.
	ledger := NewLedger()
	ledger.Hold("existing", types.NamespacedName{Namespace: "default", Name: "existing"}, existing)
	req := newBatch(now.Add(-10 * time.Second))
	result := ledger.AdmitBatch(req, PolicyAgingReservation, PolicyOptions{AgingThreshold: 3 * time.Second})
	require.Empty(t, admittedNames(result))

	// WaitSince overrides Created when it is set: the head is young, so backfill runs.
	ledger = NewLedger()
	ledger.Hold("existing", types.NamespacedName{Namespace: "default", Name: "existing"}, existing)
	req = newBatch(now.Add(-time.Second))
	result = ledger.AdmitBatch(req, PolicyAgingReservation, PolicyOptions{AgingThreshold: 3 * time.Second})
	require.Equal(t, []string{"z-small"}, admittedNames(result))

	// Raising the threshold past the head's age also allows backfill.
	ledger = NewLedger()
	ledger.Hold("existing", types.NamespacedName{Namespace: "default", Name: "existing"}, existing)
	req = newBatch(now.Add(-10 * time.Second))
	result = ledger.AdmitBatch(req, PolicyAgingReservation, PolicyOptions{AgingThreshold: 30 * time.Second})
	require.Equal(t, []string{"z-small"}, admittedNames(result))
}

func TestBatchPolicyFairShareBalancesOwners(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	owned := func(name, owner string) Candidate {
		c := candidate(name, 2000, 2<<30, now)
		c.Owner = owner
		return c
	}
	waiting := []Candidate{
		owned("a-1", "tenant-a"),
		owned("a-2", "tenant-a"),
		owned("b-1", "tenant-b"),
		owned("c-1", "tenant-c"),
	}
	budget := Resource{MilliCPU: 4000, Memory: 4 << 30}

	best := NewLedger().AdmitBatch(BatchRequest{Waiting: waiting, Budget: budget, Now: now}, PolicyBestEffort, PolicyOptions{})
	require.Equal(t, []string{"a-1", "a-2"}, admittedNames(best), "best-effort FIFO lets tenant-a take both slots")

	fair := NewLedger().AdmitBatch(BatchRequest{Waiting: waiting, Budget: budget, Now: now}, PolicyFairShare, PolicyOptions{})
	require.Equal(t, []string{"a-1", "b-1"}, admittedNames(fair),
		"fair-share must give the second slot to another active owner instead of tenant-a")
}

func TestBatchPolicyFairShareTieKeepsQueueOrder(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	older := candidate("z-old", 2000, 2<<30, now)
	older.Owner = "z-tenant"
	newer := candidate("a-new", 2000, 2<<30, now.Add(time.Second))
	newer.Owner = "a-tenant"
	budget := Resource{MilliCPU: 2000, Memory: 2 << 30}

	result := NewLedger().AdmitBatch(BatchRequest{
		Waiting: []Candidate{newer, older},
		Budget:  budget,
		Now:     now.Add(time.Second),
	}, PolicyFairShare, PolicyOptions{})
	require.Equal(t, []string{"z-old"}, admittedNames(result),
		"equal dominant share must keep queue order instead of owner name order")
}

func TestBatchPolicyPoolGuardIgnoresImpossibleUser(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	budget := Resource{MilliCPU: 2000, Memory: 2 << 30}
	pool := candidate("aa-pool", 2000, 2<<30, now)
	pool.Pool = true
	impossible := candidate("zz-user", 4000, 4<<30, now)

	result := NewLedger().AdmitBatch(BatchRequest{
		Waiting: []Candidate{pool, impossible},
		Budget:  budget,
		Now:     now,
	}, PolicyBestEffort, PolicyOptions{PoolGuard: true})
	require.Equal(t, []string{"aa-pool"}, admittedNames(result),
		"a user request larger than the whole budget must not block pool admission forever")
}

func TestBatchPolicyOwnerUsageCountsExistingAllocation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	owned := func(name, owner string) Candidate {
		c := candidate(name, 2000, 2<<30, now)
		c.Owner = owner
		return c
	}
	waiting := []Candidate{owned("a-1", "tenant-a"), owned("b-1", "tenant-b")}
	budget := Resource{MilliCPU: 2000, Memory: 2 << 30}
	result := NewLedger().AdmitBatch(BatchRequest{
		Waiting:    waiting,
		Budget:     budget,
		Now:        now,
		OwnerUsage: map[string]Resource{"tenant-a": {MilliCPU: 2000, Memory: 2 << 30}},
	}, PolicyFairShare, PolicyOptions{})
	require.Equal(t, []string{"b-1"}, admittedNames(result),
		"tenant-b has the lower current share and gets the only free slot")
}

func TestBatchPolicyPoolGuardLetsUserDemandGoFirst(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	budget := Resource{MilliCPU: 2000, Memory: 2 << 30}
	pool := candidate("aa-pool", 2000, 2<<30, now)
	pool.Pool = true
	user := candidate("zz-user", 2000, 2<<30, now)
	waiting := []Candidate{pool, user}

	naive := NewLedger().AdmitBatch(BatchRequest{Waiting: waiting, Budget: budget, Now: now}, PolicyBestEffort, PolicyOptions{})
	require.Equal(t, []string{"aa-pool"}, admittedNames(naive))

	guarded := NewLedger().AdmitBatch(BatchRequest{Waiting: waiting, Budget: budget, Now: now}, PolicyBestEffort, PolicyOptions{PoolGuard: true})
	require.Equal(t, []string{"zz-user"}, admittedNames(guarded))
}

func TestLedgerAdmitWithPolicyBestEffortBackfillsSelf(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	budget := Resource{MilliCPU: 5000, Memory: 5 << 30}
	big := Peer{UID: "big", Key: types.NamespacedName{Namespace: "default", Name: "a-big"}, Created: now, Cost: Resource{MilliCPU: 6000, Memory: 6 << 30}}
	req := Request{
		UID:     "small",
		Key:     types.NamespacedName{Namespace: "default", Name: "z-small"},
		Created: now.Add(time.Second),
		Cost:    Resource{MilliCPU: 1000, Memory: 1 << 30},
		Waiting: []Peer{big},
		Budget:  budget,
		Now:     now,
	}
	require.False(t, NewLedger().AdmitWithPolicy(req, PolicyStrictFIFO, PolicyOptions{}).Admitted)
	ledger := NewLedger()
	decision := ledger.AdmitWithPolicy(req, PolicyBestEffort, PolicyOptions{})
	require.True(t, decision.Admitted)
	require.True(t, ledger.Held("small"))
}

func TestLedgerAdmitWithPolicyPoolGuardYieldsToUser(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	budget := Resource{MilliCPU: 2000, Memory: 2 << 30}
	user := Peer{UID: "user", Key: types.NamespacedName{Namespace: "default", Name: "zz-user"}, Created: now, Cost: budget}
	req := Request{
		UID:     "pool",
		Key:     types.NamespacedName{Namespace: "default", Name: "aa-pool"},
		Created: now,
		Cost:    budget,
		Waiting: []Peer{user},
		Budget:  budget,
		Pool:    true,
		Now:     now,
	}
	require.False(t, NewLedger().AdmitWithPolicy(req, PolicyBestEffort, PolicyOptions{PoolGuard: true}).Admitted)
	require.True(t, NewLedger().AdmitWithPolicy(req, PolicyBestEffort, PolicyOptions{}).Admitted)
}

func TestLedgerAdmitBatchPreservesReservationInvariants(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	budget := Resource{MilliCPU: 10_000, Memory: 10 << 30}
	cost := Resource{MilliCPU: 3000, Memory: 3 << 30}
	waiting := []Candidate{
		candidate("a", 3000, 3<<30, now),
		candidate("b", 3000, 3<<30, now),
		candidate("c", 3000, 3<<30, now),
		candidate("d", 3000, 3<<30, now),
	}
	ledger := NewLedger()
	committed := Resource{MilliCPU: 500, Memory: 512 << 20}
	req := BatchRequest{Waiting: waiting, Committed: committed, Budget: budget, Now: now}

	first := ledger.AdmitBatch(req, PolicyBestEffort, PolicyOptions{})
	require.Equal(t, []string{"a", "b", "c"}, admittedNames(first))
	require.True(t, first.UsedAfter.LessOrEqual(budget))
	require.Equal(t, Resource{MilliCPU: 9500, Memory: 9<<30 + 512<<20}, first.UsedAfter)

	// Repeating the same batch is idempotent: already-held UIDs are filtered.
	again := ledger.AdmitBatch(req, PolicyBestEffort, PolicyOptions{})
	require.Empty(t, admittedNames(again))
	require.Equal(t, first.UsedAfter, again.UsedAfter)

	// Releasing one reservation lets one unheld waiter in, still within budget.
	ledger.Release("b")
	req.Waiting = []Candidate{waiting[3]} // "b" is no longer waiting for admission
	next := ledger.AdmitBatch(req, PolicyBestEffort, PolicyOptions{})
	require.Equal(t, []string{"d"}, admittedNames(next))
	require.True(t, next.UsedAfter.LessOrEqual(budget))
	require.Equal(t, cost.MilliCPU*3+committed.MilliCPU, ledger.Total().MilliCPU+committed.MilliCPU)
}
