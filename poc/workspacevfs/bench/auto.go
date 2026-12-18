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

// The two paths auto chooses between. A warms the snapshot into the cache
// before the trace starts; B serves the same trace on demand.
const (
	AutoWarm     AutoMode = "A"
	AutoOnDemand AutoMode = "B"
)

// The bounds and the reaction speed of the auto chooser. They are constants,
// not flags: a caller can turn auto on or off, but cannot tune the decision
// into agreeing with a preferred answer.
const (
	// autoSmallSnapshot is small enough to warm unconditionally.
	autoSmallSnapshot = 4 << 20

	// autoMediumSnapshot with a high read ratio is still worth warming.
	autoMediumSnapshot = 64 << 20
	autoHighRatio      = 0.6

	// autoSmallTreeBytes and autoSmallTreeFiles describe a tree whose metadata
	// is cheap compared with the content, so warming is bounded.
	autoSmallTreeBytes = 32 << 20
	autoSmallTreeFiles = 1200

	// autoLargeSnapshot is too large to warm before serving a read.
	autoLargeSnapshot = 512 << 20
	autoLowRatio      = 0.35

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

	// AutoWarmTimeout is the hard limit on warming a small snapshot. A warm
	// that misses the deadline falls back to on-demand and never fails the
	// session.
	AutoWarmTimeout = 8 * time.Second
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
	// snapshot or a reconfigured cache invalidates the learned ratio and the
	// hysteresis counters.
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
	Forced       bool          `json:"forced"`
	Streak       int           `json:"streak"`
	Residence    int           `json:"residence"`
}

// String renders one decision as a log line.
func (d AutoDecision) String() string {
	return fmt.Sprintf("mode=%s reason=%q target=%s targetReason=%q bytes=%d files=%d dirs=%d ratio=%.3f known=%t forced=%t streak=%d residence=%d",
		d.Mode, d.Reason, d.Target, d.TargetReason, d.Stats.Bytes, d.Stats.Files, d.Stats.Dirs,
		d.Ratio, d.RatioKnown, d.Forced, d.Streak, d.Residence)
}

// AutoChooser is the per-workspace decision state. It survives across the
// sessions of one repetition; a new workspace starts a new chooser.
type AutoChooser struct {
	ratio      float64
	known      bool
	mode       AutoMode
	streak     int
	residence  int
	stats      ManifestStats
	snapshotID string
	cacheID    string
}

// NewAutoChooser returns a chooser with no history. Its first decision is A,
// because an unknown read ratio is a hard rule and not a coin flip.
func NewAutoChooser() *AutoChooser { return &AutoChooser{} }

// Ratio returns the current read-ratio estimate and whether one exists.
func (c *AutoChooser) Ratio() (float64, bool) { return c.ratio, c.known }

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

	target, targetReason, hard := c.target(in.Stats, forced)
	decision.Target = target
	decision.TargetReason = targetReason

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

// target returns the path the hard rules and the cost model prefer, before any
// hysteresis. hard reports whether a rule, rather than the cost model, decided.
// A forced decision (a material change) also skips the dead zone, because the
// old comparison no longer describes this workspace.
//
// The two size guardrails are evaluated first. A huge snapshot is never warmed
// just because its read ratio is still unknown, and a tiny one is never left on
// demand for the same reason. The remaining rules follow the documented order.
func (c *AutoChooser) target(stats ManifestStats, ignoreDeadZone bool) (AutoMode, string, bool) {
	switch {
	case stats.Bytes <= autoSmallSnapshot:
		return AutoWarm, fmt.Sprintf("manifest %d bytes <= %d", stats.Bytes, int64(autoSmallSnapshot)), true
	case stats.Bytes >= autoLargeSnapshot:
		return AutoOnDemand, fmt.Sprintf("manifest %d bytes >= %d", stats.Bytes, int64(autoLargeSnapshot)), true
	case stats.Bytes <= autoMediumSnapshot && c.known && c.ratio >= autoHighRatio:
		return AutoWarm, fmt.Sprintf("manifest %d bytes <= %d and read ratio %.2f >= %.2f",
			stats.Bytes, int64(autoMediumSnapshot), c.ratio, autoHighRatio), true
	case !c.known:
		return AutoWarm, "read ratio unknown", true
	case stats.Files <= autoSmallTreeFiles && stats.Bytes <= autoSmallTreeBytes:
		return AutoWarm, fmt.Sprintf("files %d <= %d and manifest %d bytes <= %d",
			stats.Files, autoSmallTreeFiles, stats.Bytes, int64(autoSmallTreeBytes)), true
	case c.ratio <= autoLowRatio:
		return AutoOnDemand, fmt.Sprintf("read ratio %.2f <= %.2f", c.ratio, autoLowRatio), true
	}
	costA, costB := autoCosts(stats, c.ratio)
	mode := AutoOnDemand
	if costA < costB {
		mode = AutoWarm
	}
	reason := fmt.Sprintf("cost model: warm %.0f vs on-demand %.0f", costA, costB)
	if !ignoreDeadZone && c.mode != "" && mode != c.mode {
		current, better := costB, costA
		if c.mode == AutoWarm {
			current, better = costA, costB
		}
		if current > 0 && (current-better)/current < autoDeadZone {
			return c.mode, fmt.Sprintf("cost model within %.0f%% dead zone: warm %.0f vs on-demand %.0f",
				autoDeadZone*100, costA, costB), false
		}
	}
	return mode, reason, false
}

// autoCosts estimates one session's cost in bytes.
//
// Warming pays for the whole snapshot once and a little metadata. On demand
// pays for the share that is read plus one metadata lookup per file that share
// touches. Neither estimate looks at paths, so the choice is the same for two
// snapshots with the same stats.
func autoCosts(stats ManifestStats, ratio float64) (costA, costB float64) {
	bytes := float64(stats.Bytes)
	costA = bytes * (1 + 0.1*ratio)
	costB = ratio*bytes + float64(stats.Files)*ratio*autoMetadataCost
	return costA, costB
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
