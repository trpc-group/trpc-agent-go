//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	oteltrace "go.opentelemetry.io/otel/trace"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
)

func TestRunOneStepStreamingLatencySpanParents(t *testing.T) {
	recorder := useSpanRecorder(t)
	type chunkKey struct{}
	chunks := 0
	callbacks := model.NewCallbacks().RegisterAfterModel(
		func(ctx context.Context, _ *model.AfterModelArgs) (*model.AfterModelResult, error) {
			if chunks > 0 {
				require.Equal(t, chunks, ctx.Value(chunkKey{}))
			}
			chunks++
			return &model.AfterModelResult{
				Context: context.WithValue(ctx, chunkKey{}, chunks),
			}, nil
		},
	)
	f := New([]flow.RequestProcessor{&seedMessagesRequestProcessor{
		messages: []model.Message{model.NewUserMessage("test")},
	}}, nil, Options{ModelCallbacks: callbacks})
	call := model.ToolCall{
		ID:       "call",
		Function: model.FunctionDefinitionParam{Name: "lookup"},
	}
	msg := model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{call}}
	inv := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.RunOptions{LatencyDiagnosticsEnabled: true}),
		agent.WithInvocationModel(&mockModel{responses: []*model.Response{
			{IsPartial: true, Choices: []model.Choice{{Delta: msg}}},
			{Done: true, Choices: []model.Choice{{Message: msg}}},
		}}),
	)
	_, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 8))
	require.NoError(t, err)
	require.Equal(t, 2, chunks)

	spans := make(map[string][]string)
	parents := make(map[string]string)
	for _, span := range recorder.Ended() {
		id := span.SpanContext().SpanID().String()
		spans[span.Name()] = append(spans[span.Name()], id)
		parents[id] = span.Parent().SpanID().String()
	}
	require.Len(t, spans[latencySpanCallLLM], 1)
	callID := spans[latencySpanCallLLM][0]
	for _, name := range []string{latencySpanGenerateContent, latencySpanStreamResponses} {
		require.Len(t, spans[name], 1, name)
		require.Equal(t, callID, parents[spans[name][0]], name)
	}
	streamID := spans[latencySpanStreamResponses][0]
	require.Len(t, spans[latencySpanProcessResponse], 2)
	for i, responseID := range spans[latencySpanProcessResponse] {
		require.Equal(t, streamID, parents[responseID], "response.process parent")
		for _, name := range []string{
			latencySpanAfterModel,
			latencySpanEmitResponse,
			latencySpanPostprocess,
		} {
			require.Len(t, spans[name], 2, name)
			require.Equal(
				t,
				responseID,
				parents[spans[name][i]],
				"%s child of response.process[%d]",
				name,
				i,
			)
		}
	}
}

func TestBeforeModelLatencyPreservesCallbackContextAndCustomSpan(t *testing.T) {
	useSpanRecorder(t)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	type key struct{}
	custom, span := trace.Tracer.Start(context.WithValue(parent, key{}, "kept"), "custom")
	defer span.End()
	callbacks := model.NewCallbacks().RegisterBeforeModel(
		func(context.Context, *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			return &model.BeforeModelResult{Context: custom}, nil
		},
	)
	f := New(nil, nil, Options{ModelCallbacks: callbacks})
	inv := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.RunOptions{LatencyDiagnosticsEnabled: true}),
	)
	outer, outerSpan := trace.Tracer.Start(parent, "outer")
	defer outerSpan.End()
	ctx, _, err := f.runBeforeModelCallbacks(outer, inv, &model.Request{}, &mockModel{})
	require.NoError(t, err)
	// Callback replaced the active span with its own span: keep it.
	require.Equal(t, span.SpanContext().SpanID(), oteltrace.SpanContextFromContext(ctx).SpanID())
	cancel()
	require.ErrorIs(t, ctx.Err(), context.Canceled)

	// Callback only adds values without replacing the span: restore the
	// enclosing span while keeping the value and cancellation.
	f = New(nil, nil, Options{ModelCallbacks: model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, _ *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			return &model.BeforeModelResult{Context: context.WithValue(ctx, key{}, "value")}, nil
		},
	)})
	parent2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	outer2, outerSpan2 := trace.Tracer.Start(parent2, "outer2")
	defer outerSpan2.End()

	got, _, err := f.runBeforeModelCallbacks(outer2, inv, &model.Request{}, &mockModel{})
	require.NoError(t, err)
	require.Equal(t, "value", got.Value(key{}))
	require.Equal(t, outerSpan2.SpanContext().SpanID(), oteltrace.SpanContextFromContext(got).SpanID())
	cancel2()
	require.ErrorIs(t, got.Err(), context.Canceled)
}
