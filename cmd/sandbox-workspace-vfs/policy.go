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

package main

import (
	"flag"
	"fmt"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
)

// policyFlags are the tuning flags of the access layer. The names match the
// implementation spec, so a reader can map a flag to a row of its table.
type policyFlags struct {
	adaptive     string
	policy       string
	cacheMax     int64
	decayHalf    float64
	hotSetCap    int64
	minScore     float64
	retention    bool
	retentionCap float64
	prefetch     string
	budgetBytes  int64
	concurrency  int
	keepJournals int
	coldstart    string
}

// register adds the policy flags to a flag set.
func (p *policyFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&p.adaptive, "adaptive", "off", "policy mode: off, dry-run, or auto")
	fs.StringVar(&p.policy, "policy", access.PolicyLRU, "cache replacement policy: lru (tinylfu is not implemented)")
	fs.Int64Var(&p.cacheMax, "cache-max-bytes", 0, "cache quota used to derive budgets (default: --cache-bytes)")
	fs.Float64Var(&p.decayHalf, "decay-half-life-sessions", access.DefaultDecayHalfLifeSessions, "hot score half-life in sessions")
	fs.Int64Var(&p.hotSetCap, "hot-set-cap", 0, "hot set byte cap (default: min(32 MiB, cache/4))")
	fs.Float64Var(&p.minScore, "min-score", access.DefaultMinScore, "lowest score that enters a plan")
	fs.BoolVar(&p.retention, "retention", true, "send retention hints for the hot set in auto mode")
	fs.Float64Var(&p.retentionCap, "retention-ratio", access.DefaultRetentionRatio, "share of the L2 quota the retention mask may pin")
	fs.StringVar(&p.prefetch, "prefetch", access.PrefetchOff, "prefetch strategy: off, hybrid, or sequence")
	fs.Int64Var(&p.budgetBytes, "prefetch-budget-bytes", 0, "prefetch budget (default: max(256 KiB, cache/8), capped at cache/4)")
	fs.IntVar(&p.concurrency, "prefetch-concurrency", 2, "prefetch workers")
	fs.IntVar(&p.keepJournals, "keep-journals", access.DefaultKeepJournals, "folded journals kept for debugging")
	fs.StringVar(&p.coldstart, "coldstart", string(access.ColdstartShadow), "cold-start heuristic: off, shadow, or on")
}

// config validates the flags and builds a policy configuration. cacheBytes is
// the cache quota the caller already knows; an explicit --cache-max-bytes wins.
func (p *policyFlags) config(mode access.Mode, cacheBytes int64) (access.Config, error) {
	cfg := access.Config{
		Mode:                  mode,
		Policy:                p.policy,
		CacheMaxBytes:         p.cacheMax,
		DecayHalfLifeSessions: p.decayHalf,
		HotSetCapBytes:        p.hotSetCap,
		MinScore:              p.minScore,
		Retention:             p.retention,
		RetentionCapRatio:     p.retentionCap,
		Prefetch:              p.prefetch,
		BudgetBytes:           p.budgetBytes,
		Concurrency:           p.concurrency,
		KeepJournals:          p.keepJournals,
		Coldstart:             access.ColdstartMode(p.coldstart),
	}
	if cfg.CacheMaxBytes <= 0 {
		cfg.CacheMaxBytes = cacheBytes
	}
	// The retention mask pins entries inside the persistent cache, so its budget
	// is derived from that cache's quota, not from the hot-set byte cap.
	cfg.L2Bytes = cacheBytes
	switch cfg.Policy {
	case access.PolicyLRU:
	case access.PolicyTinyLFU:
		return cfg, fmt.Errorf("--policy=tinylfu is not implemented")
	default:
		return cfg, fmt.Errorf("unknown --policy %q", cfg.Policy)
	}
	switch cfg.Prefetch {
	case access.PrefetchOff, access.PrefetchHybrid, access.PrefetchSequence:
	default:
		return cfg, fmt.Errorf("unknown --prefetch %q", cfg.Prefetch)
	}
	switch cfg.Coldstart {
	case access.ColdstartOff, access.ColdstartShadow, access.ColdstartOn:
	default:
		return cfg, fmt.Errorf("unknown --coldstart %q", cfg.Coldstart)
	}
	return cfg, nil
}
