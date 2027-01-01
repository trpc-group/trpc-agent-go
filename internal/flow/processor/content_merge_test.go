//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func Test_mergeFunctionResponseEvents_FiltersAndPreservesToolIDs(t *testing.T) {
	p := NewContentRequestProcessor()

	evt1 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "tool_a",
						Content: "A ok",
					},
				},
				{
					// Should be filtered out (no ToolID)
					Message: model.Message{
						Role:    model.RoleTool,
						Content: "missing id",
					},
				},
			},
		},
	}
	evt2 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					// Should be filtered out (empty content)
					Message: model.Message{
						Role:   model.RoleTool,
						ToolID: "tool_b",
					},
				},
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "tool_b",
						Content: "B ok",
					},
				},
			},
		},
	}
	evt3 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "tool_c",
						Content: "C ok",
					},
				},
			},
		},
	}

	merged := p.mergeFunctionResponseEvents([]event.Event{evt1, evt2, evt3})
	assert.NotNil(t, merged.Response, "merged response should not be nil")
	assert.Len(t, merged.Response.Choices, 3, "only 3 valid tool result choices should remain")
	gotIDs := merged.GetToolResultIDs()
	assert.ElementsMatch(t, []string{"tool_a", "tool_b", "tool_c"}, gotIDs)
	contents := []string{
		merged.Response.Choices[0].Message.Content,
		merged.Response.Choices[1].Message.Content,
		merged.Response.Choices[2].Message.Content,
	}
	assert.ElementsMatch(t, []string{"A ok", "B ok", "C ok"}, contents)
}

func Test_mergeFunctionResponseEvents_DoesNotMutateInputEvents(t *testing.T) {
	p := NewContentRequestProcessor()

	call := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{ID: "call_x", Type: "function", Function: model.FunctionDefinitionParam{Name: "fn_x"}},
							{ID: "call_y", Type: "function", Function: model.FunctionDefinitionParam{Name: "fn_y"}},
						},
					},
				},
			},
		},
	}
	respX := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "call_x",
						Content: "x ok",
					},
				},
			},
		},
	}
	respY := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "call_y",
						Content: "y ok",
					},
				},
			},
		},
	}

	merged := p.mergeFunctionResponseEvents([]event.Event{respX, respY})
	require.NotNil(t, merged.Response)
	assert.NotSame(t, respX.Response, merged.Response)
	require.Len(t, merged.Response.Choices, 2)
	assert.Equal(t, []string{"call_x", "call_y"}, merged.GetToolResultIDs())

	// Original events must remain untouched.
	require.Len(t, respX.Response.Choices, 1)
	assert.Equal(t, "call_x", respX.Response.Choices[0].Message.ToolID)
	require.Len(t, respY.Response.Choices, 1)
	assert.Equal(t, "call_y", respY.Response.Choices[0].Message.ToolID)

	// Re-running latest rearrangement on the same snapshot must stay idempotent
	// without mutating respX or duplicating choices from prior passes.
	snapshot := []event.Event{call, respX, respY}
	firstLatest := p.rearrangeLatestFuncResp(snapshot)
	secondLatest := p.rearrangeLatestFuncResp(snapshot)
	require.Len(t, firstLatest, 2)
	require.Len(t, secondLatest, 2)
	assert.NotSame(t, respX.Response, firstLatest[1].Response)
	assert.Equal(t, []string{"call_x", "call_y"}, firstLatest[1].GetToolResultIDs())
	assert.Equal(t, []string{"call_x", "call_y"}, secondLatest[1].GetToolResultIDs())
	require.Len(t, respX.Response.Choices, 1)

	// Running async rearrangement after latest rearrangement (and directly on
	// the original snapshot) must also keep original events untouched.
	firstAsync := p.rearrangeAsyncFuncRespHist(firstLatest)
	secondAsync := p.rearrangeAsyncFuncRespHist(snapshot)
	require.Len(t, firstAsync, 2)
	require.Len(t, secondAsync, 2)
	assert.Equal(t, []string{"call_x", "call_y"}, firstAsync[1].GetToolResultIDs())
	assert.Equal(t, []string{"call_x", "call_y"}, secondAsync[1].GetToolResultIDs())
	require.Len(t, respX.Response.Choices, 1)
}

func Test_mergeFunctionResponseEvents_HandlesNilResponse(t *testing.T) {
	p := NewContentRequestProcessor()

	nilEvt := event.Event{Author: "assistant"}
	respEvt := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Object: model.ObjectTypeToolResponse,
			Model:  "test-model",
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "tool_a",
						Content: "A ok",
					},
				},
			},
		},
	}

	merged := p.mergeFunctionResponseEvents([]event.Event{nilEvt, respEvt})
	require.NotNil(t, merged.Response)
	assert.NotSame(t, respEvt.Response, merged.Response)
	assert.Equal(t, model.ObjectTypeToolResponse, merged.Response.Object)
	assert.Equal(t, "test-model", merged.Response.Model)
	assert.Equal(t, []string{"tool_a"}, merged.GetToolResultIDs())
	assert.Nil(t, nilEvt.Response)

	allNilMerged := p.mergeFunctionResponseEvents([]event.Event{nilEvt})
	assert.Nil(t, allNilMerged.Response)
}

func Test_rearrangeLatestFuncResp_MergesBetweenCallAndLatest(t *testing.T) {
	p := NewContentRequestProcessor()

	toolCall := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{ID: "a", Function: model.FunctionDefinitionParam{Name: "calc"}},
							{ID: "b", Function: model.FunctionDefinitionParam{Name: "calc"}},
						},
					},
				},
			},
		},
	}
	unrelated1 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleAssistant, Content: "thinking..."}},
			},
		},
	}
	respA := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "a", Content: "A=1"}},
			},
		},
	}
	unrelated2 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleAssistant, Content: "more..."}},
			},
		},
	}
	// Latest event is a tool result for "b"
	respB := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "b", Content: "B=2"}},
			},
		},
	}

	events := []event.Event{toolCall, unrelated1, respA, unrelated2, respB}
	out := p.rearrangeLatestFuncResp(events)

	// Expect: [toolCall, merged(tool results for a,b)], unrelated events removed in between for latest rearrangement
	assert.Len(t, out, 2)
	assert.True(t, out[0].IsToolCallResponse(), "first should remain the tool call")
	assert.True(t, out[1].IsToolResultResponse(), "second should be merged tool result")
	assert.ElementsMatch(t, []string{"a", "b"}, out[1].GetToolResultIDs())
	assert.Len(t, out[1].Response.Choices, 2, "merged choices should contain all matched results from the tool-call round")
}

func Test_rearrangeLatestFuncResp_NoMatchingCall_ReturnsOriginal(t *testing.T) {
	p := NewContentRequestProcessor()

	// Latest is a tool result, but there is no preceding matching tool call for that ID
	respX := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "x", Content: "X=9"}},
			},
		},
	}
	plain := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleAssistant, Content: "msg"}},
			},
		},
	}
	out := p.rearrangeLatestFuncResp([]event.Event{plain, respX})
	assert.Equal(t, 2, len(out))
	assert.Equal(t, "msg", out[0].Choices[0].Message.Content)
	assert.Equal(t, "x", out[1].GetToolResultIDs()[0])
}

func TestToolResultUserMessagesKeepTheirReceipt(t *testing.T) {
	processor := NewContentRequestProcessor()
	assistant := event.Event{Response: &model.Response{Choices: []model.Choice{{
		Message: model.Message{
			Role:      model.RoleAssistant,
			ToolCalls: []model.ToolCall{{ID: "first"}, {ID: "second"}},
		},
	}}}}
	first := model.Message{Role: model.RoleTool, ToolID: "first", Content: "first result"}
	second := model.Message{Role: model.RoleTool, ToolID: "second", Content: "second result"}
	unmatched := model.Message{Role: model.RoleUser, ToolID: "second"}
	unmatched.AddImageURL("https://example.test/unmatched.png", "")
	attached := model.Message{Role: model.RoleUser}
	attached.AddImageURL("https://example.test/second.png", "")

	events := []event.Event{
		assistant,
		{Response: &model.Response{Choices: []model.Choice{{Message: first}, {Message: unmatched}}}},
		{Response: &model.Response{Choices: []model.Choice{{Message: second}, {Message: attached}}}},
	}
	projected := processor.rearrangeAsyncFuncRespHist(processor.rearrangeLatestFuncResp(events))
	require.Len(t, projected, 2)
	require.Equal(t, []model.Choice{{Message: first}, {Message: second}, {Message: attached}}, projected[1].Choices)
	require.Equal(t, []model.Choice{{Message: first}, {Message: unmatched}}, events[1].Choices)
}

func TestToolResultAttachmentsPreserveSourceEvents(t *testing.T) {
	p := NewContentRequestProcessor()
	call := event.Event{Response: &model.Response{Choices: []model.Choice{{
		Message: model.Message{
			Role:      model.RoleAssistant,
			ToolCalls: []model.ToolCall{{ID: "a"}, {ID: "b"}},
		},
	}}}}
	result := func(index int, id string) event.Event {
		image := model.Message{Role: model.RoleUser}
		image.AddImageURL("https://example.test/"+id+".png", "")
		return event.Event{ID: "result-" + id, Response: &model.Response{Choices: []model.Choice{
			{Index: index, Message: model.Message{Role: model.RoleTool, ToolID: id, Content: id}},
			{Index: index, Message: image},
		}}}
	}
	a, b := result(0, "a"), result(1, "b")
	toolresultround.Mark(&b, true)
	toolresultround.Mark(&a, false)

	sources := make(choiceSourceEventIDs)
	events := p.rearrangeLatestFuncRespWithSources([]event.Event{call, b, a}, sources)
	projected := p.rearrangeAsyncFuncRespHistWithSources(events, sources)
	require.Len(t, projected, 2)
	require.Equal(t, []model.Choice{a.Choices[0], b.Choices[0], a.Choices[1], b.Choices[1]}, projected[1].Choices)
	require.Equal(t, []string{a.ID, b.ID, a.ID, b.ID}, sources[projected[1].Response])
}

func Test_rearrangeLatestFuncResp_LatestNotToolResult_ReturnsOriginal(t *testing.T) {
	p := NewContentRequestProcessor()

	plain1 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{{Message: model.Message{Role: model.RoleAssistant, Content: "m1"}}},
		},
	}
	plain2 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{{Message: model.Message{Role: model.RoleAssistant, Content: "m2"}}},
		},
	}
	out := p.rearrangeLatestFuncResp([]event.Event{plain1, plain2})
	assert.Equal(t, 2, len(out))
	assert.Equal(t, "m1", out[0].Choices[0].Message.Content)
	assert.Equal(t, "m2", out[1].Choices[0].Message.Content)
}

func Test_rearrangeAsyncFuncRespHist_MergesSeparateResponseEvents(t *testing.T) {
	p := NewContentRequestProcessor()

	call := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{ID: "t1", Function: model.FunctionDefinitionParam{Name: "calc"}},
							{ID: "t2", Function: model.FunctionDefinitionParam{Name: "calc"}},
						},
					},
				},
			},
		},
	}
	resp1 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "t2", Content: "r2"}},
			},
		},
	}
	toolresultround.Mark(&resp1, true)
	resp2 := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "t1", Content: "r1"}},
			},
		},
	}
	toolresultround.Mark(&resp2, false)

	out := p.rearrangeAsyncFuncRespHist([]event.Event{call, resp1, resp2})
	assert.Len(t, out, 2, "call + merged response")
	assert.True(t, out[0].IsToolCallResponse())
	assert.True(t, out[1].IsToolResultResponse())
	assert.Equal(t, []string{"t1", "t2"}, out[1].GetToolResultIDs())
	assert.Len(t, out[1].Response.Choices, 2)
}

func Test_rearrangeAsyncFuncRespHist_PreservesContentPartsResults(t *testing.T) {
	p := NewContentRequestProcessor()
	part1 := "result 1"
	part2 := "result 2"
	call := event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{ID: "call-1"},
				{ID: "call-2"},
			},
		}}},
	}}
	result2 := event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.Message{
			Role:   model.RoleTool,
			ToolID: "call-2",
			ContentParts: []model.ContentPart{{
				Type: model.ContentTypeText,
				Text: &part2,
			}},
		}}},
	}}
	toolresultround.Mark(&result2, true)
	result1 := event.Event{Response: &model.Response{
		Choices: []model.Choice{{Delta: model.Message{
			Role:   model.RoleTool,
			ToolID: "call-1",
			ContentParts: []model.ContentPart{{
				Type: model.ContentTypeText,
				Text: &part1,
			}},
		}}},
	}}
	toolresultround.Mark(&result1, false)

	out := p.rearrangeAsyncFuncRespHist(
		[]event.Event{call, result2, result1},
	)

	require.Len(t, out, 2)
	require.Equal(t, []string{"call-1", "call-2"}, out[1].GetToolResultIDs())
	require.Len(t, out[1].Response.Choices, 2)
	assert.Equal(
		t,
		[]model.ContentPart{{
			Type: model.ContentTypeText,
			Text: &part1,
		}},
		out[1].Response.Choices[0].Delta.ContentParts,
	)
	assert.Equal(
		t,
		[]model.ContentPart{{
			Type: model.ContentTypeText,
			Text: &part2,
		}},
		out[1].Response.Choices[1].Message.ContentParts,
	)
}

func Test_rearrangeAsyncFuncRespHist_UnmarkedResultsKeepArrivalOrder(
	t *testing.T,
) {
	p := NewContentRequestProcessor()
	call := event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{ID: "call-a"},
				{ID: "call-b"},
			},
		}}},
	}}
	resultB := event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.NewToolMessage(
			"call-b",
			"tool-b",
			"result b",
		)}},
	}}
	resultA := event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.NewToolMessage(
			"call-a",
			"tool-a",
			"result a",
		)}},
	}}

	out := p.rearrangeAsyncFuncRespHist(
		[]event.Event{call, resultB, resultA},
	)

	require.Len(t, out, 2)
	require.Equal(
		t,
		[]string{"call-b", "call-a"},
		out[1].GetToolResultIDs(),
	)
}

func Test_rearrangeAsyncFuncRespHist_OmitsIncompleteToolRound(t *testing.T) {
	p := NewContentRequestProcessor()

	call := event.Event{
		Author:       "assistant",
		InvocationID: "interrupted-invocation",
		RequestID:    "interrupted-request",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleAssistant,
					Content: "I will check both sources.",
					ToolCalls: []model.ToolCall{
						{
							ID: "call-a",
							Function: model.FunctionDefinitionParam{
								Name: "lookup",
							},
						},
						{
							ID: "call-b",
							Function: model.FunctionDefinitionParam{
								Name: "lookup",
							},
						},
					},
				},
			}},
		},
	}
	partialResult := event.Event{
		Author:       "assistant",
		InvocationID: "interrupted-invocation",
		RequestID:    "interrupted-request",
		Response: &model.Response{
			Object: model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Message: model.NewToolMessage(
					"call-a",
					"lookup",
					"partial result",
				),
			}},
		},
	}
	toolresultround.Mark(&partialResult, true)
	nextUser := event.Event{
		Author: "user",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.NewUserMessage("continue"),
			}},
		},
	}

	out := p.rearrangeAsyncFuncRespHist(
		[]event.Event{call, partialResult, nextUser},
	)

	require.Len(t, out, 2)
	assert.False(t, out[0].IsToolCallResponse())
	assert.Equal(
		t,
		"I will check both sources.",
		out[0].Response.Choices[0].Message.Content,
	)
	assert.Empty(t, out[0].GetToolCallIDs())
	assert.Equal(
		t,
		model.RoleUser,
		out[1].Response.Choices[0].Message.Role,
	)
	for _, evt := range out {
		assert.False(t, evt.IsToolResultResponse())
	}
}

func Test_rearrangeAsyncFuncRespHist_OmitsIncompleteToolRoundWithoutResults(
	t *testing.T,
) {
	p := NewContentRequestProcessor()
	call := event.Event{
		Author:       "assistant",
		InvocationID: "interrupted-invocation",
		RequestID:    "interrupted-request",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleAssistant,
					Content: "I will check both sources.",
					ToolCalls: []model.ToolCall{
						{ID: "call-a"},
						{ID: "call-b"},
					},
				},
			}},
		},
	}
	terminalError := event.NewErrorEvent(
		call.InvocationID,
		call.Author,
		model.ErrorTypeFlowError,
		"tool round interrupted",
	)
	terminalError.RequestID = call.RequestID
	toolresultround.Mark(terminalError, true)
	nextUser := event.Event{
		Author: "user",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.NewUserMessage("continue"),
			}},
		},
	}

	out := p.rearrangeAsyncFuncRespHist(
		[]event.Event{call, *terminalError, nextUser},
	)

	require.Len(t, out, 3)
	assert.False(t, out[0].IsToolCallResponse())
	assert.Equal(
		t,
		"I will check both sources.",
		out[0].Response.Choices[0].Message.Content,
	)
	assert.Empty(t, out[0].GetToolCallIDs())
	assert.True(t, out[1].IsError())
	assert.Equal(t, nextUser, out[2])
	for _, evt := range out {
		assert.False(t, evt.IsToolResultResponse())
	}
}

func Test_rearrangeAsyncFuncRespHist_ReusedToolCallIDsStayInTheirRounds(t *testing.T) {
	p := NewContentRequestProcessor()

	firstCall := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{ID: "file_read:47", Function: model.FunctionDefinitionParam{Name: "file_read"}},
							{ID: "shell:49", Function: model.FunctionDefinitionParam{Name: "shell"}},
						},
					},
				},
			},
		},
	}
	firstFileResult := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "file_read:47", Content: "file result"}},
			},
		},
	}
	firstShellResult := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "shell:49", Content: "first shell result"}},
			},
		},
	}
	secondCall := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{ID: "shell:49", Function: model.FunctionDefinitionParam{Name: "shell"}},
						},
					},
				},
			},
		},
	}
	secondShellResult := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "shell:49", Content: "second shell result"}},
			},
		},
	}

	out := p.rearrangeAsyncFuncRespHist([]event.Event{
		firstCall,
		firstFileResult,
		firstShellResult,
		secondCall,
		secondShellResult,
	})

	assert.Len(t, out, 4, "each call round should keep only its own tool result event")
	assert.True(t, out[0].IsToolCallResponse())
	assert.True(t, out[1].IsToolResultResponse())
	assert.ElementsMatch(t, []string{"file_read:47", "shell:49"}, out[1].GetToolResultIDs())
	assert.Contains(t, []string{
		out[1].Response.Choices[0].Message.Content,
		out[1].Response.Choices[1].Message.Content,
	}, "first shell result")
	assert.NotContains(t, []string{
		out[1].Response.Choices[0].Message.Content,
		out[1].Response.Choices[1].Message.Content,
	}, "second shell result")
	assert.True(t, out[2].IsToolCallResponse())
	assert.True(t, out[3].IsToolResultResponse())
	assert.Equal(t, []string{"shell:49"}, out[3].GetToolResultIDs())
	assert.Equal(t, "second shell result", out[3].Response.Choices[0].Message.Content)
}

func Test_rearrangeAsyncFuncRespHist_FiltersMixedResponseEventAcrossRounds(t *testing.T) {
	p := NewContentRequestProcessor()

	firstCall := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{ID: "call_first", Function: model.FunctionDefinitionParam{Name: "first_tool"}},
						},
					},
				},
			},
		},
	}
	secondCall := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{ID: "call_second", Function: model.FunctionDefinitionParam{Name: "second_tool"}},
						},
					},
				},
			},
		},
	}
	mixedResult := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleTool, ToolID: "call_first", Content: "first result"}},
				{Message: model.Message{Role: model.RoleTool, ToolID: "call_second", Content: "second result"}},
			},
		},
	}

	out := p.rearrangeAsyncFuncRespHist([]event.Event{firstCall, secondCall, mixedResult})

	assert.Len(t, out, 4, "mixed tool result event should be split across matching rounds")
	assert.True(t, out[0].IsToolCallResponse())
	assert.True(t, out[1].IsToolResultResponse())
	assert.Equal(t, []string{"call_first"}, out[1].GetToolResultIDs())
	assert.Len(t, out[1].Response.Choices, 1)
	assert.Equal(t, "first result", out[1].Response.Choices[0].Message.Content)
	assert.True(t, out[2].IsToolCallResponse())
	assert.True(t, out[3].IsToolResultResponse())
	assert.Equal(t, []string{"call_second"}, out[3].GetToolResultIDs())
	assert.Len(t, out[3].Response.Choices, 1)
	assert.Equal(t, "second result", out[3].Response.Choices[0].Message.Content)
}

func TestLatestToolResultWithNestedWork(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, resultRun := range []string{"call-run", "resume-run"} {
			call := toolTranscriptTestEvent("call-run", "parent", testCallMessage(t, native, "", "member"), "")
			task := toolTranscriptTestEvent(resultRun, "child", model.NewUserMessage("private member task"), "")
			task.Author = "user"
			task.ParentInvocationID = "parent"
			reply := toolTranscriptTestEvent(resultRun, "child", model.NewAssistantMessage("private intermediate reply"), "")
			reply.ParentInvocationID = "parent"
			result := toolTranscriptTestEvent(resultRun, "parent", model.NewToolMessage("member", "lookup", "final member result"), model.ObjectTypeToolResponse)
			if resultRun == "resume-run" {
				task.ParentInvocationID, reply.ParentInvocationID, result.InvocationID = "resume-parent", "resume-parent", "resume-parent"
			}
			events := []event.Event{call, task, reply, result}
			p := NewContentRequestProcessor()
			got := p.rearrangeAsyncFuncRespHist(p.rearrangeLatestFuncResp(events))
			if native {
				require.Equal(t, events, got, "native=%t resultRun=%s", native, resultRun)
				continue
			}
			require.Len(t, got, 2, "native=%t resultRun=%s", native, resultRun)
			require.Equal(t, call, got[0])
			require.Equal(t, result.Choices, got[1].Choices)
		}
	}
}
