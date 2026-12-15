//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package model

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model/internal/tailoringproof"
)

// This is a synthetic mechanism check, not a reconstruction of IMA logs.
// No production per-message token distribution or summary window is assumed.
func TestMiddleOutSyntheticIMAShapedBudgetCollapse(t *testing.T) {
	const mainBudget = 178_488
	const groups = 124
	ctx := context.Background()
	counter := NewSimpleTokenCounter()
	count := func(messages []Message) int {
		t.Helper()
		n, err := counter.CountTokensRange(ctx, messages, 0, len(messages))
		require.NoError(t, err)
		return n
	}

	source := []Message{{Role: RoleSystem, Content: "Synthetic instructions"}}
	for i := 0; i < groups; i++ {
		outputUnits := 320
		switch i {
		case 0:
			outputUnits = 425_000
		case 1:
			outputUnits = 435_000
		}
		callID := fmt.Sprintf("synthetic-%03d", i)
		source = append(source,
			NewUserMessage("An older synthetic question."),
			Message{Role: RoleAssistant, ToolCalls: []ToolCall{{
				ID: callID, Type: "function",
				Function: FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{"sample":true}`)},
			}}},
			Message{Role: RoleTool, ToolID: callID, ToolName: "lookup", Content: strings.Repeat("data", outputUnits)},
			NewAssistantMessage("An older synthetic response."),
		)
		if i == 1 {
			source = append(source, NewUserMessage("A small synthetic question."), NewAssistantMessage("A small synthetic answer."))
		}
	}
	source = append(source, NewUserMessage("Latest synthetic question."))
	require.Len(t, source, 500)
	sourceTokens := count(source)
	require.InDelta(t, 900_000, sourceTokens, 5_000)
	require.Greater(t, count(source[1:5]), mainBudget, "the oldest complete round must exceed the cap on its own")

	strategy := NewMiddleOutStrategy(counter)
	var overBudgetInputTokens int
	outbound, err := strategy.TailorMessages(tailoringproof.WithObserver(ctx, tailoringproof.Observer{OverBudget: func(n int) { overBudgetInputTokens = n }}), source, mainBudget)
	require.NoError(t, err)
	plain, err := strategy.TailorMessages(ctx, source, mainBudget)
	require.NoError(t, err)
	require.Equal(t, plain, outbound)
	require.Equal(t, sourceTokens, overBudgetInputTokens)
	require.Equal(t, []Message{source[0], source[len(source)-1]}, outbound)
	require.LessOrEqual(t, count(outbound), mainBudget)

	// A content-only accounting control pinpoints why this workload is worth
	// testing: projecting just the two tool bodies could leave the other 498
	// messages and all call/result pairs intact. This does not execute summary
	// projection or claim equivalence to any provider's token count.
	bounded := append([]Message(nil), source...)
	for _, index := range []int{3, 7} {
		require.Equal(t, RoleTool, bounded[index].Role)
		require.Equal(t, bounded[index-1].ToolCalls[0].ID, bounded[index].ToolID)
		bounded[index].Content = strings.Repeat("data", 256)
		require.Greater(t, len(source[index].Content), len(bounded[index].Content))
	}
	require.Len(t, bounded, 500)
	boundedTokens := count(bounded)
	require.Less(t, boundedTokens, mainBudget)
	t.Logf("synthetic heuristic tokens: source=%d, oldest group=%d, main outbound=%d, projected control=%d",
		sourceTokens, count(source[1:5]), count(outbound), boundedTokens)
}
