//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestStreamToolArgumentPreviews(t *testing.T) {
	const added = `{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup","arguments":""}}`
	const first = `{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":2,"delta":"{\"id\":"}`
	const done = `{"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup","arguments":"{\"id\":9}"}}`
	events := []string{
		`{"type":"response.created","response":{"id":"resp_terminal","created_at":1700000000}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs"}}`,
		added,
		`{"type":"response.output_item.added","output_index":5,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"count"}}`,
		first,
		`{"type":"response.function_call_arguments.delta","output_index":5,"item_id":"fc_b","delta":"{}"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":2,"delta":"1}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_a","output_index":2,"arguments":"{\"id\":1}"}`,
		done,
		first, // A late fragment cannot reopen a completed call.
		emptyCompletedEvent,
	}
	baseline := collectStream(t, events...)
	require.Len(t, baseline, 1)
	require.Nil(t, baseline[0].Error)
	final := baseline[0].Choices[0].Message
	require.Len(t, final.ToolCalls, 1)
	require.Equal(t, `{"id":9}`, string(final.ToolCalls[0].Function.Arguments))

	got := collectStreamWithOptions(t, []Option{WithShowToolCallDelta(true)}, events...)
	require.Len(t, got, 4)
	for i, want := range []struct {
		id, name, args string
		index          int
	}{
		{"call_a", "lookup", `{"id":`, 0},
		{"call_b", "count", `{}`, 1},
		{"call_a", "lookup", `1}`, 0},
	} {
		rsp := got[i]
		require.Nil(t, rsp.Error)
		require.True(t, rsp.IsPartial)
		require.False(t, rsp.Done)
		require.Equal(t, "resp_terminal", rsp.ID)
		require.Len(t, rsp.Choices, 1)
		choice := rsp.Choices[0]
		require.Empty(t, choice.Message.ToolCalls)
		require.Nil(t, choice.Message.ProviderData)
		require.Nil(t, choice.Delta.ProviderData)
		require.Equal(t, model.RoleAssistant, choice.Delta.Role)
		require.Equal(t, []model.ToolCall{{
			ID: want.id, Type: "function", Index: &want.index,
			Function: model.FunctionDefinitionParam{Name: want.name, Arguments: []byte(want.args)},
		}}, choice.Delta.ToolCalls)
	}
	require.True(t, got[3].Done)
	require.Empty(t, got[3].Choices[0].Delta.ToolCalls)
	require.Equal(t, final, got[3].Choices[0].Message)
	require.Len(t, collectStreamWithOptions(t, []Option{WithShowToolCallDelta(true), WithShowToolCallDelta(false)}, events...), 1)
}

func TestStreamToolArgumentPreviewsBindLateItemID(t *testing.T) {
	got := collectStreamWithOptions(t, []Option{WithShowToolCallDelta(true)},
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_a","name":"lookup"}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"count"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_b","delta":"conflict"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"bad","delta":42}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs","summary":[]}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_a","delta":"{\"id\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"other","delta":"conflict"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_a","delta":"9}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup","arguments":"{\"id\":9}"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"late"}`,
		emptyCompletedEvent,
	)
	require.Len(t, got, 3)
	for i, fragment := range []string{`{"id":`, `9}`} {
		calls := got[i].Choices[0].Delta.ToolCalls
		require.Len(t, calls, 1)
		require.Equal(t, "call_a", calls[0].ID)
		require.Equal(t, fragment, string(calls[0].Function.Arguments))
	}
	require.Nil(t, got[2].Error)
	require.Len(t, got[2].Choices[0].Message.ToolCalls, 1)
	require.Equal(t, "call_a", got[2].Choices[0].Message.ToolCalls[0].ID)
}

func TestStreamToolArgumentPreviewsFirstItemIDAtCompletion(t *testing.T) {
	got := collectStreamWithOptions(t, []Option{WithShowToolCallDelta(true)},
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_a","name":"lookup"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup","arguments":"{}"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"late"}`,
		emptyCompletedEvent,
	)
	require.Len(t, got, 2)
	require.Equal(t, "call_a", got[0].Choices[0].Delta.ToolCalls[0].ID)
	require.Equal(t, "call_a", got[1].Choices[0].Message.ToolCalls[0].ID)
}

func TestStreamToolArgumentPreviewsIgnoreConflictingDone(t *testing.T) {
	for _, tc := range []struct{ name, item string }{
		{"different type", `{"type":"reasoning","id":"fc_a","summary":[]}`},
		{"different call without item ID", `{"type":"function_call","call_id":"call_b","name":"count","arguments":"{}"}`},
		{"different call with same item ID", `{"type":"function_call","id":"fc_a","call_id":"call_b","name":"count","arguments":"{}"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup"}}`,
				`{"type":"response.output_item.done","output_index":0,"item":` + tc.item + `}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_a","delta":"{}"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup","arguments":"{}"}}`,
				emptyCompletedEvent,
			}
			baseline := collectStream(t, events...)
			require.Len(t, baseline, 1)
			require.Nil(t, baseline[0].Error)

			got := collectStreamWithOptions(t, []Option{WithShowToolCallDelta(true)}, events...)
			require.Len(t, got, 2)
			calls := got[0].Choices[0].Delta.ToolCalls
			require.Len(t, calls, 1)
			require.Equal(t, "call_a", calls[0].ID)
			require.Equal(t, "{}", string(calls[0].Function.Arguments))
			require.Nil(t, got[1].Error)
			require.Equal(t, baseline[0].Choices[0].Message, got[1].Choices[0].Message)
		})
	}
}

func TestStreamToolArgumentPreviewsMatchLateIndexByItemID(t *testing.T) {
	events := []string{
		`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":4,"item_id":"fc_a","delta":"{}"}`,
		`{"type":"response.function_call_arguments.delta","output_index":4,"delta":"unmatched"}`,
		`{"type":"response.output_item.done","output_index":4,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"lookup","arguments":"{}"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_a","delta":"late"}`,
		// Only an added event can claim the index for subsequent fragments.
		`{"type":"response.output_item.added","output_index":4,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"count"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":9,"item_id":"fc_b","delta":"conflict"}`,
		`{"type":"response.function_call_arguments.delta","output_index":4,"delta":"{}"}`,
		`{"type":"response.output_item.done","output_index":4,"item":{"type":"function_call","call_id":"call_b","name":"count","arguments":"{}"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":4,"delta":"late"}`,
		emptyCompletedEvent,
	}
	baseline := collectStream(t, events...)
	require.Len(t, baseline, 1)
	require.Nil(t, baseline[0].Error)
	require.Len(t, baseline[0].Choices[0].Message.ToolCalls, 2)

	got := collectStreamWithOptions(t, []Option{WithShowToolCallDelta(true)}, events...)
	require.Len(t, got, 3)
	for i, id := range []string{"call_a", "call_b"} {
		calls := got[i].Choices[0].Delta.ToolCalls
		require.Len(t, calls, 1)
		require.Equal(t, id, calls[0].ID)
		require.Equal(t, "{}", string(calls[0].Function.Arguments))
		require.Equal(t, intPtr(i), calls[0].Index)
	}
	require.Nil(t, got[2].Error)
	require.Equal(t, baseline[0].Choices[0].Message, got[2].Choices[0].Message)
}

func TestStreamToolArgumentPreviewsIgnoreUnmatchedFragments(t *testing.T) {
	got := collectStreamWithOptions(t, []Option{WithShowToolCallDelta(true)},
		`{"type":"response.function_call_arguments.delta","item_id":"unknown","output_index":0,"delta":"unknown"}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a","call_id":"call_a","name":"lookup"}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"b","call_id":"call_b","name":"count"}}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"c","name":"incomplete"}}`,
		`{"type":"response.output_item.added","output_index":3,"item":{"type":"function_call","id":"d","call_id":42,"name":"lookup"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"d","delta":"invalid call ID"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"a","delta":""}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"b","delta":"conflict"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"a","delta":42}`,
		`{"type":"response.function_call_arguments.delta","item_id":"c","delta":"missing identity"}`,
		`{"type":"response.function_call_arguments.delta","delta":"no target"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"b","delta":"{}"}`,
		`{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"server_error","message":"failed"}}}`,
	)
	require.Len(t, got, 3)
	require.Equal(t, "call_a", got[0].Choices[0].Delta.ToolCalls[0].ID)
	require.Equal(t, "call_b", got[1].Choices[0].Delta.ToolCalls[0].ID)
	require.NotNil(t, got[2].Error)
	require.Empty(t, got[2].Choices)
}
