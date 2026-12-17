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
	"maps"
	"math"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// Policy selects which waiting Sandboxes may be admitted in one batch.
//
// These policies are used by the controller through Ledger.AdmitWithPolicy.
// The controller defaults to PolicyFairShare and keeps PolicyStrictFIFO as a
// selectable fallback; the experiments behind the choice are described in
// work/sandbox-optimize/decisions/scheduling-admission-design.md.
type Policy string

const (
	// PolicyStrictFIFO is the existing prefix-FIFO behavior: a waiter that does
	// not fit blocks every later waiter.
	PolicyStrictFIFO Policy = "strict-fifo"
	// PolicyBestEffort admits any waiting Sandbox that fits, allowing smaller
	// later requests to backfill around a larger head.
	PolicyBestEffort Policy = "best-effort"
	// PolicyAgingReservation is best-effort until the oldest waiter reaches the
	// aging threshold; once aged, it blocks backfill until that waiter fits.
	PolicyAgingReservation Policy = "aging-reservation"
	// PolicyFairShare prefers owners with the lowest dominant share of the
	// declared budget.
	PolicyFairShare Policy = "fair-share"
)

// PolicyOptions tunes the admission policies.
type PolicyOptions struct {
	// AgingThreshold is how long the oldest waiter may age before backfill is
	// frozen for it. Zero uses a 3s default for experiments.
	AgingThreshold time.Duration
	// PoolGuard prevents waiting pool members from being admitted while user
	// Sandboxes are also waiting.
	PoolGuard bool
}

// Candidate is a Sandbox waiting for capacity in a batch admission attempt.
type Candidate struct {
	UID  types.UID
	Key  types.NamespacedName
	Cost Resource
	// Created is the Sandbox creation timestamp. Queue order is (Created, Key).
	Created time.Time
	// WaitSince records when the Sandbox started waiting. It defaults to
	// Created when zero.
	WaitSince time.Time
	// Owner groups candidates for fair-share admission. It defaults to the
	// Sandbox namespace when empty.
	Owner string
	// Pool marks a WarmPool member, which user demand takes precedence over.
	Pool bool
}

func (c Candidate) owner() string {
	if c.Owner != "" {
		return c.Owner
	}
	return c.Key.Namespace
}

func (c Candidate) waitSince() time.Time {
	if !c.WaitSince.IsZero() {
		return c.WaitSince
	}
	return c.Created
}

func sortCandidates(waiting []Candidate) []Candidate {
	ordered := slices.Clone(waiting)
	slices.SortFunc(ordered, func(a, b Candidate) int {
		return compareQueue(a.Created, a.Key, b.Created, b.Key)
	})
	return ordered
}

func candidateFits(used, cost, budget Resource) bool {
	return used.Add(cost).LessOrEqual(budget)
}

// BatchRequest is one atomic admission attempt over a set of waiting Sandboxes.
type BatchRequest struct {
	Waiting []Candidate
	// Committed is capacity used outside the ledger (non-Sandbox Pods).
	Committed Resource
	// Budget is the total capacity Sandboxes may declare.
	Budget Resource
	// OwnerUsage is the current allocation attributed to each owner for
	// fair-share decisions. The ledger's own reservations are included through
	// Used; callers may supply per-owner attribution here.
	OwnerUsage map[string]Resource
	// Now is the clock used for aging. Zero uses time.Now().
	Now time.Time
}

// BatchResult reports one atomic batch admission attempt.
type BatchResult struct {
	Admitted   []Candidate
	UsedBefore Resource
	UsedAfter  Resource
	Budget     Resource
}

// AdmitBatch selects and reserves waiting Sandboxes atomically according to
// policy. The ledger's budget invariant is preserved: UsedAfter never exceeds
// Budget when the ledger was within budget before the call.
func (l *Ledger) AdmitBatch(req BatchRequest, policy Policy, opts PolicyOptions) BatchResult {
	l.mu.Lock()
	defer l.mu.Unlock()

	usedBefore := l.totalLocked().Add(req.Committed)
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	waiting := make([]Candidate, 0, len(req.Waiting))
	seen := make(map[types.UID]struct{}, len(req.Waiting))
	for _, candidate := range req.Waiting {
		if _, held := l.held[candidate.UID]; held {
			continue
		}
		if _, duplicate := seen[candidate.UID]; duplicate {
			continue
		}
		seen[candidate.UID] = struct{}{}
		waiting = append(waiting, candidate)
	}
	selected := selectAdmissions(waiting, usedBefore, req.Budget, req.OwnerUsage, policy, opts, now)
	for _, candidate := range selected {
		l.held[candidate.UID] = entry{key: candidate.Key, cost: candidate.Cost}
	}
	return BatchResult{
		Admitted:   selected,
		UsedBefore: usedBefore,
		UsedAfter:  l.totalLocked().Add(req.Committed),
		Budget:     req.Budget,
	}
}

func selectAdmissions(waiting []Candidate, usedBefore, budget Resource, ownerUsage map[string]Resource, policy Policy, opts PolicyOptions, now time.Time) []Candidate {
	eligible := waiting
	if opts.PoolGuard && hasFittingNonPool(waiting, budget) {
		eligible = make([]Candidate, 0, len(waiting))
		for _, candidate := range waiting {
			if !candidate.Pool {
				eligible = append(eligible, candidate)
			}
		}
	}
	switch policy {
	case PolicyBestEffort:
		return selectBestEffort(eligible, usedBefore, budget)
	case PolicyAgingReservation:
		return selectAgingReservation(eligible, usedBefore, budget, opts.AgingThreshold, now)
	case PolicyFairShare:
		return selectFairShare(eligible, usedBefore, budget, ownerUsage)
	case PolicyStrictFIFO, "":
		return selectStrictFIFO(eligible, usedBefore, budget)
	default:
		return selectStrictFIFO(eligible, usedBefore, budget)
	}
}

// hasFittingNonPool reports whether any waiting user Sandbox could ever fit the
// budget. A user request larger than the whole budget can never be admitted, so
// it must not block pool refill forever through PoolGuard.
func hasFittingNonPool(waiting []Candidate, budget Resource) bool {
	for _, candidate := range waiting {
		if !candidate.Pool && candidate.Cost.LessOrEqual(budget) {
			return true
		}
	}
	return false
}

func selectStrictFIFO(waiting []Candidate, used Resource, budget Resource) []Candidate {
	ordered := sortCandidates(waiting)
	selected := make([]Candidate, 0, len(ordered))
	for _, candidate := range ordered {
		if !candidateFits(used, candidate.Cost, budget) {
			break
		}
		selected = append(selected, candidate)
		used = used.Add(candidate.Cost)
	}
	return selected
}

func selectBestEffort(waiting []Candidate, used Resource, budget Resource) []Candidate {
	ordered := sortCandidates(waiting)
	selected := make([]Candidate, 0, len(ordered))
	for _, candidate := range ordered {
		if !candidateFits(used, candidate.Cost, budget) {
			continue
		}
		selected = append(selected, candidate)
		used = used.Add(candidate.Cost)
	}
	return selected
}

func selectAgingReservation(waiting []Candidate, used Resource, budget Resource, threshold time.Duration, now time.Time) []Candidate {
	if threshold <= 0 {
		threshold = 3 * time.Second
	}
	ordered := sortCandidates(waiting)
	selected := make([]Candidate, 0, len(ordered))
	for _, candidate := range ordered {
		age := max(now.Sub(candidate.waitSince()), time.Duration(0))
		if age >= threshold {
			if !candidateFits(used, candidate.Cost, budget) {
				break
			}
			selected = append(selected, candidate)
			used = used.Add(candidate.Cost)
			continue
		}
		if candidateFits(used, candidate.Cost, budget) {
			selected = append(selected, candidate)
			used = used.Add(candidate.Cost)
		}
	}
	return selected
}

func dominantShare(used, budget Resource) float64 {
	score := 0.0
	if budget.MilliCPU > 0 {
		score = math.Max(score, float64(used.MilliCPU)/float64(budget.MilliCPU))
	}
	if budget.Memory > 0 {
		score = math.Max(score, float64(used.Memory)/float64(budget.Memory))
	}
	return score
}

func selectFairShare(waiting []Candidate, used Resource, budget Resource, ownerUsage map[string]Resource) []Candidate {
	ordered := sortCandidates(waiting)
	usage := make(map[string]Resource, len(ownerUsage))
	maps.Copy(usage, ownerUsage)
	selected := make([]Candidate, 0, len(ordered))
	taken := make(map[types.UID]struct{}, len(ordered))
	for {
		var chosen *Candidate
		bestScore := math.Inf(1)
		for i := range ordered {
			candidate := &ordered[i]
			if _, done := taken[candidate.UID]; done {
				continue
			}
			if !candidateFits(used, candidate.Cost, budget) {
				continue
			}
			score := dominantShare(usage[candidate.owner()], budget)
			// ordered is in queue order, so keeping the first candidate on equal
			// share preserves queue order instead of letting owner names preempt
			// earlier waiters.
			if score < bestScore {
				bestScore = score
				chosen = candidate
			}
		}
		if chosen == nil {
			break
		}
		taken[chosen.UID] = struct{}{}
		selected = append(selected, *chosen)
		used = used.Add(chosen.Cost)
		owner := chosen.owner()
		usage[owner] = usage[owner].Add(chosen.Cost)
	}
	return selected
}
