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

package access

import (
	"fmt"
	"slices"
)

// Pair is one measured adaptive session next to the baseline session it should
// be compared with. A pair is matched by trace, session number, and repetition
// so a summary never mixes numbers from different repetitions.
type Pair struct {
	Trace    string  `json:"trace"`
	Session  int     `json:"session"`
	Rep      int     `json:"rep"`
	Adaptive Metrics `json:"adaptive"`
	Baseline Metrics `json:"baseline"`
}

// Judgement is one row of the acceptance table. Change is the relative
// difference of the adaptive variant against the baseline: negative means the
// adaptive variant is smaller.
type Judgement struct {
	Name        string  `json:"name"`
	Requirement string  `json:"requirement"`
	Adaptive    float64 `json:"adaptive"`
	Baseline    float64 `json:"baseline"`
	Change      float64 `json:"change"`
	Pass        bool    `json:"pass"`
	Note        string  `json:"note,omitempty"`
}

// Judge evaluates the six acceptance rows of the implementation spec. It never
// decides that a missing measurement passed: a row without data fails with a
// note saying so.
//
// The C/B admission needs all six, which is why this lives next to the metrics
// rather than in a shell script: the definitions of session_done, bytes_fetched,
// and the waste ratio are the ones this package reports.
func Judge(pairs []Pair) []Judgement {
	return []Judgement{
		judgeImprovement("session_done", "adaptive session time improves at least 10%", pairs,
			func(m Metrics) float64 { return float64(m.SessionMs) }, -0.10),
		judgeImprovement("bytes_fetched", "adaptive fetched bytes improve at least 20%", pairs,
			func(m Metrics) float64 { return float64(m.BytesFetched) }, -0.20),
		judgeWaste(pairs),
		judgeRegression("t2_regression", "T2 fetched bytes regress at most 1% and session time at most 15%", pairs,
			func(m Metrics) float64 { return float64(m.BytesFetched) }, 0.01,
			func(m Metrics) float64 { return float64(m.SessionMs) }, 0.15),
		judgeImprovement("disk_peak", "adaptive disk peak grows at most 15%", pairs,
			func(m Metrics) float64 { return float64(m.DiskPeakBytes) }, 0.15),
		judgeColdstart(pairs),
	}
}

// judgeImprovement compares the median of one metric.
func judgeImprovement(name, requirement string, pairs []Pair, value func(Metrics) float64, limit float64) Judgement {
	row := Judgement{Name: name, Requirement: requirement}
	if len(pairs) == 0 {
		row.Note = "no measured pair"
		return row
	}
	adaptive := make([]float64, 0, len(pairs))
	baseline := make([]float64, 0, len(pairs))
	for _, pair := range pairs {
		adaptive = append(adaptive, value(pair.Adaptive))
		baseline = append(baseline, value(pair.Baseline))
	}
	row.Adaptive = medianOf(adaptive)
	row.Baseline = medianOf(baseline)
	if row.Baseline == 0 {
		row.Note = "baseline is zero"
		return row
	}
	row.Change = (row.Adaptive - row.Baseline) / row.Baseline
	row.Pass = row.Change <= limit
	return row
}

// judgeWaste checks the share of prefetched bytes the adaptive sessions never
// read.
func judgeWaste(pairs []Pair) Judgement {
	row := Judgement{Name: "prefetch_waste", Requirement: "at most 20% of prefetched bytes is never read"}
	var bytes, wasted int64
	for _, pair := range pairs {
		bytes += pair.Adaptive.PrefetchBytes
		wasted += pair.Adaptive.PrefetchWasted
	}
	if bytes == 0 {
		row.Note = "prefetch is off or measured no traffic"
		return row
	}
	row.Adaptive = float64(wasted) / float64(bytes)
	row.Baseline = 0
	row.Change = row.Adaptive
	row.Pass = row.Adaptive <= 0.20
	return row
}

// judgeRegression checks two metrics of the bulk trace at once.
func judgeRegression(name, requirement string, pairs []Pair, first func(Metrics) float64, firstLimit float64, second func(Metrics) float64, secondLimit float64) Judgement {
	row := Judgement{Name: name, Requirement: requirement}
	bulk := make([]Pair, 0, len(pairs))
	for _, pair := range pairs {
		if pair.Trace == "T2" {
			bulk = append(bulk, pair)
		}
	}
	if len(bulk) == 0 {
		row.Note = "no T2 pair"
		return row
	}
	firstAdaptive := make([]float64, 0, len(bulk))
	firstBaseline := make([]float64, 0, len(bulk))
	secondAdaptive := make([]float64, 0, len(bulk))
	secondBaseline := make([]float64, 0, len(bulk))
	for _, pair := range bulk {
		firstAdaptive = append(firstAdaptive, first(pair.Adaptive))
		firstBaseline = append(firstBaseline, first(pair.Baseline))
		secondAdaptive = append(secondAdaptive, second(pair.Adaptive))
		secondBaseline = append(secondBaseline, second(pair.Baseline))
	}
	row.Adaptive = medianOf(firstAdaptive)
	row.Baseline = medianOf(firstBaseline)
	if row.Baseline == 0 {
		row.Note = "baseline is zero"
		return row
	}
	row.Change = (row.Adaptive - row.Baseline) / row.Baseline
	secondBase := medianOf(secondBaseline)
	secondChange := 0.0
	if secondBase > 0 {
		secondChange = (medianOf(secondAdaptive) - secondBase) / secondBase
	}
	row.Note = fmt.Sprintf("session change %.1f%% (limit %.0f%%)", secondChange*100, secondLimit*100)
	row.Pass = row.Change <= firstLimit && secondChange <= secondLimit
	return row
}

// judgeColdstart checks the first session of a snapshot fetches no more than
// the baseline. Only a session that actually ran the cold-start heuristic
// counts: a warm-up session leaves an exact model behind, so the measured
// session of T1 and T2 never scores a plan and has nothing to report here.
func judgeColdstart(pairs []Pair) Judgement {
	row := Judgement{Name: "coldstart_bytes", Requirement: "first session fetched bytes stay within 2% of the baseline"}
	var cold []Pair
	for _, pair := range pairs {
		if pair.Session == 1 && pair.Adaptive.ColdFiles > 0 && pair.Adaptive.Coldstart != string(ColdstartOff) {
			cold = append(cold, pair)
		}
	}
	if len(cold) == 0 {
		row.Note = "no measured cold-start session in the C/B set"
		return row
	}
	adaptive := make([]float64, 0, len(cold))
	baseline := make([]float64, 0, len(cold))
	for _, pair := range cold {
		adaptive = append(adaptive, float64(pair.Adaptive.BytesFetched))
		baseline = append(baseline, float64(pair.Baseline.BytesFetched))
	}
	row.Adaptive = medianOf(adaptive)
	row.Baseline = medianOf(baseline)
	if row.Baseline == 0 {
		row.Note = "baseline is zero"
		return row
	}
	row.Change = (row.Adaptive - row.Baseline) / row.Baseline
	row.Pass = row.Change <= 0.02
	return row
}

// medianOf returns the median of a sample. An even count returns the upper
// middle value, so every reported number is one that was actually measured.
func medianOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}
