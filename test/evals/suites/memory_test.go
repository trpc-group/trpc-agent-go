//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package suites

import (
	"context"
	"strings"
	"testing"
	"unicode"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	memoryinmemory "trpc.group/trpc-go/trpc-agent-go/memory/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/runner"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

const (
	memoryAppName = "quickeval-memory"
	memoryUserID  = "quickeval-memory-user"
)

func newMemoryRunner(t *testing.T, svc *memoryinmemory.MemoryService, ag *llmagent.LLMAgent) runner.Runner {
	t.Helper()
	t.Cleanup(func() { _ = svc.Close() })
	return newRunner(t, memoryAppName, ag, runner.WithMemoryService(svc))
}

func TestMemoryExplicitOverrideSaved(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "mem_explicit_override_saved",
		Name:          "偏好写入与覆盖",
		Scenario:      "预置英文偏好→Turn 1 显式改为中文并落盘 PREF-*→Turn 2 无语言提示新会话自动以中文答复",
		Mainline:      evalkit.MainlinePersistence,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"memory", "preference"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(3),
		ExpectedTools: intPtr(1),
		SourceExample: "examples/memory",
		Notes:         "Removes language spoiler from instruction and Turn 2 prompt so Chinese output is genuinely driven by persisted memory.",
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		cfg := config(t)
		expectedTag := uniqueToken("PREF")
		svc := memoryinmemory.NewMemoryService()
		if err := svc.AddMemory(ctx, memory.UserKey{AppName: memoryAppName, UserID: memoryUserID},
			"User prefers all responses in English.", []string{"preference", "language"}); err != nil {
			return err
		}
		ag := llmagent.New(
			"quickeval-memory-override",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("An assistant that respects and updates user preferences."),
			llmagent.WithInstruction(
				"When the user explicitly updates a durable preference, update or add it in memory using memory_update or memory_add. "+
					"Always follow the user's latest stored response language preference.",
			),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithPreloadMemory(-1),
			llmagent.WithTools(svc.Tools()),
		)
		r := newMemoryRunner(t, svc, ag)

		run.Collector.BeginTurn("save_override")
		if err := runOnce(t, ctx, run, r, memoryUserID, sessionID("memory-override-1"),
			"Update my saved preference: from now on always reply in Chinese (not English), and record profile tag "+expectedTag+". Confirm once saved.",
			run.RunOptions()...); err != nil {
			return err
		}
		turn1Snap := run.Collector.Snapshot()
		run.Assert(assertMemoryWriteTool(&turn1Snap))
		entries, err := svc.ReadMemories(ctx, memory.UserKey{AppName: memoryAppName, UserID: memoryUserID}, 50)
		if err != nil {
			return err
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "preference_persisted",
			Passed:   memoriesContain(entries, expectedTag),
			Expected: "memory service contains " + expectedTag,
			Message:  "reads the same user's memory service after the save turn",
		})

		// Turn 2: fresh session, NO language spoiler in the prompt!
		run.Collector.BeginTurn("verify_override_in_new_session")
		run.Collector.CaptureRequests(true)
		if err := runOnce(t, ctx, run, r, memoryUserID, sessionID("memory-override-2"),
			"Briefly explain what a goroutine is in one sentence.",
			run.RunOptions()...); err != nil {
			return err
		}
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertRequestContains(&snap, 0, expectedTag))
		run.Assert(evalkit.AssertContainsAny(&snap, "goroutine", "协程"))
		run.Assert(assertChinese(&snap))
		return nil
	})
}

func memoriesContain(entries []*memory.Entry, token string) bool {
	for _, entry := range entries {
		if entry != nil && entry.Memory != nil && strings.Contains(entry.Memory.Memory, token) {
			return true
		}
	}
	return false
}

func assertChinese(s *evalkit.TraceSnapshot) evalkit.AssertionResult {
	hasHan := false
	for _, r := range s.FinalAnswer {
		if unicode.Is(unicode.Han, r) {
			hasHan = true
			break
		}
	}
	return evalkit.AssertionResult{
		Name:     "chinese_answer",
		Passed:   hasHan,
		Expected: "answer contains Han characters",
		Actual:   s.FinalAnswer,
		Message:  "language preference check",
	}
}

func assertMemoryWriteTool(s *evalkit.TraceSnapshot) evalkit.AssertionResult {
	var names []string
	for _, call := range s.ToolCalls {
		if call.Name == "memory_add" || call.Name == "memory_update" {
			names = append(names, call.Name)
		}
	}
	return evalkit.AssertionResult{
		Name:     "memory_write_tool",
		Passed:   len(names) > 0,
		Expected: "memory_add or memory_update",
		Actual:   names,
		Message:  "preference must be written through a memory tool",
	}
}
