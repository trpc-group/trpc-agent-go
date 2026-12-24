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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestLoadTrialsLiteralDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "run[1]")
	if trials, err := LoadTrials(dir); err != nil || len(trials) != 0 {
		t.Fatalf("missing directory: got %v, %v", trials, err)
	}
	for _, name := range []string{"run[1]", "run1"} {
		trial := TrialResult{Case: CaseSpec{ID: name}, Trial: 1, Status: StatusPassed}
		if _, err := WriteTrial(filepath.Join(root, name), trial); err != nil {
			t.Fatal(err)
		}
	}
	trials, err := LoadTrials(dir)
	if err != nil || len(trials) != 1 || trials[0].Case.ID != "run[1]" {
		t.Fatalf("expected only the literal directory's trial, got %v, %v", trials, err)
	}
	if err := os.WriteFile(filepath.Join(root, trialsDirName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrials(root); err == nil {
		t.Fatal("expected a directory read error when trials is a file")
	}
}

func TestWriteLoadSummarize(t *testing.T) {
	dir := t.TempDir()
	steps, tools := 2, 1
	trial := TrialResult{
		SchemaVersion: 1,
		Case: CaseSpec{
			ID:            "case-a",
			Name:          "测试示例",
			Mainline:      MainlineTool,
			Tier:          TierBaseline,
			ExpectedSteps: &steps,
			ExpectedTools: &tools,
		},
		Model:      "test-model",
		Trial:      1,
		Status:     StatusPassed,
		StartedAt:  time.Now().Add(-time.Second),
		EndedAt:    time.Now(),
		Assertions: []AssertionResult{{Name: "ok", Passed: true}},
		Trace:      TraceSnapshot{TrajectoryComplete: true, RootSteps: 2, RootToolCalls: 1, TotalTokens: 100, CaseDurationS: 1.5},
	}
	if _, err := WriteTrial(dir, trial); err != nil {
		t.Fatal(err)
	}
	trials, err := LoadTrials(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(trials) != 1 {
		t.Fatalf("trials = %d, want 1", len(trials))
	}
	report := Summarize("test-model", trials)
	if report.CaseCount != 1 || report.Correctness != 1 || report.PassK != 1 || report.PassAtK != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.StepRatio == nil || *report.StepRatio != 1 ||
		report.ToolRatio == nil || *report.ToolRatio != 1 {
		t.Fatalf("unexpected ratios: step=%v tool=%v", report.StepRatio, report.ToolRatio)
	}
	if report.SolveRate == nil || *report.SolveRate <= 0 {
		t.Fatalf("solve rate = %v, want positive", report.SolveRate)
	}
	if err := WriteSummary(dir, report); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, SummaryMarkdownName))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("empty markdown summary")
	}
}

func TestSummarizeUsesPlannedDenominatorAndOfficialPassMath(t *testing.T) {
	steps := 2
	spec := CaseSpec{ID: "case-b", Mainline: MainlineTool, Tier: TierBaseline, ExpectedSteps: &steps}
	trials := []TrialResult{
		{Case: spec, Trial: 1, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 2, TrajectoryComplete: true}},
		{Case: spec, Trial: 2, Status: StatusInfraError, Trace: TraceSnapshot{CaseDurationS: 2}},
		{Case: spec, Trial: 3, Status: StatusSkippedCapability, Trace: TraceSnapshot{CaseDurationS: 0}},
	}
	report := Summarize("m", trials)
	if math.Abs(report.Correctness-1.0/3.0) > 1e-9 {
		t.Fatalf("correctness = %v, want 1/3", report.Correctness)
	}
	if report.EvaluatedCorrectness != 1 {
		t.Fatalf("evaluated correctness = %v, want 1", report.EvaluatedCorrectness)
	}
	// PassHatK(3, 1, 3) = (1/3)^3 = 1/27, PassAtK(3, 1, 3) = 1.
	if math.Abs(report.PassK-1.0/27.0) > 1e-9 {
		t.Fatalf("pass^k = %v, want 1/27", report.PassK)
	}
	if report.PassAtK != 1 {
		t.Fatalf("pass@k = %v, want 1", report.PassAtK)
	}
	// Skipped trial (0s) must not lower average duration below 2s.
	if report.AvgDurationS != 2 {
		t.Fatalf("avg duration = %v, want 2 (excluding skipped)", report.AvgDurationS)
	}
}

func TestAggregateGroupsByTrialNotPooledCases(t *testing.T) {
	c1 := CaseSpec{ID: "fast", Mainline: MainlineGraph, Tier: TierBaseline}
	c2 := CaseSpec{ID: "slow", Mainline: MainlineTool, Tier: TierBaseline}
	trials := []TrialResult{
		{Case: c1, Trial: 1, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 1, TotalTokens: 100}},
		{Case: c2, Trial: 1, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 10, TotalTokens: 500}},
		{Case: c1, Trial: 2, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 1, TotalTokens: 100}},
		{Case: c2, Trial: 2, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 10, TotalTokens: 500}},
	}
	report := Summarize("m", trials)
	if report.Aggregate == nil {
		t.Fatal("missing aggregate")
	}
	if report.Aggregate.Overall.DurationS.N != 2 {
		t.Fatalf("aggregate N = %d, want 2 trials", report.Aggregate.Overall.DurationS.N)
	}
	if report.Aggregate.Overall.DurationS.Stdev != 0 {
		t.Fatalf("identical trials must have stdev 0, got %v", report.Aggregate.Overall.DurationS.Stdev)
	}
}

func TestRenderJobSummaryShowsSkipAndTruncatesUTF8Safely(t *testing.T) {
	spec := CaseSpec{ID: "delivery_case", Name: "交付产物", Mainline: MainlineDelivery, Tier: TierIntegration}
	trials := []TrialResult{{
		Case:   spec,
		Trial:  1,
		Status: StatusSkippedCapability,
	}}
	report := Summarize("m", trials)
	md := RenderJobSummary(report, nil)
	if !strings.Contains(md, "| 交付产物 | 8 事件交付、终态与收尾 | behavior | SKIP |") {
		t.Fatalf("expected SKIP status in job summary, got:\n%s", md)
	}
	zh := "这是一段非常长的中文失败说明用来验证按符文截断不会产生非法编码"
	cut := truncate(zh, 10)
	if !utf8.ValidString(cut) {
		t.Fatalf("truncate produced invalid UTF-8: %q", cut)
	}
	if !strings.HasSuffix(cut, "...") {
		t.Fatalf("expected ellipsis suffix: %q", cut)
	}
}

func TestSummarizeSmallSamplePercentilesStayMonotonic(t *testing.T) {
	spec := CaseSpec{ID: "two_trials", Mainline: MainlineTool, Layer: LayerBehavior, Tier: TierBaseline}
	trials := []TrialResult{
		{Case: spec, Model: "m", Trial: 1, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 1}},
		{Case: spec, Model: "m", Trial: 2, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 9}},
	}
	report := Summarize("m", trials)
	if math.Abs(report.P50DurationS-5.0) > 1e-9 {
		t.Fatalf("report P50 = %v, want 5", report.P50DurationS)
	}
	if math.Abs(report.P95DurationS-8.6) > 1e-9 {
		t.Fatalf("report P95 = %v, want 8.6", report.P95DurationS)
	}
	if report.P95DurationS < report.P50DurationS {
		t.Fatalf("report P95 (%v) must be >= P50 (%v)", report.P95DurationS, report.P50DurationS)
	}
	if len(report.Cases) != 1 {
		t.Fatalf("cases = %d, want 1", len(report.Cases))
	}
	if math.Abs(report.Cases[0].P50DurationS-5.0) > 1e-9 || math.Abs(report.Cases[0].P95DurationS-8.6) > 1e-9 {
		t.Fatalf("case percentiles = (p50=%v, p95=%v), want (5, 8.6)",
			report.Cases[0].P50DurationS, report.Cases[0].P95DurationS)
	}
}

func TestRenderJobSummaryIncludesAllStatusCounts(t *testing.T) {
	timeoutOnly := Summarize("m", []TrialResult{{
		Case:   CaseSpec{ID: "slow", Mainline: MainlineRuntime, Layer: LayerBehavior, Tier: TierBaseline},
		Trial:  1,
		Status: StatusTimeout,
	}})
	md := RenderJobSummary(timeoutOnly, CollectFailures([]TrialResult{{
		Case:         CaseSpec{ID: "slow", Mainline: MainlineRuntime, Layer: LayerBehavior, Tier: TierBaseline},
		Trial:        1,
		Status:       StatusTimeout,
		ErrorMessage: "trial deadline exceeded",
	}}))
	wantTimeout := "0 passed / 0 failed / 0 infra / 1 timeout / 0 skipped / 0 missing / 1 total"
	if !strings.Contains(md, wantTimeout) {
		t.Fatalf("timeout summary missing %q:\n%s", wantTimeout, md)
	}

	allStatuses := Summarize("m", []TrialResult{
		{Case: CaseSpec{ID: "c1", Mainline: MainlineTool, Layer: LayerContract, Tier: TierBaseline}, Trial: 1, Status: StatusPassed},
		{Case: CaseSpec{ID: "c2", Mainline: MainlineTool, Layer: LayerContract, Tier: TierBaseline}, Trial: 1, Status: StatusFailed},
		{Case: CaseSpec{ID: "c3", Mainline: MainlineTool, Layer: LayerContract, Tier: TierBaseline}, Trial: 1, Status: StatusInfraError},
		{Case: CaseSpec{ID: "c4", Mainline: MainlineTool, Layer: LayerContract, Tier: TierBaseline}, Trial: 1, Status: StatusTimeout},
		{Case: CaseSpec{ID: "c5", Mainline: MainlineTool, Layer: LayerContract, Tier: TierBaseline}, Trial: 1, Status: StatusSkippedCapability},
		{Case: CaseSpec{ID: "c6", Mainline: MainlineTool, Layer: LayerContract, Tier: TierBaseline}, Trial: 1, Status: StatusMissing},
	})
	mdAll := RenderJobSummary(allStatuses, nil)
	wantAll := "1 passed / 1 failed / 1 infra / 1 timeout / 1 skipped / 1 missing / 6 total"
	if !strings.Contains(mdAll, wantAll) {
		t.Fatalf("all-status summary missing %q:\n%s", wantAll, mdAll)
	}
}
