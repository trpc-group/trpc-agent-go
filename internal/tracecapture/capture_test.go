//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package tracecapture

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	atrace "trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestCapture_TracksFanOutJoinAndNestedInvocationPredecessors(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	s1 := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		AgentName:    "assistant",
		Branch:       "assistant",
		NodeID:       "assistant/start",
		StartedAt:    startedAt,
		Input:        &atrace.Snapshot{Text: "start input"},
	})
	capture.FinishStep(s1, &atrace.Snapshot{Text: "start output"}, "", startedAt.Add(time.Second))
	s2 := capture.StartStep(StartStepInput{
		InvocationID:       "root-inv",
		AgentName:          "assistant",
		Branch:             "assistant",
		NodeID:             "assistant/branch-a",
		StartedAt:          startedAt.Add(2 * time.Second),
		PredecessorStepIDs: []string{s1},
		Input:              &atrace.Snapshot{Text: "branch a"},
	})
	capture.FinishStep(s2, &atrace.Snapshot{Text: "branch a out"}, "", startedAt.Add(3*time.Second))
	s3 := capture.StartStep(StartStepInput{
		InvocationID:       "root-inv",
		AgentName:          "assistant",
		Branch:             "assistant",
		NodeID:             "assistant/branch-b",
		StartedAt:          startedAt.Add(4 * time.Second),
		PredecessorStepIDs: []string{s1},
		Input:              &atrace.Snapshot{Text: "branch b"},
	})
	capture.FinishStep(s3, &atrace.Snapshot{Text: "branch b out"}, "", startedAt.Add(5*time.Second))
	require.Equal(t, []string{s2, s3}, capture.PredecessorsForInvocation("root-inv", nil))
	s4 := capture.StartStep(StartStepInput{
		InvocationID:       "child-inv",
		ParentInvocationID: "root-inv",
		AgentName:          "worker",
		Branch:             "assistant/worker",
		NodeID:             "assistant/worker",
		StartedAt:          startedAt.Add(6 * time.Second),
		PredecessorStepIDs: []string{s2, s3},
		Input:              &atrace.Snapshot{Text: "child input"},
	})
	capture.FinishStep(s4, &atrace.Snapshot{Text: "child out"}, "", startedAt.Add(7*time.Second))
	require.Equal(t, []string{s4}, capture.TerminalStepIDs("child-inv"))
	require.Empty(t, capture.TerminalStepIDs("root-inv"))
	s5 := capture.StartStep(StartStepInput{
		InvocationID:       "root-inv",
		AgentName:          "assistant",
		Branch:             "assistant",
		NodeID:             "assistant/join",
		StartedAt:          startedAt.Add(8 * time.Second),
		PredecessorStepIDs: []string{s4},
		Input:              &atrace.Snapshot{Text: "join input"},
	})
	capture.FinishStep(s5, &atrace.Snapshot{Text: "join out"}, "", startedAt.Add(9*time.Second))
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(10*time.Second))
	require.NotNil(t, trace)
	assert.Equal(t, "assistant", trace.RootAgentName)
	assert.Equal(t, "root-inv", trace.RootInvocationID)
	assert.Equal(t, "session-1", trace.SessionID)
	assert.Equal(t, atrace.TraceStatusCompleted, trace.Status)
	require.Len(t, trace.Steps, 5)
	assert.Equal(t, []string{s1}, trace.Steps[1].PredecessorStepIDs)
	assert.Equal(t, []string{s1}, trace.Steps[2].PredecessorStepIDs)
	assert.Equal(t, []string{s2, s3}, trace.Steps[3].PredecessorStepIDs)
	assert.Equal(t, []string{s4}, trace.Steps[4].PredecessorStepIDs)
	assert.Equal(t, "start input", trace.Steps[0].Input.Text)
	assert.Equal(t, "join out", trace.Steps[4].Output.Text)
}

func TestCapture_BuildReturnsDetachedCopies(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		AgentName:    "assistant",
		Branch:       "assistant",
		NodeID:       "assistant",
		NodeType:     "llm",
		StartedAt:    startedAt,
		Input:        &atrace.Snapshot{Text: "input"},
	})
	capture.FinishStep(stepID, &atrace.Snapshot{Text: "output"}, "", startedAt.Add(time.Second))
	capture.SetStepUsage(stepID, &model.Usage{TotalTokens: 3})
	capture.addStepTools(stepID, []atrace.Tool{{
		ID:        "call-1",
		Name:      "lookup",
		Arguments: map[string]any{"city": "Paris"},
		Result:    map[string]any{"temperature": float64(18)},
	}, {
		ID:        "call-2",
		Name:      "raw",
		Arguments: []any{map[string]any{"city": "Berlin"}},
		Result:    []byte("raw-result"),
	}})
	capture.addStepSkill(stepID, atrace.Skill{Name: "weather"})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(2*time.Second))
	require.Len(t, trace.Steps, 1)
	trace.Steps[0].Input.Text = "mutated input"
	trace.Steps[0].Output.Text = "mutated output"
	trace.Steps[0].Usage.TotalTokens = 99
	trace.Steps[0].Tools[0].Arguments.(map[string]any)["city"] = "mutated"
	trace.Steps[0].Tools[0].Result.(map[string]any)["temperature"] = float64(99)
	trace.Steps[0].Tools[1].Arguments.([]any)[0].(map[string]any)["city"] = "mutated"
	trace.Steps[0].Tools[1].Result.([]byte)[0] = 'x'
	trace.Steps[0].Skills[0].Name = "mutated"
	second := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(3*time.Second))
	require.Len(t, second.Steps, 1)
	assert.Equal(t, "input", second.Steps[0].Input.Text)
	assert.Equal(t, "output", second.Steps[0].Output.Text)
	assert.Equal(t, "llm", second.Steps[0].NodeType)
	assert.Equal(t, 3, second.Steps[0].Usage.TotalTokens)
	require.Len(t, second.Steps[0].Tools, 2)
	assert.Equal(t, map[string]any{"city": "Paris"}, second.Steps[0].Tools[0].Arguments)
	assert.Equal(t, map[string]any{"temperature": float64(18)}, second.Steps[0].Tools[0].Result)
	assert.Equal(t, []any{map[string]any{"city": "Berlin"}}, second.Steps[0].Tools[1].Arguments)
	assert.Equal(t, []byte("raw-result"), second.Steps[0].Tools[1].Result)
	assert.Equal(t, []atrace.Skill{{Name: "weather"}}, second.Steps[0].Skills)
}

func TestCapture_AddStepToolsAndSkillsIgnoreInvalidInputs(t *testing.T) {
	var nilCapture *Capture
	nilCapture.addStepTools("step", []atrace.Tool{{Name: "ignored"}})
	nilCapture.addStepSkill("step", atrace.Skill{Name: "ignored"})
	capture := New("assistant", "root-inv", "session-1", time.Now())
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		AgentName:    "assistant",
		NodeID:       "assistant",
	})
	capture.addStepTools("", []atrace.Tool{{Name: "ignored"}})
	capture.addStepTools("missing", []atrace.Tool{{Name: "ignored"}})
	capture.addStepTools(stepID, nil)
	capture.addStepSkill("", atrace.Skill{Name: "ignored"})
	capture.addStepSkill("missing", atrace.Skill{Name: "ignored"})
	capture.addStepSkill(stepID, atrace.Skill{})
	capture.addStepSkill(stepID, atrace.Skill{Name: "weather"})
	capture.addStepSkill(stepID, atrace.Skill{Name: "weather"})
	trace := capture.Build(atrace.TraceStatusCompleted, time.Now())
	require.Len(t, trace.Steps, 1)
	require.Empty(t, trace.Steps[0].Tools)
	require.Equal(t, []atrace.Skill{{Name: "weather"}}, trace.Steps[0].Skills)
}

func TestCapture_SetStepInputCopiesAndReplacesSnapshot(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		NodeID:       "assistant",
		Input:        &atrace.Snapshot{Text: "entry"},
	})
	input := &atrace.Snapshot{Text: "model request"}
	capture.setStepInput(stepID, input)
	input.Text = "mutated"
	capture.setStepInput("missing", &atrace.Snapshot{Text: "ignored"})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(time.Second))
	require.Len(t, trace.Steps, 1)
	require.Equal(t, "model request", trace.Steps[0].Input.Text)
}

func TestCapture_AppliedSurfaceIDsAreCopiedAndUpdated(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	initialSurfaceIDs := []string{"assistant#instruction"}
	stepID := capture.StartStep(StartStepInput{
		InvocationID:      "root-inv",
		AgentName:         "assistant",
		Branch:            "assistant",
		NodeID:            "assistant",
		StartedAt:         startedAt,
		AppliedSurfaceIDs: initialSurfaceIDs,
	})
	initialSurfaceIDs[0] = "mutated"
	capture.SetStepAppliedSurfaceIDs("missing", []string{"ignored"})
	updatedSurfaceIDs := []string{"assistant#model", "assistant#tool"}
	capture.SetStepAppliedSurfaceIDs(stepID, updatedSurfaceIDs)
	updatedSurfaceIDs[0] = "changed"
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(time.Second))
	require.Len(t, trace.Steps, 1)
	assert.Equal(t, []string{"assistant#model", "assistant#tool"}, trace.Steps[0].AppliedSurfaceIDs)
	trace.Steps[0].AppliedSurfaceIDs[0] = "trace-mutated"
	second := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(2*time.Second))
	require.Len(t, second.Steps, 1)
	assert.Equal(t, []string{"assistant#model", "assistant#tool"}, second.Steps[0].AppliedSurfaceIDs)
}

func TestCapture_MergeStepAppliedSurfaceIDsUsesStableUnion(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	stepID := capture.StartStep(StartStepInput{
		InvocationID:      "root-inv",
		NodeID:            "assistant",
		AppliedSurfaceIDs: []string{"instruction", "model", "instruction"},
	})
	next := []string{"model", "tool", "tool", "output"}
	capture.mergeStepAppliedSurfaceIDs(stepID, next)
	next[1] = "mutated"
	capture.mergeStepAppliedSurfaceIDs("missing", []string{"ignored"})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(time.Second))
	require.Len(t, trace.Steps, 1)
	require.Equal(
		t,
		[]string{"instruction", "model", "tool", "output"},
		trace.Steps[0].AppliedSurfaceIDs,
	)
}

func TestCapture_SetStepUsageIgnoresTimingOnlyUsage(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		AgentName:    "assistant",
		NodeID:       "assistant",
		StartedAt:    startedAt,
	})
	capture.SetStepUsage(stepID, &model.Usage{
		TimingInfo: &model.TimingInfo{FirstTokenDuration: time.Second},
	})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(time.Second))
	require.Len(t, trace.Steps, 1)
	assert.Nil(t, trace.Steps[0].Usage)
	assert.Nil(t, trace.Usage)
}

func TestCapture_SetStepUsageDropsTimingInfo(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		AgentName:    "assistant",
		NodeID:       "assistant",
		StartedAt:    startedAt,
	})
	capture.SetStepUsage(stepID, &model.Usage{
		TotalTokens: 1,
		TimingInfo:  &model.TimingInfo{FirstTokenDuration: time.Second},
	})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(time.Second))
	require.Len(t, trace.Steps, 1)
	require.NotNil(t, trace.Steps[0].Usage)
	assert.Equal(t, 1, trace.Steps[0].Usage.TotalTokens)
	assert.Nil(t, trace.Steps[0].Usage.TimingInfo)
}

func TestCapture_BuildAggregatesStepUsage(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	firstStepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		AgentName:    "assistant",
		NodeID:       "assistant/first",
		StartedAt:    startedAt,
	})
	secondStepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		AgentName:    "assistant",
		NodeID:       "assistant/second",
		StartedAt:    startedAt.Add(time.Second),
	})
	capture.SetStepUsage(firstStepID, &model.Usage{
		PromptTokens:     2,
		CompletionTokens: 3,
		TotalTokens:      5,
		PromptTokensDetails: model.PromptTokensDetails{
			CachedTokens:        1,
			CacheCreationTokens: 2,
			CacheReadTokens:     3,
		},
		CompletionTokensDetails: model.CompletionTokensDetails{
			ReasoningTokens: 4,
		},
	})
	capture.SetStepUsage(secondStepID, &model.Usage{
		PromptTokens:     5,
		CompletionTokens: 7,
		TotalTokens:      12,
		PromptTokensDetails: model.PromptTokensDetails{
			CachedTokens:        2,
			CacheCreationTokens: 3,
			CacheReadTokens:     4,
		},
		CompletionTokensDetails: model.CompletionTokensDetails{
			ReasoningTokens: 5,
		},
	})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(2*time.Second))
	require.NotNil(t, trace.Usage)
	assert.Equal(t, 7, trace.Usage.PromptTokens)
	assert.Equal(t, 10, trace.Usage.CompletionTokens)
	assert.Equal(t, 17, trace.Usage.TotalTokens)
	assert.Equal(t, 3, trace.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 5, trace.Usage.PromptTokensDetails.CacheCreationTokens)
	assert.Equal(t, 7, trace.Usage.PromptTokensDetails.CacheReadTokens)
	assert.Equal(t, 9, trace.Usage.CompletionTokensDetails.ReasoningTokens)
}

func TestCapture_AddStepUsageAggregatesAllFieldsAndDropsTiming(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		NodeID:       "assistant",
	})
	first := &model.Usage{
		PromptTokens:     2,
		CompletionTokens: 3,
		TotalTokens:      5,
		PromptTokensDetails: model.PromptTokensDetails{
			CachedTokens:        1,
			CacheCreationTokens: 2,
			CacheReadTokens:     3,
		},
		CompletionTokensDetails: model.CompletionTokensDetails{ReasoningTokens: 4},
		CostDetails: &model.CostDetails{
			Input:  0.01,
			Output: 0.02,
			Total:  0.03,
		},
		TimingInfo: &model.TimingInfo{
			FirstTokenDuration: time.Second,
		},
	}
	capture.addStepUsage(stepID, first)
	first.TotalTokens = 100
	first.CostDetails.Total = 100
	capture.addStepUsage(stepID, &model.Usage{
		PromptTokens:     5,
		CompletionTokens: 7,
		TotalTokens:      12,
		PromptTokensDetails: model.PromptTokensDetails{
			CachedTokens:        2,
			CacheCreationTokens: 3,
			CacheReadTokens:     4,
		},
		CompletionTokensDetails: model.CompletionTokensDetails{ReasoningTokens: 5},
		CostDetails: &model.CostDetails{
			Input:  0.04,
			Output: 0.05,
			Total:  0.09,
		},
		TimingInfo: &model.TimingInfo{
			ReasoningDuration: time.Second,
		},
	})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(time.Second))
	require.Len(t, trace.Steps, 1)
	usage := trace.Steps[0].Usage
	require.NotNil(t, usage)
	require.Equal(t, 7, usage.PromptTokens)
	require.Equal(t, 10, usage.CompletionTokens)
	require.Equal(t, 17, usage.TotalTokens)
	require.Equal(t, 3, usage.PromptTokensDetails.CachedTokens)
	require.Equal(t, 5, usage.PromptTokensDetails.CacheCreationTokens)
	require.Equal(t, 7, usage.PromptTokensDetails.CacheReadTokens)
	require.Equal(t, 9, usage.CompletionTokensDetails.ReasoningTokens)
	require.NotNil(t, usage.CostDetails)
	require.InDelta(t, 0.05, usage.CostDetails.Input, 1e-12)
	require.InDelta(t, 0.07, usage.CostDetails.Output, 1e-12)
	require.InDelta(t, 0.12, usage.CostDetails.Total, 1e-12)
	require.Nil(t, usage.TimingInfo)
}

func TestCapture_AddStepUsageIsConcurrentSafe(t *testing.T) {
	capture := New("assistant", "root-inv", "session-1", time.Now())
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		NodeID:       "assistant",
	})
	const callerCount = 64
	var wg sync.WaitGroup
	for i := 0; i < callerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			capture.addStepUsage(stepID, &model.Usage{
				PromptTokens:     1,
				CompletionTokens: 2,
				TotalTokens:      3,
			})
		}()
	}
	wg.Wait()
	trace := capture.Build(atrace.TraceStatusCompleted, time.Now())
	require.Len(t, trace.Steps, 1)
	require.Equal(t, callerCount, trace.Steps[0].Usage.PromptTokens)
	require.Equal(t, callerCount*2, trace.Steps[0].Usage.CompletionTokens)
	require.Equal(t, callerCount*3, trace.Steps[0].Usage.TotalTokens)
}

func TestCapture_PredecessorsForInvocation_UsesNestedChildTerminals(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	workerAStepID := capture.StartStep(StartStepInput{
		InvocationID:       "worker-a-inv",
		ParentInvocationID: "parallel-inv",
		AgentName:          "worker-a",
		Branch:             "workflow/fanout/worker-a",
		NodeID:             "workflow/fanout/worker-a",
		StartedAt:          startedAt,
		Input:              &atrace.Snapshot{Text: "worker-a input"},
	})
	capture.FinishStep(workerAStepID, &atrace.Snapshot{Text: "worker-a output"}, "", startedAt.Add(time.Second))
	workerBStepID := capture.StartStep(StartStepInput{
		InvocationID:       "worker-b-inv",
		ParentInvocationID: "parallel-inv",
		AgentName:          "worker-b",
		Branch:             "workflow/fanout/worker-b",
		NodeID:             "workflow/fanout/worker-b",
		StartedAt:          startedAt.Add(2 * time.Second),
		Input:              &atrace.Snapshot{Text: "worker-b input"},
	})
	capture.FinishStep(workerBStepID, &atrace.Snapshot{Text: "worker-b output"}, "", startedAt.Add(3*time.Second))
	require.Equal(
		t,
		[]string{workerAStepID, workerBStepID},
		capture.PredecessorsForInvocation("parallel-inv", []string{"entry-step"}),
	)
}

func TestCapture_CoversNilGuardsAndMetadataFallbacks(t *testing.T) {
	var nilCapture *Capture
	assert.Nil(t, nilCapture.Build(atrace.TraceStatusCompleted, time.Time{}))
	assert.Nil(t, nilCapture.TerminalStepIDs("inv"))
	assert.Equal(t, []string{"entry"}, nilCapture.PredecessorsForInvocation("inv", []string{"entry"}))
	assert.Empty(t, nilCapture.StartStep(StartStepInput{InvocationID: "inv"}))
	nilCapture.FinishStep("step-1", nil, "", time.Time{})
	nilCapture.setStepInput("step-1", nil)
	nilCapture.SetStepAppliedSurfaceIDs("step-1", []string{"assistant#instruction"})
	nilCapture.mergeStepAppliedSurfaceIDs("step-1", []string{"assistant#instruction"})
	nilCapture.SetStepUsage("step-1", &model.Usage{TotalTokens: 1})
	nilCapture.addStepUsage("step-1", &model.Usage{TotalTokens: 1})
	nilCapture.SetRootAgentName("assistant")
	nilCapture.SetSessionID("session-1")
	nilCapture.RegisterInvocation("parent", "child")
	capture := New("", "root-inv", "", time.Time{})
	require.False(t, capture.startedAt.IsZero())
	capture.SetRootAgentName("assistant")
	capture.SetRootAgentName("ignored")
	assert.Equal(t, "assistant", capture.rootAgentName)
	capture.SetSessionID("session-1")
	capture.SetSessionID("ignored")
	assert.Equal(t, "session-1", capture.sessionID)
	capture.RegisterInvocation("parent-inv", "child-inv")
	capture.RegisterInvocation("", "ignored")
	require.Contains(t, capture.childInvocationsByParent["parent-inv"], "child-inv")
	stepID := capture.StartStep(StartStepInput{
		InvocationID:       "child-inv",
		ParentInvocationID: "parent-inv",
		AgentName:          "assistant",
		NodeID:             "assistant/node",
	})
	require.NotEmpty(t, stepID)
	capture.SetStepAppliedSurfaceIDs("", []string{"assistant#instruction"})
	capture.setStepInput("", nil)
	capture.setStepInput("missing", nil)
	capture.mergeStepAppliedSurfaceIDs("", []string{"assistant#instruction"})
	capture.mergeStepAppliedSurfaceIDs("missing", []string{"assistant#instruction"})
	capture.SetStepUsage("", &model.Usage{TotalTokens: 1})
	capture.SetStepUsage("missing", &model.Usage{TotalTokens: 1})
	capture.SetStepUsage(stepID, nil)
	capture.addStepUsage("", &model.Usage{TotalTokens: 1})
	capture.addStepUsage("missing", &model.Usage{TotalTokens: 1})
	capture.addStepUsage(stepID, nil)
	capture.FinishStep("missing", nil, "", time.Time{})
	capture.FinishStep(stepID, nil, "boom", time.Time{})
	trace := capture.Build(atrace.TraceStatusFailed, time.Time{})
	require.NotNil(t, trace)
	require.Len(t, trace.Steps, 1)
	assert.Equal(t, "boom", trace.Steps[0].Error)
	assert.NotZero(t, trace.EndedAt)
	assert.Nil(t, capture.TerminalStepIDs("missing"))
	assert.Equal(t, []string{"entry"}, capture.PredecessorsForInvocation("missing", []string{"entry"}))
	assert.Nil(t, capture.effectiveTerminalStepIDsLocked("", map[string]struct{}{}))
	assert.Nil(t, capture.effectiveTerminalStepIDsLocked("child-inv", map[string]struct{}{"child-inv": {}}))
	assert.Nil(t, capture.effectiveTerminalStepIDsLocked("missing", map[string]struct{}{}))
	assert.Nil(t, cloneSnapshot(nil))
}

func TestCapture_AddStepUsageKeepsCostOnlyUsage(t *testing.T) {
	startedAt := time.Date(2026, 3, 24, 10, 0, 0, 0, time.UTC)
	capture := New("assistant", "root-inv", "session-1", startedAt)
	stepID := capture.StartStep(StartStepInput{
		InvocationID: "root-inv",
		NodeID:       "assistant",
	})
	capture.addStepUsage(stepID, &model.Usage{
		CostDetails: &model.CostDetails{},
	})
	capture.addStepUsage(stepID, &model.Usage{
		CostDetails: &model.CostDetails{Total: 0.01},
	})
	capture.addStepUsage(stepID, &model.Usage{
		CostDetails: &model.CostDetails{Total: 0.02},
	})
	trace := capture.Build(atrace.TraceStatusCompleted, startedAt.Add(time.Second))
	require.Len(t, trace.Steps, 1)
	require.NotNil(t, trace.Steps[0].Usage)
	require.NotNil(t, trace.Steps[0].Usage.CostDetails)
	require.InDelta(t, 0.03, trace.Steps[0].Usage.CostDetails.Total, 1e-12)
	require.NotNil(t, trace.Usage)
	require.NotNil(t, trace.Usage.CostDetails)
	require.InDelta(t, 0.03, trace.Usage.CostDetails.Total, 1e-12)
}
