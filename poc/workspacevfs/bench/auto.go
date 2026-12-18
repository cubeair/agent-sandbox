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

package bench

import (
	"fmt"
	"math"
	"time"
)

// AutoMode is the choice the auto variant makes for one session.
type AutoMode string

// The two paths auto chooses between. A restores the snapshot before the trace
// starts; B serves the same trace on demand. A prewarm is not one of them: it
// is a separate experiment (VariantPrewarm) that never decides for auto.
const (
	AutoRestore  AutoMode = "A"
	AutoOnDemand AutoMode = "B"
)

// The bounds and the reaction speed of the auto chooser. They are constants,
// not flags: a caller can turn auto on or off, but cannot tune the decision
// into agreeing with a preferred answer.
const (
	// autoSmallSnapshot is small enough that a restore never pays. Restoring
	// reads every chunk and creates every file, while the trace reads a share
	// of them: client_golang needed 220-253 ms to restore 2.4 MiB against
	// 34 ms to read the same trace on demand.
	autoSmallSnapshot = 4 << 20

	// autoRestoreCeiling is the largest manifest auto may restore. Above it the
	// restore would have to read too much before the first trace operation, so
	// the answer is on demand even when the ratio is high.
	autoRestoreCeiling = 64 << 20
	autoHighRatio      = 0.6

	// autoShadowCeiling bounds the grey zone above autoRestoreCeiling. In that
	// band auto still chooses on demand, but records what the other rules would
	// have chosen, so a later run can price the rule without paying for it.
	autoShadowCeiling = 512 << 20

	// autoCacheCovered is the share of the snapshot already resident in the
	// persistent cache above which a restore cannot help: the reads are cache
	// hits either way.
	autoCacheCovered = 0.8

	// autoSmallTreeBytes and autoSmallTreeFiles describe a tree whose metadata
	// is cheap compared with the content, so a restore is bounded.
	autoSmallTreeBytes = 32 << 20
	autoSmallTreeFiles = 1200

	autoLowRatio = 0.35

	// autoDeadZone ignores a cost difference smaller than this share.
	autoDeadZone = 0.10

	// autoConfirmSessions is how many consecutive sessions must agree before a
	// cost-model switch. Hard rules do not wait.
	autoConfirmSessions = 2

	// autoMinResidence is how many sessions a switch stays in place before the
	// cost model may switch again.
	autoMinResidence = 3

	// autoRatioHalfLife is the EWMA half life, in sessions.
	autoRatioHalfLife = 2.0

	// autoMetadataCost is the per-file metadata cost in the B estimate. A read
	// of one file pulls its tree entry and chunks, which is why a large N
	// makes on-demand reads expensive even at a moderate read ratio.
	autoMetadataCost = 4 << 10

	// autoDensitySlope and autoDensityIntercept bound how many files a prewarm
	// may walk for a snapshot of a given size: N < 101*S(MiB) - 119. A tree
	// with too many files per byte costs more to walk than the reads it saves;
	// a 2.4 MiB tree with 207 files warmed for longer than on demand.
	autoDensitySlope     = 101.0
	autoDensityIntercept = 119.0

	// PrewarmTimeout is the hard limit on one bounded prewarm. A prewarm that
	// misses the deadline falls back to on-demand and never fails the session.
	PrewarmTimeout = 8 * time.Second
)

// autoRatioAlpha is the EWMA weight that gives the estimate a two-session half
// life.
var autoRatioAlpha = 1 - math.Pow(0.5, 1/autoRatioHalfLife)

// ManifestStats are the only facts the chooser sees about a snapshot. Paths,
// file names, repository names, and trace contents are deliberately absent:
// two snapshots with the same numbers must be indistinguishable to the
// decision.
type ManifestStats struct {
	Bytes int64 `json:"bytes"`
	Files int   `json:"files"`
	Dirs  int   `json:"dirs"`
}

// AutoInput describes the session that is about to start.
type AutoInput struct {
	Stats ManifestStats

	// SnapshotID and CacheID let the chooser notice a material change. A new
	// snapshot or a reconfigured cache invalidates the hysteresis counters.
	SnapshotID string
	CacheID    string
}

// AutoDecision is what the chooser picked and why. It records the inputs it
// used so a report can show the decision next to the manifest that produced
// it.
type AutoDecision struct {
	Mode         AutoMode      `json:"mode"`
	Reason       string        `json:"reason"`
	Target       AutoMode      `json:"target"`
	TargetReason string        `json:"targetReason"`
	Stats        ManifestStats `json:"stats"`
	Ratio        float64       `json:"ratio"`
	RatioKnown   bool          `json:"ratioKnown"`
	CacheShare   float64       `json:"cacheShare"`
	CacheKnown   bool          `json:"cacheKnown"`
	ShadowMode   AutoMode      `json:"shadowMode,omitempty"`
	ShadowReason string        `json:"shadowReason,omitempty"`
	Forced       bool          `json:"forced"`
	Streak       int           `json:"streak"`
	Residence    int           `json:"residence"`

	// ShortCircuit marks a decision made without the model, from the manifest
	// size and whether any session history exists.
	ShortCircuit bool `json:"shortCircuit,omitempty"`
}

// String renders one decision as a log line.
func (d AutoDecision) String() string {
	line := fmt.Sprintf("mode=%s reason=%q target=%s targetReason=%q bytes=%d files=%d dirs=%d ratio=%.3f known=%t cacheShare=%.3f cacheKnown=%t forced=%t streak=%d residence=%d",
		d.Mode, d.Reason, d.Target, d.TargetReason, d.Stats.Bytes, d.Stats.Files, d.Stats.Dirs,
		d.Ratio, d.RatioKnown, d.CacheShare, d.CacheKnown, d.Forced, d.Streak, d.Residence)
	if d.ShadowMode != "" {
		line += fmt.Sprintf(" shadow=%s shadowReason=%q", d.ShadowMode, d.ShadowReason)
	}
	return line
}

// AutoChooser is the per-workspace decision state. It survives across the
// sessions of one repetition; a new workspace starts a new chooser.
type AutoChooser struct {
	ratio      float64
	known      bool
	cache      float64
	cacheKnown bool
	mode       AutoMode
	streak     int
	residence  int
	stats      ManifestStats
	snapshotID string
	cacheID    string

	observedID    string
	observedBytes int64
	observed      bool
}

// NewAutoChooser returns a chooser with no history. Its first decision is on
// demand: an unknown read ratio is not evidence that restoring pays, and
// on-demand reads won every first session in the measurement.
func NewAutoChooser() *AutoChooser { return &AutoChooser{} }

// Ratio returns the current read-ratio estimate and whether one exists.
func (c *AutoChooser) Ratio() (float64, bool) { return c.ratio, c.known }

// HasHistory reports whether any session has fed the model. It is false before
// the first session, which is all the short-circuit needs to know.
func (c *AutoChooser) HasHistory() bool { return c.known || c.mode != "" || c.observed }

// Observe records one finished session. ratio is the share of the snapshot the
// session asked to read, which is a demand signal and not a cache hit rate.
func (c *AutoChooser) Observe(ratio float64) {
	ratio = clampRatio(ratio)
	if !c.known {
		c.ratio = ratio
		c.known = true
		return
	}
	c.ratio = autoRatioAlpha*ratio + (1-autoRatioAlpha)*c.ratio
}

// ObserveCache records how many bytes the cache held after a session. The next
// decision uses it to skip a restore when the cache already covers the
// snapshot.
func (c *AutoChooser) ObserveCache(cacheID string, bytes int64) {
	c.observedID = cacheID
	c.observedBytes = bytes
	c.observed = true
}

// Choose decides the path for the next session.
//
// Precedence:
//
//  1. A snapshot, cache, or twofold manifest change resets the hysteresis
//     counters and decides immediately. The read-ratio estimate is kept: it
//     describes demand, not the cache that served it.
//  2. A hard rule wins on the session that fires it. Hard rules are guardrails
//     and do not wait for confirmation.
//  3. Otherwise the cost model may switch only after two consecutive sessions
//     agree, only if the better path is at least 10% cheaper, and only after
//     the previous switch has been in place for three sessions.
func (c *AutoChooser) Choose(in AutoInput) AutoDecision {
	decision := AutoDecision{
		Stats:      in.Stats,
		Ratio:      c.ratio,
		RatioKnown: c.known,
	}
	cacheKnown := c.observed && c.observedID == in.CacheID && in.CacheID != "" && in.Stats.Bytes > 0
	cacheShare := 0.0
	if cacheKnown {
		cacheShare = clampRatio(float64(c.observedBytes) / float64(in.Stats.Bytes))
	}
	c.cache, c.cacheKnown = cacheShare, cacheKnown
	decision.CacheShare, decision.CacheKnown = cacheShare, cacheKnown
	forced := c.mode == "" ||
		in.SnapshotID != c.snapshotID ||
		in.CacheID != c.cacheID ||
		twofold(c.stats.Bytes, in.Stats.Bytes) ||
		twofold(int64(c.stats.Files), int64(in.Stats.Files))
	if forced {
		c.streak = 0
		c.residence = 0
	}
	c.stats = in.Stats
	c.snapshotID = in.SnapshotID
	c.cacheID = in.CacheID
	decision.Forced = forced

	choice := c.target(in.Stats, forced)
	target, targetReason, hard := choice.mode, choice.reason, choice.hard
	decision.Target = target
	decision.TargetReason = targetReason
	decision.ShadowMode = choice.shadowMode
	decision.ShadowReason = choice.shadowReason

	switch {
	case c.mode == "":
		c.adopt(target)
		decision.Mode = target
		decision.Reason = targetReason
	case target == c.mode:
		c.streak = 0
		c.residence++
		decision.Mode = c.mode
		decision.Reason = targetReason
	case forced || hard:
		c.adopt(target)
		decision.Mode = target
		decision.Reason = targetReason
	default:
		c.streak++
		if c.residence >= autoMinResidence && c.streak >= autoConfirmSessions {
			c.adopt(target)
			decision.Mode = target
			decision.Reason = targetReason
		} else {
			// Stay, but keep counting: a trend that continues past the
			// residence window still switches without starting over.
			c.residence++
			decision.Mode = c.mode
			decision.Reason = fmt.Sprintf("hold %s: %s (confirmed %d/%d sessions, residence %d/%d)",
				c.mode, targetReason, c.streak, autoConfirmSessions, c.residence, autoMinResidence)
		}
	}
	decision.Streak = c.streak
	decision.Residence = c.residence
	return decision
}

// adopt switches and starts the residence window.
func (c *AutoChooser) adopt(mode AutoMode) {
	c.mode = mode
	c.streak = 0
	c.residence = 1
}

// autoChoice is one rule evaluation. shadowMode records what the rules would
// have chosen in the grey zone above the restore ceiling; it is never acted on.
type autoChoice struct {
	mode         AutoMode
	reason       string
	hard         bool
	shadowMode   AutoMode
	shadowReason string
}

// target returns the path the hard rules and the cost model prefer, before any
// hysteresis. hard reports whether a rule, rather than the cost model, decided.
// A forced decision (a material change) also skips the dead zone, because the
// old comparison no longer describes this workspace.
//
// The size guardrails are evaluated first: a manifest above the restore ceiling
// is always served on demand. In the grey zone between the ceiling and the
// shadow ceiling the rules are still evaluated and recorded, but the action
// stays on demand.
func (c *AutoChooser) target(stats ManifestStats, ignoreDeadZone bool) autoChoice {
	choice := c.ruleTarget(stats, ignoreDeadZone)
	if stats.Bytes <= autoRestoreCeiling {
		return choice
	}
	capped := autoChoice{
		mode:   AutoOnDemand,
		reason: fmt.Sprintf("manifest %d bytes > %d", stats.Bytes, int64(autoRestoreCeiling)),
		hard:   true,
	}
	if stats.Bytes < autoShadowCeiling {
		capped.shadowMode, capped.shadowReason = choice.mode, choice.reason
	}
	return capped
}

// ruleTarget applies the rules that do not depend on the restore ceiling.
func (c *AutoChooser) ruleTarget(stats ManifestStats, ignoreDeadZone bool) autoChoice {
	switch {
	case stats.Bytes <= autoSmallSnapshot:
		return autoChoice{
			mode: AutoOnDemand,
			reason: fmt.Sprintf("manifest %d bytes <= %d: a restore costs more than on-demand reads",
				stats.Bytes, int64(autoSmallSnapshot)),
			hard: true,
		}
	case c.cacheKnown && c.cache >= autoCacheCovered:
		return autoChoice{
			mode:   AutoOnDemand,
			reason: fmt.Sprintf("cache share %.2f >= %.2f", c.cache, autoCacheCovered),
			hard:   true,
		}
	case stats.Bytes <= autoRestoreCeiling && c.known && c.ratio >= autoHighRatio:
		return autoChoice{
			mode: AutoRestore,
			reason: fmt.Sprintf("manifest %d bytes <= %d and read ratio %.2f >= %.2f",
				stats.Bytes, int64(autoRestoreCeiling), c.ratio, autoHighRatio),
			hard: true,
		}
	case !c.known:
		return autoChoice{mode: AutoOnDemand, reason: "read ratio unknown; start on demand", hard: true}
	case stats.Files <= autoSmallTreeFiles && stats.Bytes <= autoSmallTreeBytes:
		return autoChoice{
			mode: AutoRestore,
			reason: fmt.Sprintf("files %d <= %d and manifest %d bytes <= %d",
				stats.Files, autoSmallTreeFiles, stats.Bytes, int64(autoSmallTreeBytes)),
			hard: true,
		}
	case c.ratio <= autoLowRatio:
		return autoChoice{
			mode:   AutoOnDemand,
			reason: fmt.Sprintf("read ratio %.2f <= %.2f", c.ratio, autoLowRatio),
			hard:   true,
		}
	}
	costA, costB := autoCosts(stats, c.ratio)
	mode := AutoOnDemand
	if costA < costB {
		mode = AutoRestore
	}
	choice := autoChoice{
		mode:   mode,
		reason: fmt.Sprintf("cost model: restore %.0f vs on-demand %.0f", costA, costB),
	}
	if !ignoreDeadZone && c.mode != "" && mode != c.mode {
		current, better := costB, costA
		if c.mode == AutoRestore {
			current, better = costA, costB
		}
		if current > 0 && (current-better)/current < autoDeadZone {
			choice.mode = c.mode
			choice.reason = fmt.Sprintf("cost model within %.0f%% dead zone: restore %.0f vs on-demand %.0f",
				autoDeadZone*100, costA, costB)
		}
	}
	return choice
}

// autoCosts estimates one session's cost in bytes.
//
// Restoring pays for the whole snapshot and a little metadata. On demand pays
// for the share that is read plus one metadata lookup per file that share
// touches. Neither estimate looks at paths, so the choice is the same for two
// snapshots with the same stats.
func autoCosts(stats ManifestStats, ratio float64) (costA, costB float64) {
	bytes := float64(stats.Bytes)
	costA = bytes * (1 + 0.1*ratio)
	costB = ratio*bytes + float64(stats.Files)*ratio*autoMetadataCost
	return costA, costB
}

// shortCircuit decides the sessions that do not need the model at all: a
// manifest above the restore ceiling, a workspace with no session history, and
// a manifest small enough that a restore always loses. It reads only the
// manifest statistics and whether the chooser has history, never the trace, so
// the caller can skip loading the model and building a plan.
func shortCircuit(stats ManifestStats, chooser *AutoChooser) (AutoDecision, bool) {
	decision := AutoDecision{
		Mode:         AutoOnDemand,
		Target:       AutoOnDemand,
		Stats:        stats,
		ShortCircuit: true,
	}
	if chooser != nil {
		decision.Ratio, decision.RatioKnown = chooser.Ratio()
	}
	switch {
	case stats.Bytes > autoRestoreCeiling:
		decision.Reason = fmt.Sprintf("manifest %d bytes > %d: never restore", stats.Bytes, int64(autoRestoreCeiling))
	case chooser == nil || !chooser.HasHistory():
		decision.Reason = "no session history: start on demand"
	case stats.Bytes <= autoSmallSnapshot:
		decision.Reason = fmt.Sprintf("manifest %d bytes <= %d: a restore costs more than on-demand reads",
			stats.Bytes, int64(autoSmallSnapshot))
	default:
		return AutoDecision{}, false
	}
	decision.TargetReason = decision.Reason
	return decision, true
}

// prewarmFileLimit is the largest file count a prewarm may walk for a manifest
// of the given size. The line is N = 101*S(MiB) - 119.
func prewarmFileLimit(bytes int64) float64 {
	return autoDensitySlope*float64(bytes)/(1<<20) - autoDensityIntercept
}

// AllowPrewarm reports whether a bounded prewarm may run on this manifest. A
// tree with too many files per byte costs more to walk than the reads it saves,
// and the prewarm is refused rather than attempted and wasted. The second
// return value explains a refusal.
func AllowPrewarm(stats ManifestStats) (bool, string) {
	if stats.Bytes <= 0 {
		return false, "empty manifest"
	}
	limit := prewarmFileLimit(stats.Bytes)
	if float64(stats.Files) >= limit {
		return false, fmt.Sprintf("density %d files >= %.0f for %d bytes", stats.Files, limit, stats.Bytes)
	}
	return true, ""
}

// twofold reports whether b is at least twice a or at most half of it. A zero
// side carries no scale information, so it never triggers a reset.
func twofold(a, b int64) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	return b >= 2*a || b*2 <= a
}

// clampRatio keeps a measured share inside [0, 1].
func clampRatio(ratio float64) float64 {
	switch {
	case ratio < 0 || math.IsNaN(ratio):
		return 0
	case ratio > 1:
		return 1
	default:
		return ratio
	}
}
