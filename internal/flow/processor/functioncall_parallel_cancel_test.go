//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	atrace "trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestSendToolResult_BufferedChannelDeliversWhenContextCanceled(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for i := 0; i < 100; i++ {
		ch := make(chan toolResult, 1)
		p.sendToolResult(ctx, ch, toolResult{index: i, toolName: "fast"})
		require.Len(t, ch, 1, "buffered send must not be dropped on canceled context (round %d)", i)
		got := <-ch
		require.Equal(t, i, got.index)
		require.Equal(t, "fast", got.toolName)
	}
}

func TestMergeRemainingParallelToolResults_PreservesOrderAndErrors(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)
	ctx := context.Background()

	emptyCh := make(chan toolResult)
	close(emptyCh)
	existing := []toolResult{{index: 1, toolName: "mid", event: &event.Event{}}}
	got, err := p.mergeRemainingParallelToolResults(ctx, existing, emptyCh, 3)
	require.NoError(t, err)
	require.Equal(t, existing, got)

	residualErr := errors.New("late failure")
	ch := make(chan toolResult, 3)
	ch <- toolResult{index: 2, toolName: "late", event: &event.Event{}, err: residualErr}
	ch <- toolResult{index: 0, toolName: "early", event: &event.Event{}}
	ch <- toolResult{index: 99, toolName: "out-of-range", event: &event.Event{}}
	close(ch)

	got, err = p.mergeRemainingParallelToolResults(ctx, existing, ch, 3)
	require.ErrorIs(t, err, residualErr)
	require.Len(t, got, 3)
	require.Equal(t, 0, got[0].index)
	require.Equal(t, "early", got[0].toolName)
	require.Equal(t, 1, got[1].index)
	require.Equal(t, "mid", got[1].toolName)
	require.Equal(t, 2, got[2].index)
	require.Equal(t, "late", got[2].toolName)
}

func TestExecuteToolCallsInParallel_CancelRetainsCompletedResultsAndTrace(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)
	calls := []model.ToolCall{
		{
			ID: "call-fast",
			Function: model.FunctionDefinitionParam{
				Name:      "fast",
				Arguments: []byte(`{"step":"fast"}`),
			},
		},
		{
			ID: "call-slow",
			Function: model.FunctionDefinitionParam{
				Name:      "slow",
				Arguments: []byte(`{"step":"slow"}`),
			},
		},
	}

	// Repeat enough rounds that any select race in sendToolResult or
	// collectParallelToolResults would reliably fail.
	const rounds = 30
	for i := 0; i < rounds; i++ {
		inv, baseCtx := newExecutionTraceProcessorInvocation(t)
		ctx, cancel := context.WithCancel(baseCtx)
		tools := map[string]tool.Tool{
			"fast": &mockCallableTool{
				declaration: &tool.Declaration{Name: "fast"},
				callFn: func(context.Context, []byte) (any, error) {
					// Cancel the batch right before returning so worker
					// result publication and collector draining both observe
					// a closed ctx.Done().
					cancel()
					return "fast-ok", nil
				},
			},
			"slow": &mockCallableTool{
				declaration: &tool.Declaration{Name: "slow"},
				callFn: func(callCtx context.Context, _ []byte) (any, error) {
					<-callCtx.Done()
					return nil, callCtx.Err()
				},
			},
		}

		evt, err := p.handleFunctionCalls(
			ctx,
			inv,
			newToolCallResponseWithCalls(calls),
			tools,
			nil,
		)
		cancel()

		require.ErrorIs(t, err, context.Canceled, "round %d", i)
		require.Nil(t, evt, "round %d", i)

		trace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
		require.NotNil(t, trace, "round %d", i)
		require.Len(t, trace.Steps, 1, "round %d", i)
		require.Len(t, trace.Steps[0].Tools, 2, "round %d", i)
		require.Equal(t, "call-fast", trace.Steps[0].Tools[0].ID, "round %d", i)
		require.Equal(t, "fast", trace.Steps[0].Tools[0].Name, "round %d", i)
		require.Empty(t, trace.Steps[0].Tools[0].Error, "round %d", i)
		require.Nil(t, trace.Steps[0].Tools[0].Arguments, "round %d", i)
		require.Nil(t, trace.Steps[0].Tools[0].Result, "round %d", i)
		require.Equal(t, "call-slow", trace.Steps[0].Tools[1].ID, "round %d", i)
		require.Equal(t, "slow", trace.Steps[0].Tools[1].Name, "round %d", i)
		require.NotEmpty(t, trace.Steps[0].Tools[1].Error, "round %d", i)
		require.Nil(t, trace.Steps[0].Tools[1].Arguments, "round %d", i)
		require.Nil(t, trace.Steps[0].Tools[1].Result, "round %d", i)
	}
}

func TestExecuteToolCallsInParallel_SiblingStopErrorRetainsCompletedResultsAndTrace(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)
	calls := []model.ToolCall{
		{
			ID: "call-fast",
			Function: model.FunctionDefinitionParam{
				Name:      "fast",
				Arguments: []byte(`{"step":"fast"}`),
			},
		},
		{
			ID: "call-stop",
			Function: model.FunctionDefinitionParam{
				Name:      "stop",
				Arguments: []byte(`{"step":"stop"}`),
			},
		},
	}

	const rounds = 30
	for i := 0; i < rounds; i++ {
		inv, ctx := newExecutionTraceProcessorInvocation(t)
		fastEntered := make(chan struct{})
		tools := map[string]tool.Tool{
			"fast": &mockCallableTool{
				declaration: &tool.Declaration{Name: "fast"},
				callFn: func(callCtx context.Context, _ []byte) (any, error) {
					close(fastEntered)
					// Wait until sibling returns a stop error and cancels gctx,
					// then return a completed result so sendToolResult observes
					// an already-cancelled worker context.
					<-callCtx.Done()
					return "fast-ok", nil
				},
			},
			"stop": &mockCallableTool{
				declaration: &tool.Declaration{Name: "stop"},
				callFn: func(context.Context, []byte) (any, error) {
					<-fastEntered
					return nil, agent.NewStopError("stop batch")
				},
			},
		}

		evt, err := p.handleFunctionCalls(
			ctx,
			inv,
			newToolCallResponseWithCalls(calls),
			tools,
			nil,
		)

		_, isStop := agent.AsStopError(err)
		require.True(t, isStop, "round %d: got %v", i, err)
		require.NotNil(t, evt, "round %d", i)
		require.Equal(t, []string{"call-fast", "call-stop"}, evt.GetToolResultIDs(), "round %d", i)
		require.Contains(t, evt.Choices[0].Message.Content, "fast-ok", "round %d", i)

		trace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
		require.NotNil(t, trace, "round %d", i)
		require.Len(t, trace.Steps, 1, "round %d", i)
		require.Len(t, trace.Steps[0].Tools, 2, "round %d", i)
		require.Equal(t, "call-fast", trace.Steps[0].Tools[0].ID, "round %d", i)
		require.Equal(t, "fast", trace.Steps[0].Tools[0].Name, "round %d", i)
		require.Empty(t, trace.Steps[0].Tools[0].Error, "round %d", i)
		require.Equal(t, "fast-ok", trace.Steps[0].Tools[0].Result, "round %d", i)
		require.Equal(t, "call-stop", trace.Steps[0].Tools[1].ID, "round %d", i)
		require.Equal(t, "stop", trace.Steps[0].Tools[1].Name, "round %d", i)
		require.NotEmpty(t, trace.Steps[0].Tools[1].Error, "round %d", i)
	}
}
