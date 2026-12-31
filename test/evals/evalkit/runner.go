//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/evaluation"
	evalresultinmemory "trpc.group/trpc-go/trpc-agent-go/evaluation/evalresult/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	evalsetinmemory "trpc.group/trpc-go/trpc-agent-go/evaluation/evalset/inmemory"
	metricinmemory "trpc.group/trpc-go/trpc-agent-go/evaluation/metric/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/service"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// RunCase executes one procedural case according to the process configuration.
//
// In list mode it only records the spec and returns without touching a model.
// In live mode it fails fast when credentials are missing, classifies
// AssertionError and recorded runtime assertions as StatusFailed (never
// StatusInfraError), and atomically records every trial before calling t.Errorf.
func RunCase(t *testing.T, spec CaseSpec, fn CaseFunc, checks ...Check) {
	t.Helper()

	cfg, timeout, ok := prepareCaseRun(t, spec)
	if !ok {
		return
	}
	for trial := 1; trial <= cfg.Runs; trial++ {
		trial := trial
		var recorded TrialResult
		var hasRecorded bool
		passed := t.Run(fmt.Sprintf("trial-%d", trial), func(t *testing.T) {
			t.Helper()
			recorded, hasRecorded = runProceduralTrial(t, cfg, spec, trial, timeout, fn, checks)
		})
		recordPostSubtestFailure(t, cfg.OutDir, spec.ID, passed, hasRecorded, recorded)
	}
}

// RunEvalCase executes a standard single- or multi-turn dialog case through
// the repository's official evaluation.New + evaluator.Evaluate API, attaching
// evalkit.Collector via BeforeInferenceCase so both RunEvalCase and RunCase
// produce identical TrialResult metrics (Correctness, Step Ratio, Tool Call
// Ratio, Solve Rate, pass@k, pass^k).
//
// The setup function runs BEFORE the Solve Rate timer starts so fixture
// preparation (such as RAG indexing) does not inflate CaseDurationS.
func RunEvalCase(t *testing.T, spec CaseSpec, setup EvalCaseSetup, checks ...Check) {
	t.Helper()

	cfg, timeout, ok := prepareCaseRun(t, spec)
	if !ok {
		return
	}
	for trial := 1; trial <= cfg.Runs; trial++ {
		trial := trial
		var recorded TrialResult
		var hasRecorded bool
		passed := t.Run(fmt.Sprintf("trial-%d", trial), func(t *testing.T) {
			t.Helper()
			recorded, hasRecorded = runOfficialEvalTrial(t, cfg, spec, trial, timeout, setup, checks)
		})
		recordPostSubtestFailure(t, cfg.OutDir, spec.ID, passed, hasRecorded, recorded)
	}
}

// recordPostSubtestFailure downgrades a recorded pass to StatusFailed when Go's
// testing harness fails the subtest after case assertions completed (for
// example, when -race detects a data race or a t.Cleanup hook fails).
func recordPostSubtestFailure(t *testing.T, outDir, caseID string, subtestPassed, hasRecorded bool, tr TrialResult) {
	t.Helper()
	if subtestPassed || !hasRecorded || tr.Status != StatusPassed {
		return
	}
	tr.Status = StatusFailed
	tr.ErrorMessage = "subtest failed after assertions (e.g. data race or cleanup failure)"
	tr.Assertions = append(tr.Assertions, AssertionResult{
		Name:     "test_harness_clean",
		Passed:   false,
		Expected: "subtest completes with no data race or cleanup failure",
		Actual:   "subtest failed",
		Message:  "Go test harness failed the subtest after case assertions passed",
	})
	if _, err := WriteTrial(outDir, tr); err != nil {
		t.Fatalf("update failed trial %s: %v", caseID, err)
	}
}

func prepareCaseRun(t *testing.T, spec CaseSpec) (*Config, time.Duration, bool) {
	t.Helper()

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("live evaluation configuration: %v", err)
	}
	if cfg.List {
		if cfg.Matches(spec) {
			if err := AppendCatalog(cfg.OutDir, spec); err != nil {
				t.Fatalf("append case catalog: %v", err)
			}
		}
		return nil, 0, false
	}
	if !cfg.Matches(spec) {
		t.Skipf("case %s filtered out", spec.ID)
		return nil, 0, false
	}
	// Capability skips are decided before credentials: a case that will not run
	// must not be reported as a missing-credential failure.
	if spec.RequiredCapability != "" && !cfg.HasCapability(spec.RequiredCapability) {
		if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
			t.Fatalf("create output directory: %v", err)
		}
		for trial := 1; trial <= cfg.Runs; trial++ {
			now := time.Now()
			tr := TrialResult{
				SchemaVersion:   1,
				RunID:           os.Getenv("QUICKEVAL_RUN_ID"),
				Case:            spec,
				Model:           trialModel(cfg, spec),
				ModelParams:     modelParams(cfg, spec, nil),
				FrameworkCommit: os.Getenv("QUICKEVAL_FRAMEWORK_COMMIT"),
				Trial:           trial,
				Status:          StatusSkippedCapability,
				ErrorMessage:    "required capability not declared: " + spec.RequiredCapability,
				Trace:           TraceSnapshot{TrajectoryComplete: false},
				StartedAt:       now,
				EndedAt:         now,
			}
			if _, err := WriteTrial(cfg.OutDir, tr); err != nil {
				t.Fatalf("write skipped trial: %v", err)
			}
		}
		t.Skipf("required capability %q is not declared", spec.RequiredCapability)
		return nil, 0, false
	}
	// Contract cases drive scripted models and must run without credentials.
	if !spec.IsContract() {
		if err := cfg.ValidateLive(); err != nil {
			t.Fatalf("live evaluation configuration: %v", err)
		}
	}
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		t.Fatalf("create output directory: %v", err)
	}

	timeout := cfg.CaseTimeout
	if spec.Timeout != "" {
		d, err := time.ParseDuration(spec.Timeout)
		if err != nil || d <= 0 {
			t.Fatalf("case %s has invalid timeout %q", spec.ID, spec.Timeout)
		}
		timeout = d
	}
	return cfg, timeout, true
}

func runProceduralTrial(
	t *testing.T,
	cfg *Config,
	spec CaseSpec,
	trial int,
	timeout time.Duration,
	fn CaseFunc,
	checks []Check,
) (TrialResult, bool) {
	t.Helper()
	collector, err := NewCollector(spec.ID)
	if err != nil {
		t.Fatalf("create collector: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	caseCtx := &CaseContext{Collector: collector, Trial: trial, Spec: spec, Ctx: ctx}
	started := time.Now()
	var runErr error
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				runErr = Failf("panic:case", "%v", recovered)
			}
		}()
		runErr = fn(t, ctx, caseCtx)
	}()
	ended := time.Now()

	snapshot := collector.Snapshot()
	if caseCtx.merged != nil {
		snapshot = *caseCtx.merged
	}
	snapshot.CaseDurationS = ended.Sub(started).Seconds()
	return finalizeAndRecordTrial(ctx, t, cfg, spec, trial, started, ended, runErr, caseCtx.assertions, snapshot, checks), true
}

func runOfficialEvalTrial(
	t *testing.T,
	cfg *Config,
	spec CaseSpec,
	trial int,
	timeout time.Duration,
	setup EvalCaseSetup,
	checks []Check,
) (TrialResult, bool) {
	t.Helper()
	collector, err := NewCollector(spec.ID)
	if err != nil {
		t.Fatalf("create collector: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Run fixture preparation before starting the Solve Rate timer.
	plan, setupErr := safeSetup(t, ctx, trial, setup)
	if setupErr != nil {
		now := time.Now()
		cleanupErr := safeCleanup(plan)
		if cleanupErr != nil {
			setupErr = fmt.Errorf("%v; cleanup: %v", setupErr, cleanupErr)
		}
		return finalizeAndRecordTrial(ctx, t, cfg, spec, trial, now, now, setupErr, nil, collector.Snapshot(), nil), true
	}
	if plan == nil || plan.Runner == nil || len(plan.Prompts) == 0 {
		now := time.Now()
		cleanupErr := safeCleanup(plan)
		runErr := fmt.Errorf("invalid eval plan for %s", spec.ID)
		if cleanupErr != nil {
			runErr = fmt.Errorf("%v; cleanup: %v", runErr, cleanupErr)
		}
		return finalizeAndRecordTrial(ctx, t, cfg, spec, trial, now, now, runErr, nil, collector.Snapshot(), nil), true
	}
	if plan.CaptureRequests {
		collector.CaptureRequests(true)
	}

	appName := plan.AppName
	if appName == "" {
		appName = "quickeval-" + sanitizeName(spec.ID)
	}
	userID := plan.UserID
	if userID == "" {
		userID = "quickeval-user"
	}

	started := time.Now()
	var (
		outcome *EvalOutcome
		runErr  error
	)
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				runErr = Failf("panic:case", "%v", recovered)
			}
		}()
		outcome, runErr = executeOfficialEvaluation(ctx, spec, appName, userID, plan, collector)
	}()

	snapshot := collector.Snapshot()
	// The official evaluation result is authoritative for the final answer.
	// The collector can still see an answer the evaluation layer failed to
	// deliver; tool and trajectory evidence stays collector-based.
	applyEvaluationFinalAnswer(&snapshot, outcome)
	// Merge evaluation's authoritative InferenceStats when Collector observed
	// fewer tokens (e.g. fast-path Graph LLM nodes).
	if outcome != nil && outcome.EvalResult != nil && outcome.EvalResult.InferenceStats != nil {
		stats := outcome.EvalResult.InferenceStats
		if stats.TokenUsage != nil && stats.TokenUsage.TotalTokens > snapshot.TotalTokens {
			snapshot.InputTokens = stats.TokenUsage.PromptTokens
			snapshot.OutputTokens = stats.TokenUsage.CompletionTokens
			snapshot.CachedTokens = stats.TokenUsage.PromptTokensDetails.CachedTokens
			snapshot.ReasoningTokens = stats.TokenUsage.CompletionTokensDetails.ReasoningTokens
			snapshot.TotalTokens = stats.TokenUsage.TotalTokens
		}
		if stats.Duration > 0 && snapshot.InferenceDurationS == 0 {
			snapshot.InferenceDurationS = stats.Duration.Seconds()
		}
	}

	var runtimeAssertions []AssertionResult
	if runErr == nil {
		// A standard dialog entry knows its turn count. Do not require every
		// case to restate ExpectedRuns just to detect a skipped invocation.
		if len(snapshot.Runs) != len(plan.Prompts) {
			runErr = Failf("run_count", "expected %d runner run(s) for %d prompt(s), observed %d",
				len(plan.Prompts), len(plan.Prompts), len(snapshot.Runs))
		}
	}
	if runErr == nil && plan.PostCheck != nil {
		runtimeAssertions = append(runtimeAssertions, safePostCheck(ctx, plan, &snapshot, outcome)...)
	}
	ended := time.Now()
	snapshot.CaseDurationS = ended.Sub(started).Seconds()

	// Cleanup runs inside the per-trial boundary and before the trial artifact
	// is written, so a cleanup panic is reported as the trial's failure.
	if cleanupErr := safeCleanup(plan); cleanupErr != nil && runErr == nil {
		runErr = cleanupErr
	}

	return finalizeAndRecordTrial(ctx, t, cfg, spec, trial, started, ended, runErr, runtimeAssertions, snapshot, checks), true
}

// applyEvaluationFinalAnswer replaces the collector-observed answer with the
// answer the official evaluation API actually received. If evaluation saw no
// answer, the snapshot is cleared so answer assertions fail instead of passing
// on internal collector evidence.
func applyEvaluationFinalAnswer(snapshot *TraceSnapshot, outcome *EvalOutcome) {
	if snapshot == nil || outcome == nil || outcome.EvalResult == nil {
		return
	}
	answer, found := evaluationFinalAnswer(outcome.EvalResult)
	if !found {
		// The official evaluation API never observed an answer. Keep the
		// collector from smuggling its own evidence into answer assertions.
		snapshot.FinalAnswer = ""
		return
	}
	snapshot.FinalAnswer = answer
}

func evaluationFinalAnswer(result *evaluation.EvaluationResult) (string, bool) {
	if result == nil {
		return "", false
	}
	var last *model.Message
	found := false
	for _, evalCase := range result.EvalCases {
		if evalCase == nil {
			continue
		}
		for _, details := range evalCase.RunDetails {
			if details == nil || details.Inference == nil {
				continue
			}
			for _, invocation := range details.Inference.Inferences {
				if invocation == nil {
					continue
				}
				found = true
				last = invocation.FinalResponse
			}
		}
	}
	if !found {
		return "", false
	}
	if last == nil || !isAnswerRole(last.Role) {
		return "", true
	}
	return strings.TrimSpace(last.Content), true
}

func executeOfficialEvaluation(
	ctx context.Context,
	spec CaseSpec,
	appName, userID string,
	plan *EvalCasePlan,
	collector *Collector,
) (*EvalOutcome, error) {
	evalSetID := sanitizeName(spec.ID)
	caseID := spec.ID

	evalSetMgr := evalsetinmemory.New()
	if _, err := evalSetMgr.Create(ctx, appName, evalSetID); err != nil {
		return nil, fmt.Errorf("create eval set: %w", err)
	}
	invocations := make([]*evalset.Invocation, 0, len(plan.Prompts))
	for i, prompt := range plan.Prompts {
		invocations = append(invocations, &evalset.Invocation{
			InvocationID: fmt.Sprintf("%s-turn-%d", caseID, i+1),
			UserContent: &model.Message{
				Role:    model.RoleUser,
				Content: prompt,
			},
		})
	}
	if err := evalSetMgr.AddCase(ctx, appName, evalSetID, &evalset.EvalCase{
		EvalID: caseID,
		SessionInput: &evalset.SessionInput{
			AppName: appName,
			UserID:  userID,
			State:   plan.InitialState,
		},
		Conversation: invocations,
	}); err != nil {
		return nil, fmt.Errorf("add eval case: %w", err)
	}

	var capturedSessionID string
	callbacks := service.NewCallbacks().RegisterBeforeInferenceCase(
		"quickeval-collector",
		func(cbCtx context.Context, args *service.BeforeInferenceCaseArgs) (*service.BeforeInferenceCaseResult, error) {
			capturedSessionID = args.SessionID
			if plan.OnBeforeCase != nil {
				if err := plan.OnBeforeCase(cbCtx, args.SessionID); err != nil {
					return nil, err
				}
			}
			args.RunOptions = append(args.RunOptions, plan.RunOptions...)
			args.RunOptions = append(args.RunOptions, collector.RunOptions()...)
			return nil, nil
		},
	)

	evaluator, err := evaluation.New(
		appName,
		plan.Runner,
		evaluation.WithEvalSetManager(evalSetMgr),
		evaluation.WithMetricManager(metricinmemory.New()),
		evaluation.WithEvalResultManager(evalresultinmemory.New()),
		evaluation.WithAdditionalCallbacks(callbacks),
	)
	if err != nil {
		return nil, fmt.Errorf("create evaluator: %w", err)
	}
	defer func() { _ = evaluator.Close() }()

	evalRes, err := evaluator.Evaluate(
		ctx,
		evalSetID,
		evaluation.WithEvalCaseIDs(caseID),
		evaluation.WithNumRuns(1),
		evaluation.WithRunDetailsEnabled(true),
	)
	if err != nil {
		return nil, fmt.Errorf("evaluate: %w", err)
	}
	outcome := &EvalOutcome{
		AppName:    appName,
		UserID:     userID,
		SessionID:  capturedSessionID,
		EvalResult: evalRes,
	}
	// Surface inference-level errors recorded inside RunDetails rather than
	// letting them masquerade as normal completions.
	if evalRes != nil {
		for _, c := range evalRes.EvalCases {
			for _, rd := range c.RunDetails {
				if rd != nil && rd.Inference != nil {
					if outcome.SessionID == "" && rd.Inference.SessionID != "" {
						outcome.SessionID = rd.Inference.SessionID
					}
					if rd.Inference.ErrorMessage != "" {
						// The evaluation service stringifies inference errors.
						// Keep the trial context error chain when the failure is
						// our own deadline/cancellation, so finalize can
						// classify it as timeout instead of infra_error.
						if ctxErr := ctx.Err(); ctxErr != nil {
							return outcome, ctxErr
						}
						return outcome, fmt.Errorf("inference error: %s", rd.Inference.ErrorMessage)
					}
				}
			}
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return outcome, ctxErr
	}
	return outcome, nil
}

// evaluateTrial derives the terminal status of one trial. The trial deadline
// is authoritative, so a recovered runtime error or a stalled stream cannot
// turn into a pass just because the channel eventually closed.
func evaluateTrial(
	ctx context.Context,
	spec CaseSpec,
	runErr error,
	runtimeAssertions []AssertionResult,
	snapshot *TraceSnapshot,
	checks []Check,
) (Status, string, []AssertionResult) {
	if snapshot == nil {
		snapshot = &TraceSnapshot{}
	}
	status := StatusPassed
	var errMessage string
	var assertions []AssertionResult

	ctxErr := ctx.Err()
	switch {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		status = StatusTimeout
		assertions = append(assertions, runtimeAssertions...)
		errMessage = "trial deadline exceeded: " + ctxErr.Error()
	case runErr != nil:
		var assertErr *AssertionError
		if errors.As(runErr, &assertErr) {
			status = StatusFailed
			assertions = append(assertions, runtimeAssertions...)
			assertions = append(assertions, assertErr.Assertion)
			errMessage = failedAssertionMessage(assertions)
		} else {
			status = StatusInfraError
			if errors.Is(runErr, context.DeadlineExceeded) {
				status = StatusTimeout
			}
			assertions = append(assertions, runtimeAssertions...)
			errMessage = runErr.Error()
		}
	default:
		assertions = append(assertions, terminalAssertions(spec, snapshot)...)
		assertions = append(assertions, runtimeAssertions...)
		for _, check := range checks {
			assertions = append(assertions, safeCheck(check, snapshot)...)
		}
		if !AllPassed(assertions) {
			status = StatusFailed
			errMessage = failedAssertionMessage(assertions)
		}
		if snapshot.CallerDrainErr != "" {
			status = StatusTimeout
			errMessage = "caller stream did not close before the trial ended: " + snapshot.CallerDrainErr
		}
	}
	if status == StatusPassed && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		status = StatusTimeout
		errMessage = "trial deadline exceeded: " + context.DeadlineExceeded.Error()
	}
	return status, errMessage, assertions
}

func finalizeAndRecordTrial(
	ctx context.Context,
	t *testing.T,
	cfg *Config,
	spec CaseSpec,
	trial int,
	started, ended time.Time,
	runErr error,
	runtimeAssertions []AssertionResult,
	snapshot TraceSnapshot,
	checks []Check,
) TrialResult {
	t.Helper()

	status, errMessage, assertions := evaluateTrial(ctx, spec, runErr, runtimeAssertions, &snapshot, checks)

	tr := TrialResult{
		SchemaVersion:   1,
		RunID:           os.Getenv("QUICKEVAL_RUN_ID"),
		Case:            spec,
		Model:           trialModel(cfg, spec),
		ModelParams:     modelParams(cfg, spec, &snapshot),
		FrameworkCommit: os.Getenv("QUICKEVAL_FRAMEWORK_COMMIT"),
		Trial:           trial,
		Status:          status,
		ErrorMessage:    errMessage,
		Assertions:      assertions,
		Trace:           snapshot,
		StartedAt:       started,
		EndedAt:         ended,
	}
	if _, err := WriteTrial(cfg.OutDir, tr); err != nil {
		t.Fatalf("write trial %s: %v", spec.ID, err)
	}
	if status != StatusPassed {
		t.Errorf("%s trial %d: %s: %s", spec.ID, trial, status, errMessage)
	}
	return tr
}

func trialModel(cfg *Config, spec CaseSpec) string {
	if spec.IsContract() {
		return "scripted"
	}
	if cfg == nil {
		return ""
	}
	return cfg.Model
}

func modelParams(cfg *Config, spec CaseSpec, snapshot *TraceSnapshot) ModelParams {
	temperature := cfg.Temperature
	if spec.Temperature != nil {
		temperature = *spec.Temperature
	}
	maxTokens := cfg.MaxTokens
	if spec.MaxTokens != nil {
		maxTokens = *spec.MaxTokens
	}
	params := ModelParams{Temperature: temperature, MaxTokens: maxTokens}
	if snapshot != nil && snapshot.StreamObserved {
		stream := snapshot.Stream
		params.Stream = &stream
	}
	return params
}

// terminalAssertions checks the caller-observed end state and, when the case
// expects a clean finish, that every tool call was closed.
//
// Multi-run cases declare per-run expectations with AssertRunTerminal, so the
// case-level terminal assertion is skipped when several runs were merged and no
// explicit expectation was declared.
func terminalAssertions(spec CaseSpec, s *TraceSnapshot) []AssertionResult {
	var out []AssertionResult
	if spec.EffectiveTerminal() == TerminalNone {
		out = append(out, AssertionResult{
			Name:     "run_count",
			Passed:   len(s.Runs) == 0,
			Expected: 0,
			Actual:   len(s.Runs),
			Message:  "a run that fails synchronously must not start",
		})
		return append(out, AssertionResult{
			Name:     "terminal_state",
			Passed:   len(s.Runs) == 0 && s.Terminal == TerminalIncomplete && s.CompletionCount == 0,
			Expected: "run never started",
			Actual:   s.Terminal,
			Message:  "a run that fails synchronously must not emit a completion",
		})
	}
	if expected, declared := spec.ExpectedRunCount(); declared {
		out = append(out, AssertionResult{
			Name:     "run_count",
			Passed:   len(s.Runs) == expected,
			Expected: expected,
			Actual:   len(s.Runs),
			Message:  "every declared runner.Run must be observed",
		})
	}
	if len(s.Runs) == 0 {
		// Snapshots rebuilt from older artifacts have no per-run records.
		expected := spec.EffectiveTerminal()
		out = append(out, AssertionResult{
			Name:     "terminal_state",
			Passed:   s.Terminal == expected,
			Expected: expected,
			Actual:   s.Terminal,
			Message:  "runner run must end in the declared terminal state",
		})
		if spec.RequiresTrajectory() {
			out = append(out, trajectoryAssertion(s))
		}
		return out
	}
	for i, run := range s.Runs {
		expected := spec.EffectiveTerminal()
		wantTrajectory := spec.RequiresTrajectory()
		declaredTerminal := spec.ExpectTerminal != ""
		if i < len(spec.RunExpectations) {
			override := spec.RunExpectations[i]
			if override.Terminal != "" {
				expected = override.Terminal
				declaredTerminal = true
			}
			if override.TrajectoryComplete != nil {
				wantTrajectory = *override.TrajectoryComplete
			}
		}
		suffix := ""
		if len(s.Runs) > 1 {
			suffix = fmt.Sprintf(":run%d", i)
			if run.Label != "" {
				suffix = ":" + run.Label
			}
		}
		out = append(out, AssertionResult{
			Name:     "terminal_state" + suffix,
			Passed:   run.Terminal == expected,
			Expected: expected,
			Actual:   run.Terminal,
			Message:  "every runner run must end in the declared terminal state",
		})
		if wantTrajectory {
			out = append(out, AssertionResult{
				Name:     "trajectory_complete" + suffix,
				Passed:   run.TrajectoryComplete,
				Expected: true,
				Actual:   run.TrajectoryComplete,
				Message:  "each run must close its trace and all tool results",
			})
		}
		if run.Caller != nil && (expected == TerminalCompleted || declaredTerminal) {
			// What the framework stores only counts if the caller observed the
			// same end state; a timeout/error must not look normal to the user.
			if expected == TerminalCompleted {
				out = append(out, AssertionResult{
					Name:     "caller_completion_count" + suffix,
					Passed:   run.Caller.CompletionCount == 1,
					Expected: 1,
					Actual:   run.Caller.CompletionCount,
					Message:  "a normal run must deliver exactly one completion to the caller",
				})
			}
			out = append(out, AssertionResult{
				Name:     "caller_terminal_state" + suffix,
				Passed:   run.Caller.Terminal == expected,
				Expected: expected,
				Actual:   run.Caller.Terminal,
				Message: fmt.Sprintf(
					"the caller-observed stream must end in %s, matching the framework",
					expected),
			})
		}
	}
	return out
}

func trajectoryAssertion(s *TraceSnapshot) AssertionResult {
	return AssertionResult{
		Name:     "trajectory_complete",
		Passed:   s.TrajectoryComplete,
		Expected: true,
		Actual:   s.TrajectoryComplete,
		Message:  "execution trace must be complete and all tool results closed",
	}
}

// safeSetup converts a panic in fixture setup into a failed assertion so one
// broken case cannot abort the whole run.
func safeSetup(t *testing.T, ctx context.Context, trial int, setup EvalCaseSetup) (plan *EvalCasePlan, err error) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			plan, err = nil, Failf("panic:setup", "%v", recovered)
		}
	}()
	return setup(t, ctx, trial)
}

// safeCleanup converts a panic in trial cleanup into a failed assertion.
func safeCleanup(plan *EvalCasePlan) (err error) {
	if plan == nil || plan.Cleanup == nil {
		return nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = Failf("panic:cleanup", "%v", recovered)
		}
	}()
	plan.Cleanup()
	return nil
}

// safePostCheck converts a panic in a case post-check into a failed assertion.
func safePostCheck(
	ctx context.Context,
	plan *EvalCasePlan,
	snap *TraceSnapshot,
	outcome *EvalOutcome,
) (results []AssertionResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			results = append(results, AssertionResult{
				Name:    "panic:post_check",
				Passed:  false,
				Message: fmt.Sprintf("%v", recovered),
			})
		}
	}()
	return plan.PostCheck(ctx, snap, outcome)
}

// safeCheck converts a panic in a shared Check into a failed assertion.
func safeCheck(check Check, snap *TraceSnapshot) (results []AssertionResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			results = append(results, AssertionResult{
				Name:    "panic:check",
				Passed:  false,
				Message: fmt.Sprintf("%v", recovered),
			})
		}
	}()
	return check(snap)
}

func failedAssertionMessage(assertions []AssertionResult) string {
	var failed []string
	for _, assertion := range assertions {
		if assertion.Passed {
			continue
		}
		failed = append(failed, fmt.Sprintf("%s (%s)", assertion.Name, assertion.Message))
	}
	return "failed assertions: " + strings.Join(failed, "; ")
}
