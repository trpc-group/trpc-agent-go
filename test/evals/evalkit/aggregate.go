//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"math"
	"sort"
)

// MetricStats is mean / median / population stdev / min / max across trials.
type MetricStats struct {
	N      int     `json:"n"`
	Mean   float64 `json:"mean"`
	Median float64 `json:"median"`
	Stdev  float64 `json:"stdev"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
}

// TrialStats groups the trial-level metrics summarized across K trials (each
// sample in MetricStats is one full trial's aggregate, not pooled raw cases).
type TrialStats struct {
	Correctness MetricStats `json:"correctness"`
	DurationS   MetricStats `json:"durationS"`
	Tokens      MetricStats `json:"tokens"`
	Steps       MetricStats `json:"steps"`
	Tools       MetricStats `json:"tools"`
}

// MainlineSummary is the per-mainline scorecard shown in terminal and CI.
type MainlineSummary struct {
	Name            string     `json:"name"`
	Trials          int        `json:"trials"`
	Passed          int        `json:"passed"`
	Failed          int        `json:"failed"`
	InfraError      int        `json:"infraError"`
	Timeout         int        `json:"timeout"`
	Skipped         int        `json:"skipped"`
	Missing         int        `json:"missing"`
	Correctness     float64    `json:"correctness"`
	StepRatio       *float64   `json:"stepRatio"`
	ToolRatio       *float64   `json:"toolRatio"`
	SolveRate       *float64   `json:"solveRate"`
	MedianDurationS float64    `json:"medianDurationS"`
	Stats           TrialStats `json:"stats"`
}

// TrialAggregate is the N-trial aggregation written to trials_summary.json.
type TrialAggregate struct {
	Overall   TrialStats               `json:"overall"`
	Mainlines map[string]TrialStats    `json:"mainlines"`
	Matrix    []TrialMainlineMatrixRow `json:"matrix"`
}

// TrialMainlineMatrixRow is one trial's per-mainline correctness.
type TrialMainlineMatrixRow struct {
	Trial     int                `json:"trial"`
	Mainlines map[string]float64 `json:"mainlines"`
}

func buildMainlines(trials []TrialResult) []MainlineSummary {
	grouped := make(map[string][]TrialResult)
	for _, tr := range trials {
		grouped[string(tr.Case.Mainline)] = append(grouped[string(tr.Case.Mainline)], tr)
	}
	out := make([]MainlineSummary, 0, len(grouped))
	for name, list := range grouped {
		cs := MainlineSummary{Name: name}
		var durations []float64
		var actualSteps, expectedSteps float64
		var actualTools, expectedTools float64
		var stepSamples, toolSamples int
		var solve []float64
		for _, tr := range list {
			cs.Trials++
			switch tr.Status {
			case StatusPassed:
				cs.Passed++
			case StatusFailed:
				cs.Failed++
			case StatusInfraError:
				cs.InfraError++
			case StatusTimeout:
				cs.Timeout++
			case StatusSkippedCapability:
				cs.Skipped++
			case StatusMissing:
				cs.Missing++
			}
			if !isExecutedStatus(tr.Status) {
				continue
			}
			durations = append(durations, tr.Trace.CaseDurationS)
			if tr.Case.ExpectedSteps != nil && tr.Trace.TrajectoryComplete {
				actualSteps += float64(scopedSteps(tr))
				expectedSteps += float64(*tr.Case.ExpectedSteps)
				stepSamples++
			}
			if tr.Case.ExpectedTools != nil && tr.Trace.TrajectoryComplete {
				actualTools += float64(scopedTools(tr))
				expectedTools += float64(*tr.Case.ExpectedTools)
				toolSamples++
			}
			if tr.Case.ExpectedSteps != nil && tr.Trace.CaseDurationS > 0 {
				switch tr.Status {
				case StatusPassed:
					solve = append(solve, float64(*tr.Case.ExpectedSteps)/tr.Trace.CaseDurationS)
				case StatusFailed, StatusTimeout:
					solve = append(solve, 0)
				}
			}
		}
		cs.Correctness = ratio(cs.Passed, cs.Trials)
		if stepSamples > 0 && expectedSteps > 0 {
			v := actualSteps / expectedSteps
			cs.StepRatio = &v
		}
		if toolSamples > 0 && expectedTools > 0 {
			v := actualTools / expectedTools
			cs.ToolRatio = &v
		}
		if len(solve) > 0 {
			v := average(solve)
			cs.SolveRate = &v
		}
		cs.MedianDurationS = median(durations)
		cs.Stats = buildTrialStats(list)
		out = append(out, cs)
	}
	sort.SliceStable(out, func(i, j int) bool {
		left, right := MainlineOrder(Mainline(out[i].Name)), MainlineOrder(Mainline(out[j].Name))
		if left != right {
			return left < right
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func buildAggregate(trials []TrialResult) *TrialAggregate {
	if len(trials) == 0 {
		return nil
	}
	agg := &TrialAggregate{
		Overall:   buildTrialStats(trials),
		Mainlines: make(map[string]TrialStats),
	}
	grouped := make(map[string][]TrialResult)
	for _, tr := range trials {
		grouped[string(tr.Case.Mainline)] = append(grouped[string(tr.Case.Mainline)], tr)
	}
	for name, list := range grouped {
		agg.Mainlines[name] = buildTrialStats(list)
	}
	byTrial := make(map[int][]TrialResult)
	for _, tr := range trials {
		byTrial[tr.Trial] = append(byTrial[tr.Trial], tr)
	}
	for trial, list := range byTrial {
		row := TrialMainlineMatrixRow{Trial: trial, Mainlines: make(map[string]float64)}
		cat := make(map[string][]TrialResult)
		for _, tr := range list {
			cat[string(tr.Case.Mainline)] = append(cat[string(tr.Case.Mainline)], tr)
		}
		for name, catTrials := range cat {
			passed := 0
			for _, tr := range catTrials {
				if tr.Status == StatusPassed {
					passed++
				}
			}
			row.Mainlines[name] = ratio(passed, len(catTrials))
		}
		agg.Matrix = append(agg.Matrix, row)
	}
	sort.SliceStable(agg.Matrix, func(i, j int) bool { return agg.Matrix[i].Trial < agg.Matrix[j].Trial })
	return agg
}

// buildTrialStats aggregates metrics per trial first (trial 1..K), then
// summarizes across trials so N equals the number of trials and stdev reflects
// cross-trial stability rather than heterogeneity across different cases.
func buildTrialStats(trials []TrialResult) TrialStats {
	byTrial := make(map[int][]TrialResult)
	for _, tr := range trials {
		byTrial[tr.Trial] = append(byTrial[tr.Trial], tr)
	}
	trialNums := make([]int, 0, len(byTrial))
	for num := range byTrial {
		trialNums = append(trialNums, num)
	}
	sort.Ints(trialNums)

	var correctness, duration, tokens, steps, tools []float64
	for _, num := range trialNums {
		list := byTrial[num]
		var (
			passed      int
			planned     int
			execCount   int
			trialDur    float64
			trialTokens float64
			trialSteps  float64
			trialTools  float64
		)
		planned = len(list)
		for _, tr := range list {
			if tr.Status == StatusPassed {
				passed++
			}
			if isExecutedStatus(tr.Status) {
				execCount++
				trialDur += tr.Trace.CaseDurationS
				trialTokens += float64(tr.Trace.TotalTokens)
				trialSteps += float64(scopedSteps(tr))
				trialTools += float64(scopedTools(tr))
			}
		}
		if planned > 0 {
			correctness = append(correctness, float64(passed)/float64(planned))
		}
		if execCount > 0 {
			duration = append(duration, trialDur)
			tokens = append(tokens, trialTokens)
			steps = append(steps, trialSteps)
			tools = append(tools, trialTools)
		}
	}
	return TrialStats{
		Correctness: metricStats(correctness),
		DurationS:   metricStats(duration),
		Tokens:      metricStats(tokens),
		Steps:       metricStats(steps),
		Tools:       metricStats(tools),
	}
}

func metricStats(values []float64) MetricStats {
	if len(values) == 0 {
		return MetricStats{N: 0}
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	mean := average(sorted)
	var variance float64
	for _, v := range sorted {
		d := v - mean
		variance += d * d
	}
	variance /= float64(len(sorted))
	return MetricStats{
		N:      len(sorted),
		Mean:   mean,
		Median: median(sorted),
		Stdev:  math.Sqrt(variance),
		Min:    sorted[0],
		Max:    sorted[len(sorted)-1],
	}
}

func median(values []float64) float64 {
	return percentile(values, 0.5)
}
