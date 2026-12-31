//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import "testing"

func TestPlanReconcileMarksMissingTrials(t *testing.T) {
	spec := CaseSpec{ID: "case-plan", Mainline: "tool_use", Tier: TierBaseline}
	plan, err := BuildPlan([]CaseSpec{spec}, 3, "m")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WritePlan(dir, plan); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPlan(dir)
	if err != nil || loaded == nil {
		t.Fatalf("load plan: %v", err)
	}
	trials := []TrialResult{{
		Case: spec, Trial: 1, Status: StatusPassed,
		Trace: TraceSnapshot{TrajectoryComplete: true, CaseDurationS: 1, RootSteps: 2, TotalTokens: 90},
	}}
	reconciled := Reconcile(loaded, trials)
	if len(reconciled) != 3 {
		t.Fatalf("reconciled = %d, want 3", len(reconciled))
	}
	missing := 0
	for _, tr := range reconciled {
		if tr.Status == StatusMissing {
			missing++
		}
	}
	if missing != 2 {
		t.Fatalf("missing = %d, want 2", missing)
	}
	report := Summarize("m", reconciled)
	if report.Correctness != 1.0/3.0 || report.MissingTrials != 2 {
		t.Fatalf("unexpected report: correctness=%v missing=%d", report.Correctness, report.MissingTrials)
	}
	// Missing trials must NOT pollute executed averages/p50.
	if report.AvgDurationS != 1 || report.P50DurationS != 1 {
		t.Fatalf("missing trials polluted duration: avg=%v p50=%v", report.AvgDurationS, report.P50DurationS)
	}
	if report.Cases[0].AvgTokens != 90 || report.Cases[0].AvgSteps != 2 {
		t.Fatalf("missing trials polluted case averages: tokens=%v steps=%v", report.Cases[0].AvgTokens, report.Cases[0].AvgSteps)
	}
}

func TestBuildPlanRejectsDuplicatesAndEmptyID(t *testing.T) {
	spec := CaseSpec{ID: "dup", Mainline: "tool_use", Tier: TierBaseline}
	if _, err := BuildPlan([]CaseSpec{spec, spec}, 1, "m"); err == nil {
		t.Fatal("duplicate ID must fail BuildPlan")
	}
	if _, err := BuildPlan([]CaseSpec{{ID: ""}}, 1, "m"); err == nil {
		t.Fatal("empty ID must fail BuildPlan")
	}
}

func TestSelectTrialsPrefersCurrentModelOverLegacy(t *testing.T) {
	spec := CaseSpec{ID: "case-select", Mainline: MainlineTool, Layer: LayerBehavior, Tier: TierBaseline}
	trials := []TrialResult{
		{Case: spec, Model: "", Trial: 1, Status: StatusPassed},
		{Case: spec, Model: "model-a", Trial: 1, Status: StatusFailed},
	}
	selected, err := SelectTrials(trials, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 || selected[0].Model != "model-a" || selected[0].Status != StatusFailed {
		t.Fatalf("selected = %+v, want the explicit model's failure", selected)
	}
}

func TestReconcileRejectsStaleModelAndUnplannedResults(t *testing.T) {
	spec := CaseSpec{ID: "planned", Mainline: MainlineTool, Layer: LayerBehavior, Tier: TierBaseline}
	plan, err := BuildPlan([]CaseSpec{spec}, 1, "target-model")
	if err != nil {
		t.Fatal(err)
	}
	trials := []TrialResult{
		{Case: spec, Model: "old-model", Trial: 1, Status: StatusPassed},
		{Case: CaseSpec{ID: "unplanned", Tier: TierBaseline}, Model: "target-model", Trial: 1, Status: StatusPassed},
	}
	reconciled := Reconcile(&plan, trials)
	if len(reconciled) != 1 {
		t.Fatalf("reconciled = %+v, want one planned trial", reconciled)
	}
	if reconciled[0].Status != StatusMissing || reconciled[0].Model != "target-model" {
		t.Fatalf("stale result must become missing: %+v", reconciled[0])
	}
}

func TestSelectTrialsMixedContractAndBehaviorLayers(t *testing.T) {
	contractSpec := CaseSpec{ID: "case-contract", Mainline: MainlineContext, Layer: LayerContract, Tier: TierBaseline}
	behaviorSpec := CaseSpec{ID: "case-behavior", Mainline: MainlineContext, Layer: LayerBehavior, Tier: TierBaseline}

	// Single live model alongside scripted contract trials must succeed without --model.
	mixed := []TrialResult{
		{Case: contractSpec, Model: "scripted", Trial: 1, Status: StatusPassed},
		{Case: behaviorSpec, Model: "live-a", Trial: 1, Status: StatusPassed},
	}
	selected, err := SelectTrials(mixed, "")
	if err != nil {
		t.Fatalf("SelectTrials(mixed, \"\") error = %v", err)
	}
	if len(selected) != 2 {
		t.Fatalf("selected = %d, want 2: %+v", len(selected), selected)
	}
	if selected[0].Case.ID != "case-behavior" || selected[0].Model != "live-a" ||
		selected[1].Case.ID != "case-contract" || selected[1].Model != "scripted" {
		t.Fatalf("unexpected mixed selection: %+v", selected)
	}

	// Explicit --model must select the target behavior model while still accepting scripted contract trials.
	multiLive := append(append([]TrialResult(nil), mixed...),
		TrialResult{Case: behaviorSpec, Model: "live-b", Trial: 1, Status: StatusFailed},
	)
	if _, err := SelectTrials(multiLive, ""); err == nil {
		t.Fatal("multiple live models without --model must fail")
	}
	selected, err = SelectTrials(multiLive, "live-b")
	if err != nil {
		t.Fatalf("SelectTrials(multiLive, live-b) error = %v", err)
	}
	if len(selected) != 2 {
		t.Fatalf("selected = %d, want 2: %+v", len(selected), selected)
	}
	if selected[0].Model != "live-b" || selected[0].Status != StatusFailed ||
		selected[1].Model != "scripted" || selected[1].Status != StatusPassed {
		t.Fatalf("unexpected explicit-model selection: %+v", selected)
	}

	// Conflicting layer artifacts for the same case/trial must be reported rather than silently shadowed.
	sameIDConflict := []TrialResult{
		{Case: CaseSpec{ID: "moved-case", Mainline: MainlineContext, Layer: LayerBehavior, Tier: TierBaseline}, Model: "live-a", Trial: 1, Status: StatusFailed},
		{Case: CaseSpec{ID: "moved-case", Mainline: MainlineContext, Layer: LayerContract, Tier: TierBaseline}, Model: "scripted", Trial: 1, Status: StatusPassed},
	}
	if _, err := SelectTrials(sameIDConflict, "live-a"); err == nil {
		t.Fatal("mixed layer artifacts for the same case/trial must report a conflict")
	}
}
