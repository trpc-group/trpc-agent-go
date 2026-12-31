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
	"time"

	"trpc.group/trpc-go/trpc-agent-go/evaluation"
)

// SuiteReport is the aggregate view over all planned trial artifacts.
type SuiteReport struct {
	SchemaVersion        int               `json:"schemaVersion"`
	GeneratedAt          time.Time         `json:"generatedAt"`
	Model                string            `json:"model"`
	PlannedCases         int               `json:"plannedCases"`
	CompletedCases       int               `json:"completedCases"`
	PlannedTrials        int               `json:"plannedTrials"`
	CompletedTrials      int               `json:"completedTrials"`
	MissingTrials        int               `json:"missingTrials"`
	Coverage             float64           `json:"coverage"`
	CaseCount            int               `json:"caseCount"`
	TrialCount           int               `json:"trialCount"`
	StatusCounts         map[Status]int    `json:"statusCounts"`
	Correctness          float64           `json:"correctness"`
	EvaluatedCorrectness float64           `json:"evaluatedCorrectness"`
	StepRatio            *float64          `json:"stepRatio"`
	ToolRatio            *float64          `json:"toolRatio"`
	UnexpectedToolCalls  int               `json:"unexpectedToolCalls"`
	SolveRate            *float64          `json:"solveRate"`
	PassAtK              float64           `json:"passAtK"`
	PassK                float64           `json:"passK"`
	TotalTokens          int               `json:"totalTokens"`
	AvgDurationS         float64           `json:"avgDurationS"`
	P50DurationS         float64           `json:"p50DurationS"`
	P95DurationS         float64           `json:"p95DurationS"`
	Mainlines            []MainlineSummary `json:"mainlines"`
	Layers               []LayerSummary    `json:"layers"`
	Aggregate            *TrialAggregate   `json:"aggregate,omitempty"`
	Cases                []CaseSummary     `json:"cases"`
}

// LayerSummary separates contract and behavior reporting so scripted durations
// and models never mix into the live-model scorecard.
type LayerSummary struct {
	Name            Layer    `json:"name"`
	Trials          int      `json:"trials"`
	Passed          int      `json:"passed"`
	Failed          int      `json:"failed"`
	InfraError      int      `json:"infraError"`
	Timeout         int      `json:"timeout"`
	Skipped         int      `json:"skipped"`
	Missing         int      `json:"missing"`
	Correctness     float64  `json:"correctness"`
	MedianDurationS float64  `json:"medianDurationS"`
	Models          []string `json:"models,omitempty"`
}

// CaseSummary aggregates trials for one case against its planned trial set.
type CaseSummary struct {
	ID                   string  `json:"id"`
	Name                 string  `json:"name,omitempty"`
	Scenario             string  `json:"scenario,omitempty"`
	Mainline             string  `json:"mainline"`
	Layer                Layer   `json:"layer"`
	Model                string  `json:"model,omitempty"`
	Tier                 Tier    `json:"tier"`
	PlannedTrials        int     `json:"plannedTrials"`
	CompletedTrials      int     `json:"completedTrials"`
	ExecutedTrials       int     `json:"executedTrials"`
	Trials               int     `json:"trials"`
	Passed               int     `json:"passed"`
	Failed               int     `json:"failed"`
	InfraError           int     `json:"infraError"`
	Timeout              int     `json:"timeout"`
	Skipped              int     `json:"skipped"`
	Missing              int     `json:"missing"`
	Complete             bool    `json:"complete"`
	Coverage             float64 `json:"coverage"`
	Correctness          float64 `json:"correctness"`
	EvaluatedCorrectness float64 `json:"evaluatedCorrectness"`
	PassAtK              float64 `json:"passAtK"`
	PassK                float64 `json:"passK"`
	AvgSteps             float64 `json:"avgSteps"`
	ExpectedSteps        float64 `json:"expectedSteps,omitempty"`
	AvgTools             float64 `json:"avgTools"`
	ExpectedTools        float64 `json:"expectedTools,omitempty"`
	AvgTokens            float64 `json:"avgTokens"`
	P50DurationS         float64 `json:"p50DurationS"`
	P95DurationS         float64 `json:"p95DurationS"`
}

func isExecutedStatus(st Status) bool {
	return st != StatusMissing && st != StatusSkippedCapability
}

func scopedSteps(tr TrialResult) int {
	if tr.Case.Scope == "tree" {
		return tr.Trace.TreeSteps
	}
	return tr.Trace.RootSteps
}

func scopedTools(tr TrialResult) int {
	if tr.Case.Scope == "tree" {
		return tr.Trace.TreeToolCalls
	}
	return tr.Trace.RootToolCalls
}

// Summarize builds a deterministic report from planned trial artifacts.
// Missing trials must be materialized by the caller (see Reconcile) so the
// denominator reflects the planned run, not only the trials that finished.
// Latency, step, tool, and token averages exclude StatusMissing and
// StatusSkippedCapability so unexecuted 0-valued trials do not skew stats.
func Summarize(model string, trials []TrialResult) SuiteReport {
	report := SuiteReport{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC(),
		Model:         model,
		StatusCounts:  make(map[Status]int),
	}
	byCase := make(map[string][]TrialResult)
	var durations []float64
	var totalSteps, expectedSteps float64
	var totalTools, expectedTools float64
	var stepSamples, toolSamples int

	for _, tr := range trials {
		report.PlannedTrials++
		if tr.Status != StatusMissing {
			report.CompletedTrials++
		}
		report.StatusCounts[tr.Status]++
		byCase[tr.Case.ID] = append(byCase[tr.Case.ID], tr)
		if !isExecutedStatus(tr.Status) {
			continue
		}
		report.TotalTokens += tr.Trace.TotalTokens
		durations = append(durations, tr.Trace.CaseDurationS)
		if tr.Case.ExpectedSteps != nil && tr.Trace.TrajectoryComplete {
			totalSteps += float64(scopedSteps(tr))
			expectedSteps += float64(*tr.Case.ExpectedSteps)
			stepSamples++
		}
		if tr.Case.ExpectedTools != nil && tr.Trace.TrajectoryComplete {
			tools := scopedTools(tr)
			totalTools += float64(tools)
			expectedTools += float64(*tr.Case.ExpectedTools)
			if *tr.Case.ExpectedTools == 0 && tools > 0 {
				report.UnexpectedToolCalls += tools
			}
			toolSamples++
		}
	}
	report.MissingTrials = report.PlannedTrials - report.CompletedTrials
	report.Coverage = ratio(report.CompletedTrials, report.PlannedTrials)
	report.CaseCount = len(byCase)
	report.PlannedCases = len(byCase)
	report.TrialCount = len(trials)
	if stepSamples > 0 && expectedSteps > 0 {
		value := totalSteps / expectedSteps
		report.StepRatio = &value
	}
	if toolSamples > 0 && expectedTools > 0 {
		value := totalTools / expectedTools
		report.ToolRatio = &value
	}
	var solveValues []float64
	for _, tr := range trials {
		if tr.Case.ExpectedSteps == nil || tr.Trace.CaseDurationS <= 0 {
			continue
		}
		switch tr.Status {
		case StatusPassed:
			solveValues = append(solveValues, float64(*tr.Case.ExpectedSteps)/tr.Trace.CaseDurationS)
		case StatusFailed, StatusTimeout:
			solveValues = append(solveValues, 0)
		}
	}
	if len(solveValues) > 0 {
		value := average(solveValues)
		report.SolveRate = &value
	}

	var passed, evaluatedPassed, evaluatedFailed, passAtKSum, passKSum float64
	for id, list := range byCase {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Trial < list[j].Trial })
		summary := CaseSummary{
			ID:            id,
			Name:          list[0].Case.Name,
			Scenario:      list[0].Case.Scenario,
			Mainline:      string(list[0].Case.Mainline),
			Layer:         list[0].Case.EffectiveLayer(),
			Model:         list[0].Model,
			Tier:          list[0].Case.Tier,
			PlannedTrials: len(list),
		}
		var stepSum, toolSum, tokenSum float64
		var execDurations []float64
		for _, tr := range list {
			switch tr.Status {
			case StatusPassed:
				summary.Passed++
			case StatusFailed:
				summary.Failed++
			case StatusInfraError:
				summary.InfraError++
			case StatusTimeout:
				summary.Timeout++
			case StatusSkippedCapability:
				summary.Skipped++
			case StatusMissing:
				summary.Missing++
			}
			if tr.Status != StatusMissing {
				summary.CompletedTrials++
			}
			if isExecutedStatus(tr.Status) {
				summary.ExecutedTrials++
				stepSum += float64(scopedSteps(tr))
				toolSum += float64(scopedTools(tr))
				tokenSum += float64(tr.Trace.TotalTokens)
				execDurations = append(execDurations, tr.Trace.CaseDurationS)
			}
		}
		summary.Trials = len(list)
		summary.Complete = summary.Missing == 0
		summary.Coverage = ratio(summary.CompletedTrials, summary.PlannedTrials)
		// Conservative score: every planned trial is in the denominator.
		summary.Correctness = ratio(summary.Passed, summary.PlannedTrials)
		summary.EvaluatedCorrectness = ratio(summary.Passed, summary.Passed+summary.Failed)
		summary.PassAtK = computePassAtK(summary.PlannedTrials, summary.Passed, summary.PlannedTrials)
		summary.PassK = computePassHatK(summary.PlannedTrials, summary.Passed, summary.PlannedTrials)
		if summary.ExecutedTrials > 0 {
			summary.AvgSteps = stepSum / float64(summary.ExecutedTrials)
			summary.AvgTools = toolSum / float64(summary.ExecutedTrials)
			summary.AvgTokens = tokenSum / float64(summary.ExecutedTrials)
		}
		if list[0].Case.ExpectedSteps != nil {
			summary.ExpectedSteps = float64(*list[0].Case.ExpectedSteps)
		}
		if list[0].Case.ExpectedTools != nil {
			summary.ExpectedTools = float64(*list[0].Case.ExpectedTools)
		}
		summary.P50DurationS = median(execDurations)
		summary.P95DurationS = percentile(execDurations, 0.95)
		report.Cases = append(report.Cases, summary)
		if summary.Complete {
			report.CompletedCases++
		}
		passed += float64(summary.Passed)
		evaluatedPassed += float64(summary.Passed)
		evaluatedFailed += float64(summary.Failed)
		passAtKSum += summary.PassAtK
		passKSum += summary.PassK
	}
	sort.SliceStable(report.Cases, func(i, j int) bool { return report.Cases[i].ID < report.Cases[j].ID })

	report.Correctness = ratio(int(passed), report.PlannedTrials)
	report.EvaluatedCorrectness = ratio(int(evaluatedPassed), int(evaluatedPassed+evaluatedFailed))
	if report.CaseCount > 0 {
		report.PassAtK = passAtKSum / float64(report.CaseCount)
		report.PassK = passKSum / float64(report.CaseCount)
	}
	sort.Float64s(durations)
	report.AvgDurationS = average(durations)
	report.P50DurationS = median(durations)
	report.P95DurationS = percentile(durations, 0.95)
	report.Mainlines = buildMainlines(trials)
	report.Layers = buildLayers(trials)
	report.Aggregate = buildAggregate(trials)
	if models := distinctModels(trials); len(models) == 1 {
		report.Model = models[0]
	} else if len(models) > 1 {
		report.Model = "mixed"
	}
	return report
}

func buildLayers(trials []TrialResult) []LayerSummary {
	grouped := make(map[Layer][]TrialResult)
	for _, tr := range trials {
		layer := tr.Case.EffectiveLayer()
		grouped[layer] = append(grouped[layer], tr)
	}
	out := make([]LayerSummary, 0, len(grouped))
	for layer, list := range grouped {
		summary := LayerSummary{Name: layer, Trials: len(list)}
		var durations []float64
		models := make(map[string]struct{})
		for _, tr := range list {
			switch tr.Status {
			case StatusPassed:
				summary.Passed++
			case StatusFailed:
				summary.Failed++
			case StatusInfraError:
				summary.InfraError++
			case StatusTimeout:
				summary.Timeout++
			case StatusSkippedCapability:
				summary.Skipped++
			case StatusMissing:
				summary.Missing++
			}
			if isExecutedStatus(tr.Status) {
				durations = append(durations, tr.Trace.CaseDurationS)
			}
			if tr.Model != "" {
				models[tr.Model] = struct{}{}
			}
		}
		summary.Correctness = ratio(summary.Passed, summary.Trials)
		summary.MedianDurationS = median(durations)
		for model := range models {
			summary.Models = append(summary.Models, model)
		}
		sort.Strings(summary.Models)
		out = append(out, summary)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func distinctModels(trials []TrialResult) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, tr := range trials {
		if tr.Model == "" {
			continue
		}
		if _, ok := seen[tr.Model]; ok {
			continue
		}
		seen[tr.Model] = struct{}{}
		out = append(out, tr.Model)
	}
	sort.Strings(out)
	return out
}

func computePassAtK(n, c, k int) float64 {
	if n <= 0 || k <= 0 {
		return 0
	}
	v, err := evaluation.PassAtK(n, c, k)
	if err != nil {
		return 0
	}
	return v
}

func computePassHatK(n, c, k int) float64 {
	if n <= 0 || k <= 0 {
		return 0
	}
	v, err := evaluation.PassHatK(n, c, k)
	if err != nil {
		return 0
	}
	return v
}

func ratio(num, den int) float64 {
	if den == 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func average(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values))
}

// percentile computes the linear-interpolated (R-7) quantile for p in [0, 1].
// Using the same interpolation for P50 (median) and P95 guarantees P50 <= P95
// even on small sample sizes such as two trials.
func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	pos := float64(len(sorted)-1) * p
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}
