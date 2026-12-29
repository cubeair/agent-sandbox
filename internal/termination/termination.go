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

// Package termination learns, per SandboxTemplate, how long the containers of a
// Sandbox need between SIGTERM and exit.
//
// Kubernetes defaults the termination grace period to 30s, and an agent
// runtime that ignores SIGTERM pays every second of it on every delete. The
// controller cannot change the grace period of a Pod after it is created, so it
// deletes the Pod itself with the value this package learned.
//
// The observation is inherently censored: a container that is SIGKILLed at the
// grace period looks exactly like one that was still flushing. A learner that
// only ever shortened would therefore eventually kill a container that needs
// time, and one that trusted truncations would never shorten at all. So the
// learner starts at the ceiling, shortens only after consecutive truncations,
// and periodically probes the ceiling again to notice a template that has grown
// work to flush.
package termination

import (
	"sync"
	"time"
)

const (
	// DefaultFloor is the shortest grace period the learner will decide on. A
	// Pod still needs a moment between SIGTERM and SIGKILL, and a zero grace
	// gives the runtime no chance to react at all.
	DefaultFloor = time.Second
	// DefaultCeiling is the value Kubernetes uses when a Pod declares no
	// terminationGracePeriodSeconds, so a restarted controller behaves like an
	// unmodified one.
	DefaultCeiling = 30 * time.Second
	// DefaultWindow is how many of the most recent clean exits the learner
	// remembers when it decides the next ceiling.
	DefaultWindow = 8
	// DefaultKilledStreak is how many truncations in a row it takes before the
	// learner shortens, so one noisy deletion does not move the decision.
	DefaultKilledStreak = 3
	// DefaultProbePeriod is how many deletions at the floor happen before the
	// learner spends one ceiling-sized deletion to check whether the template
	// has started to need the time it is no longer given.
	DefaultProbePeriod = 20
)

// Options configures a Learner. Zero fields take the package defaults.
type Options struct {
	Floor        time.Duration
	Ceiling      time.Duration
	Window       int
	KilledStreak int
	ProbePeriod  int
}

func (o Options) withDefaults() Options {
	if o.Floor <= 0 {
		o.Floor = DefaultFloor
	}
	if o.Ceiling <= 0 {
		o.Ceiling = DefaultCeiling
	}
	if o.Ceiling < o.Floor {
		o.Ceiling = o.Floor
	}
	if o.Window <= 0 {
		o.Window = DefaultWindow
	}
	if o.KilledStreak <= 0 {
		o.KilledStreak = DefaultKilledStreak
	}
	if o.ProbePeriod == 0 {
		o.ProbePeriod = DefaultProbePeriod
	}
	return o
}

// Sample is one observed termination of one Pod.
type Sample struct {
	// Clean is true when the container(s) exited before the grace period
	// expired. Elapsed is meaningful only then: an observation that hit the
	// deadline carries no information about how much time the workload needed.
	Clean   bool
	Elapsed time.Duration
}

// Decision is the grace period to give the next deletion of a template.
type Decision struct {
	Grace time.Duration
	// Probe is true when Grace is deliberately the ceiling to check whether the
	// template needs more time than it is currently given.
	Probe bool
}

// Learner keeps one grace period per template key. It is safe for concurrent
// use; state is in memory only, so a restarted controller starts at the
// ceiling again.
type Learner struct {
	opts Options

	mu     sync.Mutex
	states map[string]*state
}

type state struct {
	grace time.Duration
	// recent holds the most recent clean exits, oldest first.
	recent []time.Duration
	// killedStreak counts consecutive truncations since the last clean exit or
	// the last time grace changed.
	killedStreak int
	// calm counts the deletions observed while grace sits at the floor. It is
	// what the probe period is measured against.
	calm int
}

// NewLearner returns a Learner with opts applied.
func NewLearner(opts Options) *Learner {
	return &Learner{opts: opts.withDefaults(), states: map[string]*state{}}
}

// Next returns the grace period to give the next deletion of key. It is
// idempotent; the caller records the outcome with Observe.
func (l *Learner) Next(key string) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.state(key)
	if st.grace <= l.opts.Floor && st.calm >= l.opts.ProbePeriod {
		return Decision{Grace: l.opts.Ceiling, Probe: true}
	}
	return Decision{Grace: st.grace}
}

// Observe records how the deletion that used grace ended. probe must be the
// Probe flag of the Decision that produced grace.
func (l *Learner) Observe(key string, sample Sample, probe bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state(key).observe(l.opts, sample, probe)
}

func (l *Learner) state(key string) *state {
	st, ok := l.states[key]
	if !ok {
		st = &state{grace: l.opts.Ceiling}
		l.states[key] = st
	}
	return st
}

func (s *state) observe(opts Options, sample Sample, probe bool) {
	if sample.Clean {
		s.recent = append(s.recent, sample.Elapsed)
		if len(s.recent) > opts.Window {
			s.recent = s.recent[len(s.recent)-opts.Window:]
		}
		// The slowest clean exit in the window, not a percentile: a template
		// that occasionally flushes for longer must not be pushed to a value
		// that kills it.
		var slowest time.Duration
		for _, elapsed := range s.recent {
			slowest = max(slowest, elapsed)
		}
		s.grace = clamp(wholeSeconds(slowest*3/2), opts.Floor, opts.Ceiling)
		s.killedStreak = 0
		s.calm = 0
		return
	}

	if probe {
		// Even the ceiling was not enough, so nothing this template does is
		// waiting on the grace period. Staying at the floor is the answer, and
		// the next probe is a full period away.
		s.calm = 0
		return
	}

	if s.grace <= opts.Floor {
		s.calm++
		return
	}

	s.killedStreak++
	if s.killedStreak < opts.KilledStreak {
		return
	}
	// Nothing exits within the current grace period, so waiting for it is pure
	// cost: halve it and let the next deletion prove the learner wrong.
	s.grace = max(opts.Floor, wholeSeconds(s.grace/2))
	s.killedStreak = 0
	s.calm = 0
}

func clamp(value, low, high time.Duration) time.Duration {
	return min(max(value, low), high)
}

// wholeSeconds rounds up to the granularity the Pod API accepts, and never
// shortens a decision in the process.
func wholeSeconds(value time.Duration) time.Duration {
	return ((value + time.Second - 1) / time.Second) * time.Second
}
