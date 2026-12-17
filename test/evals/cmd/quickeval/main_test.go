//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

func TestResolveModel(t *testing.T) {
	t.Setenv("MODEL_NAME", " env-model ")
	for _, tc := range []struct {
		flag     string
		explicit bool
		want     string
	}{
		{"", false, "env-model"},
		{" model-a ", true, "model-a"},
		{"", true, ""},
		{"  ", true, ""},
	} {
		if got := resolveModel(tc.flag, tc.explicit); got != tc.want {
			t.Errorf("resolveModel(%q, %t) = %q, want %q", tc.flag, tc.explicit, got, tc.want)
		}
	}
}

func TestRepeatRunRejectsPreviousTrials(t *testing.T) {
	dir := t.TempDir()
	spec := evalkit.CaseSpec{ID: "repeat", Layer: evalkit.LayerContract}
	plan, err := evalkit.BuildPlan([]evalkit.CaseSpec{spec}, 2, "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := startRun(dir, &plan); err != nil {
		t.Fatal(err)
	}
	old := evalkit.TrialResult{RunID: plan.RunID, Case: spec, Model: "scripted", Trial: 2, Status: evalkit.StatusPassed}
	if _, err := evalkit.WriteTrial(dir, old); err != nil {
		t.Fatal(err)
	}
	if err := evalkit.WriteTextReports(dir, evalkit.Summarize("scripted", []evalkit.TrialResult{old}), nil); err != nil {
		t.Fatal(err)
	}
	if err := startRun(dir, &plan); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "report.txt")); !os.IsNotExist(err) {
		t.Fatalf("previous report should be gone, got %v", err)
	}
	if trials, err := evalkit.LoadTrials(dir); err != nil || len(trials) != 0 {
		t.Fatalf("expected a clean trial directory, got %d trials, err=%v", len(trials), err)
	}
	loaded, err := evalkit.LoadPlan(dir)
	if err != nil || loaded == nil || loaded.RunID == "" || loaded.RunID == old.RunID {
		t.Fatalf("expected a distinct plan, got %+v, err=%v", loaded, err)
	}
	// A reader may already have loaded the previous run's second trial.
	current := evalkit.TrialResult{RunID: plan.RunID, Case: spec, Model: "scripted", Trial: 1, Status: evalkit.StatusFailed}
	got := evalkit.Reconcile(loaded, []evalkit.TrialResult{current, old})
	if len(got) != 2 || got[0].Status != evalkit.StatusFailed ||
		got[1].Status != evalkit.StatusMissing || got[1].RunID != plan.RunID {
		t.Fatalf("unexpected reconciled trials: %+v", got)
	}
}

func TestValidateMainlineRejectsUnknown(t *testing.T) {
	specs := []evalkit.CaseSpec{
		{ID: "a", Mainline: "tool_use"},
		{ID: "b", Mainline: "memory"},
	}
	if err := validateMainline(specs, "tool_use"); err != nil {
		t.Fatalf("known mainline failed: %v", err)
	}
	if err := validateMainline(specs, ""); err != nil {
		t.Fatalf("empty mainline failed: %v", err)
	}
	if err := validateMainline(specs, "typo_cat"); err == nil {
		t.Fatal("unknown mainline must return an error")
	}
}

func TestSelectSummarizeTrialsUsesPlanModel(t *testing.T) {
	spec := evalkit.CaseSpec{ID: "planned", Mainline: evalkit.MainlineTool, Layer: evalkit.LayerBehavior}
	plan := &evalkit.Plan{
		Model: "model-a",
		Cases: []evalkit.PlanCase{{Case: spec, Trials: []int{1}}},
	}
	trials := []evalkit.TrialResult{
		{Case: spec, Model: "model-a", Trial: 1, Status: evalkit.StatusFailed},
	}
	selected, model, err := selectSummarizeTrials(plan, "model-b", trials)
	if err != nil {
		t.Fatal(err)
	}
	if model != "model-a" {
		t.Fatalf("model = %q, want the plan's model", model)
	}
	if len(selected) != 1 || selected[0].Status != evalkit.StatusFailed {
		t.Fatalf("selected = %+v, want the recorded failure", selected)
	}
}

func TestSelectSummarizeTrialsPrefersCurrentModel(t *testing.T) {
	spec := evalkit.CaseSpec{ID: "unplanned", Mainline: evalkit.MainlineTool, Layer: evalkit.LayerBehavior}
	trials := []evalkit.TrialResult{
		{Case: spec, Model: "", Trial: 1, Status: evalkit.StatusPassed},
		{Case: spec, Model: "model-a", Trial: 1, Status: evalkit.StatusFailed},
	}
	selected, model, err := selectSummarizeTrials(nil, "", trials)
	if err != nil {
		t.Fatal(err)
	}
	if model != "model-a" {
		t.Fatalf("model = %q, want model-a", model)
	}
	if len(selected) != 1 || selected[0].Status != evalkit.StatusFailed {
		t.Fatalf("selected = %+v, want the current model's failure", selected)
	}
}

func TestSelectSummarizeTrialsMixedLayersWithoutPlan(t *testing.T) {
	contractSpec := evalkit.CaseSpec{ID: "c-case", Mainline: evalkit.MainlineContext, Layer: evalkit.LayerContract}
	behaviorSpec := evalkit.CaseSpec{ID: "b-case", Mainline: evalkit.MainlineContext, Layer: evalkit.LayerBehavior}
	trials := []evalkit.TrialResult{
		{Case: contractSpec, Model: "scripted", Trial: 1, Status: evalkit.StatusPassed},
		{Case: behaviorSpec, Model: "model-a", Trial: 1, Status: evalkit.StatusPassed},
		{Case: behaviorSpec, Model: "model-b", Trial: 1, Status: evalkit.StatusFailed},
	}
	if _, _, err := selectSummarizeTrials(nil, "", trials); err == nil {
		t.Fatal("multiple live models without --model must fail")
	}
	selected, model, err := selectSummarizeTrials(nil, "model-b", trials)
	if err != nil {
		t.Fatalf("selectSummarizeTrials(nil, model-b) error = %v", err)
	}
	if len(selected) != 2 {
		t.Fatalf("selected = %d, want 2: %+v", len(selected), selected)
	}
	report := evalkit.Summarize(model, selected)
	if report.Model != "mixed" || report.PlannedTrials != 2 || report.StatusCounts[evalkit.StatusFailed] != 1 {
		t.Fatalf("unexpected mixed report: model=%q planned=%d counts=%+v",
			report.Model, report.PlannedTrials, report.StatusCounts)
	}
}

func TestEvaluateGateChecksFailedAndCapabilitySkips(t *testing.T) {
	okReport := evalkit.SuiteReport{
		Coverage:     1,
		StatusCounts: map[evalkit.Status]int{evalkit.StatusPassed: 2},
	}
	if err := evaluateGate(okReport, nil, false); err != nil {
		t.Fatalf("passing report failed gate: %v", err)
	}

	failReport := evalkit.SuiteReport{
		Coverage:     1,
		StatusCounts: map[evalkit.Status]int{evalkit.StatusPassed: 1, evalkit.StatusFailed: 1},
	}
	if err := evaluateGate(failReport, nil, false); err == nil {
		t.Fatal("failed trial must fail gate even when runErr is nil")
	}

	skipReport := evalkit.SuiteReport{
		Coverage:     1,
		StatusCounts: map[evalkit.Status]int{evalkit.StatusSkippedCapability: 1},
	}
	if err := evaluateGate(skipReport, nil, false); err == nil {
		t.Fatal("capability skip must fail gate unless allowCapSkip=true")
	}
	if err := evaluateGate(skipReport, nil, true); err != nil {
		t.Fatalf("allowCapSkip=true should pass: %v", err)
	}
}

func TestResolveRaceFlag(t *testing.T) {
	contractOnly := []evalkit.CaseSpec{{ID: "c1", Layer: evalkit.LayerContract}}
	behaviorOnly := []evalkit.CaseSpec{{ID: "b1", Layer: evalkit.LayerBehavior}}
	mixed := append(append([]evalkit.CaseSpec{}, contractOnly...), behaviorOnly...)

	if !resolveRaceFlag(false, false, contractOnly) {
		t.Fatal("contract runs should enable -race by default")
	}
	if resolveRaceFlag(false, false, behaviorOnly) {
		t.Fatal("behavior-only runs should not enable -race by default")
	}
	if !resolveRaceFlag(false, false, mixed) {
		t.Fatal("mixed runs containing contract cases should enable -race by default")
	}
	if resolveRaceFlag(true, false, contractOnly) {
		t.Fatal("explicit --race=false must disable -race")
	}
	if !resolveRaceFlag(true, true, behaviorOnly) {
		t.Fatal("explicit --race=true must enable -race")
	}
}

func TestBuildGoTestArgsRaceFlag(t *testing.T) {
	withRace := buildGoTestArgs(5*time.Minute, true, true)
	if !slices.Contains(withRace, "-race") {
		t.Fatalf("expected -race in args: %v", withRace)
	}
	withoutRace := buildGoTestArgs(5*time.Minute, false, false)
	if slices.Contains(withoutRace, "-race") {
		t.Fatalf("unexpected -race in args: %v", withoutRace)
	}
}
