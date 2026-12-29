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

package termination

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const templateKey = "default/template"

func killed(learner *Learner, key string) {
	learner.Observe(key, Sample{Clean: false}, false)
}

func clean(learner *Learner, elapsed time.Duration) {
	learner.Observe(templateKey, Sample{Clean: true, Elapsed: elapsed}, false)
}

// TestLearnerStartsAtTheCeiling: a restarted or unknown template behaves like an
// unmodified controller, so nothing is shortened on a guess.
func TestLearnerStartsAtTheCeiling(t *testing.T) {
	learner := NewLearner(Options{})

	decision := learner.Next(templateKey)
	require.Equal(t, 30*time.Second, decision.Grace)
	require.False(t, decision.Probe)
}

// TestLearnerHalvesAfterConsecutiveTruncations walks the convergence the design
// expects for a container that ignores SIGTERM: 30s, 15s, 8s, 4s, 2s, 1s.
func TestLearnerHalvesAfterConsecutiveTruncations(t *testing.T) {
	learner := NewLearner(Options{})

	want := []time.Duration{
		30 * time.Second,
		15 * time.Second,
		8 * time.Second,
		4 * time.Second,
		2 * time.Second,
		1 * time.Second,
		1 * time.Second,
	}
	for i, wantGrace := range want {
		require.Equal(t, wantGrace, learner.Next(templateKey).Grace, "deletion %d", i)
		for range 3 {
			killed(learner, templateKey)
		}
	}
}

// TestLearnerKeepsTheDecisionUntilAStreakCompletes: one truncation is not
// evidence, so a single slow delete cannot move the window.
func TestLearnerKeepsTheDecisionUntilAStreakCompletes(t *testing.T) {
	learner := NewLearner(Options{})

	killed(learner, templateKey)
	killed(learner, templateKey)
	require.Equal(t, 30*time.Second, learner.Next(templateKey).Grace)

	// A clean exit in between breaks the streak.
	killed(learner, templateKey)
	clean(learner, 2*time.Second)
	for range 2 {
		killed(learner, templateKey)
	}
	require.Equal(t, 3*time.Second, learner.Next(templateKey).Grace,
		"the clean exit must win over the truncations around it")
}

// TestLearnerGrowsToTheSlowestCleanExit is the side that keeps the learner from
// killing a container that has started to flush: 1.5x the slowest clean exit in
// the window, not an average.
func TestLearnerGrowsToTheSlowestCleanExit(t *testing.T) {
	learner := NewLearner(Options{})
	// Get to the floor first, the state a busy template converges to.
	for range 6 * 3 {
		killed(learner, templateKey)
	}
	require.Equal(t, time.Second, learner.Next(templateKey).Grace)

	clean(learner, 6*time.Second)
	require.Equal(t, 9*time.Second, learner.Next(templateKey).Grace)

	clean(learner, 2*time.Second)
	require.Equal(t, 9*time.Second, learner.Next(templateKey).Grace,
		"the slowest exit in the window still decides")

	clean(learner, 400*time.Millisecond)
	for range DefaultWindow - 1 {
		clean(learner, 400*time.Millisecond)
	}
	require.Equal(t, time.Second, learner.Next(templateKey).Grace,
		"old slow exits leave the window, so the decision may shorten again")
}

// TestLearnerProbesTheCeilingAtTheFloor is the only way the learner can discover
// a container that needs more time than the floor gives it.
func TestLearnerProbesTheCeilingAtTheFloor(t *testing.T) {
	learner := NewLearner(Options{ProbePeriod: 4})
	// Five truncations in a row per step: 30s, 15s, 8s, 4s, 2s, 1s.
	for range 5 * 3 {
		killed(learner, templateKey)
	}
	require.Equal(t, time.Second, learner.Next(templateKey).Grace)

	for range 4 {
		killed(learner, templateKey)
	}

	probe := learner.Next(templateKey)
	require.True(t, probe.Probe)
	require.Equal(t, 30*time.Second, probe.Grace)

	// A truncated probe confirms the floor; the next one is a full period away.
	learner.Observe(templateKey, Sample{Clean: false}, true)
	require.Equal(t, time.Second, learner.Next(templateKey).Grace)
	for range 4 - 1 {
		killed(learner, templateKey)
	}
	require.False(t, learner.Next(templateKey).Probe)
	killed(learner, templateKey)
	require.True(t, learner.Next(templateKey).Probe)
}

// TestLearnerProbePromotesASlowTemplate: a probe that ends cleanly shows the
// containers do flush, and the learner keeps the time they used.
func TestLearnerProbePromotesASlowTemplate(t *testing.T) {
	learner := NewLearner(Options{ProbePeriod: 2})
	for range 6 * 3 {
		killed(learner, templateKey)
	}
	for range 2 {
		killed(learner, templateKey)
	}

	probe := learner.Next(templateKey)
	require.True(t, probe.Probe)

	learner.Observe(templateKey, Sample{Clean: true, Elapsed: 20 * time.Second}, true)
	require.Equal(t, 30*time.Second, learner.Next(templateKey).Grace)
}

// TestLearnerKeepsTemplatesIndependent: a busy template must not shorten the
// grace period of another one.
func TestLearnerKeepsTemplatesIndependent(t *testing.T) {
	learner := NewLearner(Options{})
	for range 6 * 3 {
		killed(learner, "default/busy")
	}

	require.Equal(t, time.Second, learner.Next("default/busy").Grace)
	require.Equal(t, 30*time.Second, learner.Next("default/idle").Grace)
}

// TestLearnerClampsToTheOptions keeps a configured bound authoritative.
func TestLearnerClampsToTheOptions(t *testing.T) {
	learner := NewLearner(Options{
		Floor:   2 * time.Second,
		Ceiling: 10 * time.Second,
	})
	require.Equal(t, 10*time.Second, learner.Next(templateKey).Grace)

	for range 3 {
		killed(learner, templateKey)
	}
	require.Equal(t, 5*time.Second, learner.Next(templateKey).Grace)

	for range 3 {
		killed(learner, templateKey)
	}
	require.Equal(t, 3*time.Second, learner.Next(templateKey).Grace)

	for range 3 {
		killed(learner, templateKey)
	}
	require.Equal(t, 2*time.Second, learner.Next(templateKey).Grace)

	clean(learner, time.Minute)
	require.Equal(t, 10*time.Second, learner.Next(templateKey).Grace)
}
