//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// PlanFileName records the selected cases and trial numbers before a live run.
const PlanFileName = "plan.json"

// Plan is the immutable execution plan for one quickeval invocation.
type Plan struct {
	SchemaVersion int        `json:"schemaVersion"`
	RunID         string     `json:"runID,omitempty"` // Set by quickeval for each new execution.
	GeneratedAt   time.Time  `json:"generatedAt"`
	Model         string     `json:"model"`
	Runs          int        `json:"runs"`
	Cases         []PlanCase `json:"cases"`
}

// PlanCase is one selected case and its planned trial numbers.
type PlanCase struct {
	Case   CaseSpec `json:"case"`
	Trials []int    `json:"trials"`
}

// BuildPlan creates a plan from the discovered catalog. Duplicate or empty
// case IDs return an error instead of being silently dropped.
func BuildPlan(specs []CaseSpec, runs int, model string) (Plan, error) {
	if runs < 1 {
		runs = 1
	}
	seen := make(map[string]struct{}, len(specs))
	plan := Plan{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC(),
		Model:         model,
		Runs:          runs,
	}
	for _, spec := range specs {
		if spec.ID == "" {
			return Plan{}, fmt.Errorf("catalog contains a case with empty ID")
		}
		if _, ok := seen[spec.ID]; ok {
			return Plan{}, fmt.Errorf("duplicate case ID %q in catalog", spec.ID)
		}
		seen[spec.ID] = struct{}{}
		trials := make([]int, 0, runs)
		for i := 1; i <= runs; i++ {
			trials = append(trials, i)
		}
		plan.Cases = append(plan.Cases, PlanCase{Case: spec, Trials: trials})
	}
	sort.SliceStable(plan.Cases, func(i, j int) bool { return plan.Cases[i].Case.ID < plan.Cases[j].Case.ID })
	return plan, nil
}

// WritePlan atomically writes plan.json.
func WritePlan(outDir string, plan Plan) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(outDir, PlanFileName)
	f, err := os.CreateTemp(outDir, ".plan-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// LoadPlan reads plan.json.
func LoadPlan(outDir string) (*Plan, error) {
	data, err := os.ReadFile(filepath.Join(outDir, PlanFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var plan Plan
	if err := json.Unmarshal(data, &plan); err != nil {
		return nil, fmt.Errorf("decode plan: %w", err)
	}
	return &plan, nil
}

// Reconcile returns one TrialResult per planned case/trial. Results must match
// the plan's run ID, case, trial number, and model. Plans without a run ID
// match only untagged results. Unrecorded trials become StatusMissing.
func Reconcile(plan *Plan, trials []TrialResult) []TrialResult {
	if plan == nil {
		return trials
	}
	type key struct {
		id    string
		trial int
	}
	existing := make(map[key][]TrialResult, len(trials))
	for _, tr := range trials {
		if tr.RunID != plan.RunID {
			continue
		}
		k := key{tr.Case.ID, tr.Trial}
		existing[k] = append(existing[k], tr)
	}
	reconciled := make([]TrialResult, 0, len(plan.Cases))
	for _, planned := range plan.Cases {
		expectedModel := plan.Model
		if planned.Case.IsContract() {
			expectedModel = "scripted"
		}
		for _, trial := range planned.Trials {
			k := key{planned.Case.ID, trial}
			matched := matchPlannedTrial(existing[k], expectedModel)
			if matched == nil {
				now := time.Now().UTC()
				reconciled = append(reconciled, TrialResult{
					SchemaVersion:   1,
					RunID:           plan.RunID,
					Case:            planned.Case,
					Model:           expectedModel,
					FrameworkCommit: os.Getenv("QUICKEVAL_FRAMEWORK_COMMIT"),
					Trial:           trial,
					Status:          StatusMissing,
					ErrorMessage:    "planned trial artifact is missing or belongs to another run or model",
					Assertions:      nil,
					Trace:           TraceSnapshot{TrajectoryComplete: false},
					StartedAt:       now,
					EndedAt:         now,
				})
				continue
			}
			reconciled = append(reconciled, *matched)
			delete(existing, k)
		}
	}
	sort.SliceStable(reconciled, func(i, j int) bool {
		if reconciled[i].Case.ID != reconciled[j].Case.ID {
			return reconciled[i].Case.ID < reconciled[j].Case.ID
		}
		return reconciled[i].Trial < reconciled[j].Trial
	})
	return reconciled
}

// matchPlannedTrial picks the artifact for one planned trial. An exact model
// match always wins so a stale artifact cannot shadow the current run. Legacy
// artifacts without a model marker are accepted only when they can be assigned
// unambiguously.
func matchPlannedTrial(candidates []TrialResult, expectedModel string) *TrialResult {
	if expectedModel != "" {
		for i := range candidates {
			if candidates[i].Model == expectedModel {
				return &candidates[i]
			}
		}
	}
	var legacy []*TrialResult
	for i := range candidates {
		if candidates[i].Model == "" {
			legacy = append(legacy, &candidates[i])
		}
	}
	if len(legacy) == 1 {
		return legacy[0]
	}
	if expectedModel == "" && len(candidates) == 1 && len(legacy) == 0 {
		return &candidates[0]
	}
	return nil
}

// SelectTrials chooses one artifact per case/trial when summarizing a directory
// without a plan. Contract trials always match the "scripted" model, while
// behavior trials match the target live model (matching Reconcile). Multiple
// live models in one directory are ambiguous and must be resolved with an
// explicit --model; legacy unlabelled artifacts are used only as the unique
// fallback for a case/trial.
func SelectTrials(trials []TrialResult, model string) ([]TrialResult, error) {
	if model == "" {
		models := make(map[string]struct{})
		for _, tr := range trials {
			if tr.Case.IsContract() {
				continue
			}
			if tr.Model != "" {
				models[tr.Model] = struct{}{}
			}
		}
		if len(models) > 1 {
			names := make([]string, 0, len(models))
			for name := range models {
				names = append(names, name)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("trials contain multiple models (%s); pass --model to select one", strings.Join(names, ", "))
		}
		// A single live model is the target even when a stale legacy artifact
		// without a model marker is present next to it.
		for name := range models {
			model = name
		}
	}

	type key struct {
		id    string
		trial int
	}
	grouped := make(map[key][]TrialResult)
	var keys []key
	for _, tr := range trials {
		k := key{tr.Case.ID, tr.Trial}
		if _, ok := grouped[k]; !ok {
			keys = append(keys, k)
		}
		grouped[k] = append(grouped[k], tr)
	}
	selected := make([]TrialResult, 0, len(keys))
	var conflicts []string
	for _, k := range keys {
		candidates := grouped[k]
		var exact []*TrialResult
		for i := range candidates {
			expected := model
			if candidates[i].Case.IsContract() {
				expected = "scripted"
			}
			if expected != "" {
				if candidates[i].Model == expected {
					exact = append(exact, &candidates[i])
				}
			} else if len(candidates) == 1 {
				exact = append(exact, &candidates[i])
			}
		}
		switch {
		case len(exact) == 1:
			selected = append(selected, *exact[0])
		case len(exact) > 1:
			conflicts = append(conflicts, fmt.Sprintf("%s#%d: %d matching artifacts", k.id, k.trial, len(exact)))
		default:
			var legacy []*TrialResult
			for i := range candidates {
				if candidates[i].Model == "" {
					legacy = append(legacy, &candidates[i])
				}
			}
			if len(legacy) == 1 {
				selected = append(selected, *legacy[0])
			} else {
				conflicts = append(conflicts, fmt.Sprintf("%s#%d: no unambiguous artifact", k.id, k.trial))
			}
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return nil, fmt.Errorf("ambiguous trial artifacts: %s", strings.Join(conflicts, "; "))
	}
	sort.SliceStable(selected, func(i, j int) bool {
		if selected[i].Case.ID != selected[j].Case.ID {
			return selected[i].Case.ID < selected[j].Case.ID
		}
		return selected[i].Trial < selected[j].Trial
	})
	return selected, nil
}
