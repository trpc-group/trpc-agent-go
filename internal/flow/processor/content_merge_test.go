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
	firstLatest := p.rearrangeAsyncFuncRespHist(snapshot)
	secondLatest := p.rearrangeAsyncFuncRespHist(snapshot)
	require.Len(t, firstLatest, 2)
	require.Len(t, secondLatest, 2)
	assert.NotSame(t, respX.Response, firstLatest[1].Response)
	assert.Equal(t, []string{"call_x", "call_y"}, firstLatest[1].GetToolResultIDs())
	assert.Equal(t, []string{"call_x", "call_y"}, secondLatest[1].GetToolResultIDs())
	require.Len(t, respX.Response.Choices, 1)

	// Replaying a projected round must also keep the original events untouched.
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

func Test_rearrangeAsyncFuncRespHist_MergesBetweenCallAndLatest(t *testing.T) {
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
	out := p.rearrangeAsyncFuncRespHist(events)

	// Expect: [toolCall, merged(tool results for a,b)], unrelated events removed in between for latest rearrangement
	assert.Len(t, out, 2)
	assert.True(t, out[0].IsToolCallResponse(), "first should remain the tool call")
	assert.True(t, out[1].IsToolResultResponse(), "second should be merged tool result")
	assert.ElementsMatch(t, []string{"a", "b"}, out[1].GetToolResultIDs())
	assert.Len(t, out[1].Response.Choices, 2, "merged choices should contain all matched results from the tool-call round")
}

func Test_rearrangeAsyncFuncRespHist_NoMatchingCall_KeepsOtherMessages(t *testing.T) {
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
	out := p.rearrangeAsyncFuncRespHist([]event.Event{plain, respX})
	require.Equal(t, []event.Event{plain}, out)
}

func Test_rearrangeAsyncFuncRespHist_LatestNotToolResult_ReturnsOriginal(t *testing.T) {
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
	out := p.rearrangeAsyncFuncRespHist([]event.Event{plain1, plain2})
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
		for _, resultRun := range []string{"call-run", "marked-call", "resume-run", "marked-resume"} {
			call := toolTranscriptTestEvent("call-run", "parent", testCallMessage(t, native, "", "member"), "")
			task := toolTranscriptTestEvent(resultRun, "child", model.NewUserMessage("private member task"), "")
			task.Author = "user"
			task.ParentInvocationID = "parent"
			reply := toolTranscriptTestEvent(resultRun, "child", model.NewAssistantMessage("private intermediate reply"), "")
			reply.ParentInvocationID = "parent"
			result := toolTranscriptTestEvent(resultRun, "parent", model.NewToolMessage("member", "lookup", "final member result"), model.ObjectTypeToolResponse)
			if resultRun == "resume-run" || resultRun == "marked-resume" {
				task.ParentInvocationID, reply.ParentInvocationID, result.InvocationID = "resume-parent", "resume-parent", "resume-parent"
			} else {
				call.RequestID = resultRun
			}
			if !native && (resultRun == "marked-resume" || resultRun == "marked-call") {
				call.ID = "original-call"
				toolresultround.SetSource(&call, call.ID)
				toolresultround.SetSource(&result, call.ID)
			}
			events := []event.Event{call, task, reply, result}
			p := NewContentRequestProcessor()
			got := p.rearrangeAsyncFuncRespHist(events)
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

func TestToolResultPrefersInvocationForReusedID(t *testing.T) {
	call := func(inv string, ids ...string) event.Event {
		return toolTranscriptTestEvent("req-"+inv, inv, testCallMessage(t, false, "", ids...), "")
	}
	result := func(inv, id, content string) event.Event {
		return toolTranscriptTestEvent("req-"+inv, inv, model.NewToolMessage(id, "lookup", content), model.ObjectTypeToolResponse)
	}
	p := NewContentRequestProcessor()
	old, current := call("a", "x"), call("c", "x")
	a, c := result("a", "x", "A"), result("c", "x", "C")
	for _, tc := range []struct {
		name   string
		events []event.Event
		want   []string
	}{
		{"late first", []event.Event{old, current, a, c}, []string{"C"}},
		{"current first", []event.Event{old, current, c, a}, []string{"C"}},
		{"mixed tail", []event.Event{old, call("c", "x", "y"), result("c", "y", "Y"), a, c}, []string{"Y", "C"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := p.rearrangeAsyncFuncRespHist(tc.events)
			require.Len(t, got, 4)
			require.Equal(t, "A", got[1].Choices[0].Message.Content)
			var values []string
			for _, choice := range got[3].Choices {
				values = append(values, choice.Message.Content)
			}
			require.Equal(t, tc.want, values)
		})
	}
	for _, tc := range []struct{ name, inv, req string }{
		{"no metadata", "", ""},
		{"external result", "resume", "new-request"},
		{"conflicting request", "a", "other-request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := c
			r.InvocationID, r.RequestID = tc.inv, tc.req
			// A bare ID can still resolve a single candidate. With two
			// indistinguishable calls it must not claim the newer one.
			got := p.rearrangeAsyncFuncRespHist([]event.Event{current, r})
			require.Len(t, got, 2)
			require.Equal(t, "C", got[1].Choices[0].Message.Content)
			require.Empty(t, toolResponseMatchesByCallEvent([]event.Event{old, current, r}))
		})
	}
	t.Run("no request IDs", func(t *testing.T) {
		first, second, late := old, current, a
		first.RequestID, second.RequestID, late.RequestID = "", "", ""
		got := toolResponseMatchesByCallEvent([]event.Event{first, second, late})
		require.Contains(t, got, 0)
		require.NotContains(t, got, 1)
	})
	t.Run("duplicate ID in one batch is consumed once", func(t *testing.T) {
		got := toolResponseMatchesByCallEvent([]event.Event{call("a", "x", "x"), a, a})
		require.Len(t, got[0], 1)
	})
	t.Run("multiple same-round candidates", func(t *testing.T) {
		got := toolResponseMatchesByCallEvent([]event.Event{old, old, current, a})
		require.Empty(t, got)
	})
}

func TestToolResultSourceSurvivesReplay(t *testing.T) {
	call := func(id string) event.Event {
		e := toolTranscriptTestEvent(id, id, testCallMessage(t, false, "", "shared"), "")
		e.ID = id
		return e
	}
	result := func(value string) event.Event {
		return toolTranscriptTestEvent("resume", "resume",
			model.NewToolMessage("shared", "lookup", value), model.ObjectTypeToolResponse)
	}
	old, newer := call("old"), call("new")
	resumed, current := result("first"), result("second")
	toolresultround.SetSource(&resumed, old.ID)

	t.Run("legacy call without marker", func(t *testing.T) {
		got := toolResponseMatchesByCallEvent([]event.Event{old, newer, resumed})
		require.Contains(t, got, 0)
		require.NotContains(t, got, 1)
	})
	toolresultround.SetSource(&old, old.ID)
	toolresultround.SetSource(&newer, newer.ID)
	old = *old.Clone()
	require.NotEqual(t, "old", old.ID)
	t.Run("clone and persistence", func(t *testing.T) {
		// Even results with identical execution metadata can have different origins.
		events := persistTestEvents(t, []event.Event{old, newer, resumed, current})
		p := NewContentRequestProcessor()
		got := p.rearrangeAsyncFuncRespHist(events)
		require.Len(t, got, 4)
		require.Equal(t, "first", got[1].Choices[0].Message.Content)
		require.Equal(t, "second", got[3].Choices[0].Message.Content)
	})
	t.Run("filtered source", func(t *testing.T) {
		got := toolResponseMatchesByCallEventFiltered([]event.Event{old, newer, resumed, current},
			func(i int, _ event.Event) bool { return i != 0 })
		require.Len(t, got, 1)
		require.Equal(t, 3, got[1][0].eventIndex)
	})
	t.Run("already answered", func(t *testing.T) {
		got := toolResponseMatchesByCallEvent([]event.Event{old, newer, resumed, resumed, current})
		require.Len(t, got[0], 1)
		require.Equal(t, 4, got[1][0].eventIndex)
	})
	t.Run("legacy direct result after resume of the same call", func(t *testing.T) {
		retry := result("resumed")
		toolresultround.SetSource(&retry, newer.ID)
		direct := result("late")
		direct.InvocationID, direct.RequestID = newer.InvocationID, newer.RequestID
		got := toolResponseMatchesByCallEvent([]event.Event{old, newer, retry, direct})
		require.Len(t, got, 1)
		require.Len(t, got[1], 1)
		require.Equal(t, 2, got[1][0].eventIndex)
	})
	t.Run("source must precede the result", func(t *testing.T) {
		require.Empty(t, toolResponseMatchesByCallEvent([]event.Event{newer, resumed, old}))
	})
	t.Run("different tool in the same batch", func(t *testing.T) {
		other := call("old")
		other.Choices[0].Message.ToolCalls[0].ID = "other"
		require.Empty(t, toolResponseMatchesByCallEvent([]event.Event{other, newer, resumed}))
	})
	t.Run("invalid source", func(t *testing.T) {
		invalid := result("invalid")
		toolresultround.SetSource(&invalid, "")
		require.Empty(t, toolResponseMatchesByCallEvent([]event.Event{old, newer, invalid}))
	})
}

func TestResumedAgentToolBranches(t *testing.T) {
	call := func(id string, tools ...string) event.Event {
		e := toolTranscriptTestEvent(id, id, testCallMessage(t, false, "", tools...), "")
		e.ID = id
		toolresultround.SetSource(&e, id)
		return e
	}
	result := func(inv, source, toolID, value string) event.Event {
		e := toolTranscriptTestEvent(inv, inv, model.NewToolMessage(toolID, "member", value), model.ObjectTypeToolResponse)
		e.ID = value
		if source != "" {
			toolresultround.SetSource(&e, source)
		}
		return e
	}
	child := func(inv, parent, trigger string) event.Event {
		e := toolTranscriptTestEvent("resume", inv, model.NewAssistantMessage(inv), "")
		e.ParentInvocationID = parent
		e.ParentMetadata = &event.ParentInvocationMetadata{TriggerType: event.TriggerTypeToolCall, TriggerID: trigger}
		return e
	}
	project := func(events []event.Event, sources choiceSourceEventIDs) []event.Event {
		return projectToolResponses(events, toolResponseMatchesByCallEvent(events), sources, nil)
	}
	parent := call("parent", "a", "b")
	a, b := child("first", "resume", "a"), child("second", "resume", "b")
	ra := result("resume", "parent", "a", "one")

	t.Run("child input saved before its parent call", func(t *testing.T) {
		input := child("early", "parent", "a")
		input.Author = "user"
		input.Choices[0].Message = model.NewUserMessage("member task")
		peer := child("peer", "parent", "b")
		older := child("earlier", "parent", "a")
		user := toolTranscriptTestEvent("parent", "parent", model.NewUserMessage("request"), "")
		user.Author = "user"
		reply := result("parent", "", "a", "answer")
		events := []event.Event{older, user, input, peer, parent, reply}
		require.Equal(t, []event.Event{older, user, peer, parent, reply}, project(events, nil))
	})

	t.Run("later user turns retain shared history", func(t *testing.T) {
		next := toolTranscriptTestEvent("next", "next", model.NewUserMessage("next question"), "")
		next.Author = "user"
		got := project([]event.Event{parent, a, ra, next}, nil)
		require.Equal(t, []event.Event{parent, ra, a, next}, got)
	})

	t.Run("parallel branches and descendants", func(t *testing.T) {
		grand := child("grand", "first", "nested")
		leaf := child("leaf", "grand", "deep")
		peer := child("peer", "other", "a")
		transfer := child("handoff", "resume", "a")
		transfer.ParentMetadata.TriggerType = event.TriggerTypeTransfer
		// Descendants can arrive before an event identifying their parent.
		events := []event.Event{parent, leaf, a, peer, b, grand, transfer, ra}
		before := append([]event.Event(nil), events...)
		require.Equal(t, []event.Event{parent, ra, peer, b, transfer}, project(events, nil))
		require.Equal(t, before, events)
		first := result("resume", "parent", "a", "one")
		second := result("resume", "parent", "b", "two")
		toolresultround.Mark(&second, true)
		toolresultround.Mark(&first, false)
		sources := make(choiceSourceEventIDs)
		got := project([]event.Event{parent, a, b, second, grand, leaf, first}, sources)
		require.Len(t, got, 2)
		require.Equal(t, []string{"a", "b"}, got[1].GetToolResultIDs())
		require.Equal(t, []string{"one", "two"}, sources[got[1].Response])
	})

	t.Run("mixed origins preserve independent late results", func(t *testing.T) {
		old := call("old", "a", "x")
		user := toolTranscriptTestEvent("user", "user", model.NewUserMessage("another order"), "")
		user.Author = "user"
		late := result("old", "", "a", "late")
		extra := result("another-resume", "old", "x", "extra")
		for _, tail := range [][]event.Event{{late, extra, ra}, {ra, extra, late}} {
			input := append([]event.Event{old, user, parent, a, b}, tail...)
			got := project(input, nil)
			require.Len(t, got, 6)
			require.Equal(t, old, got[0])
			values := make(map[string]string)
			for _, choice := range got[1].Choices {
				values[choice.Message.ToolID] = choice.Message.Content
			}
			require.Equal(t, map[string]string{"a": "late", "x": "extra"}, values)
			require.Equal(t, []event.Event{user, parent, ra, b}, got[2:])
		}
	})

	t.Run("nested tool reuses the parent ID", func(t *testing.T) {
		nested := call("inner", "a")
		nested.InvocationID, nested.ParentInvocationID, nested.ParentMetadata = a.InvocationID, a.ParentInvocationID, a.ParentMetadata
		inner := result("first", "", "a", "inner result")
		inner.ParentInvocationID, inner.ParentMetadata = a.ParentInvocationID, a.ParentMetadata
		got := project([]event.Event{parent, a, nested, inner, ra}, nil)
		require.Equal(t, []event.Event{parent, ra}, got)
	})

	t.Run("overlapping branches with the same ID", func(t *testing.T) {
		old := call("old", "a")
		newer := call("new", "a")
		user := toolTranscriptTestEvent("new", "new", model.NewUserMessage("new order"), "")
		user.Author = "user"
		next := child("other", "new", "a")
		late := result("resume", "old", "a", "old value")
		current := result("new", "", "a", "new value")
		for _, tail := range [][]event.Event{{late, current}, {current, late}} {
			input := append([]event.Event{old, a, user, newer, next}, tail...)
			require.Equal(t, []event.Event{old, late, user, newer, current}, project(input, nil))
		}
	})

	t.Run("ambiguous child and unrelated history stay visible", func(t *testing.T) {
		unknown := child("unknown", "resume", "")
		unknown.ParentMetadata = nil
		past := child("past", "resume", "a")
		prior := toolTranscriptTestEvent("earlier", "earlier", model.NewUserMessage("history"), "")
		prior.Author = "user"
		input := []event.Event{past, prior, parent, unknown, a, ra}
		require.Equal(t, []event.Event{past, prior, parent, ra, unknown}, project(input, nil))
	})

	t.Run("unmatched results do not authorize cleanup", func(t *testing.T) {
		for _, source := range []string{"missing", ""} {
			wrong := result("resume", "parent", "a", "ignored")
			toolresultround.SetSource(&wrong, source)
			require.Equal(t, []event.Event{parent, a}, project([]event.Event{parent, a, wrong}, nil))
		}
	})
}

func TestLegacyResultWaitsForStrongerMatches(t *testing.T) {
	call := func(id string, ids ...string) event.Event {
		e := toolTranscriptTestEvent(id, id, testCallMessage(t, false, "", ids...), "")
		e.ID = id
		return e
	}
	result := func(inv, id string) event.Event {
		return toolTranscriptTestEvent(inv, inv, model.NewToolMessage(id, "lookup", inv), model.ObjectTypeToolResponse)
	}
	a, c := call("A", "x"), call("C", "x")
	late := result("resume", "x")
	t.Run("later explicit source", func(t *testing.T) {
		strong := result("other", "x")
		toolresultround.SetSource(&strong, c.ID)
		got := toolResponseMatchesByCallEvent([]event.Event{a, c, late, strong})
		require.Equal(t, []matchedToolResponseEvent{{2, []int{0}}}, got[0])
		require.Equal(t, []matchedToolResponseEvent{{3, []int{0}}}, got[1])
	})
	t.Run("no future call", func(t *testing.T) {
		got := toolResponseMatchesByCallEvent([]event.Event{a, late, c, result("A", "x")})
		require.Equal(t, []matchedToolResponseEvent{{3, []int{0}}}, got[0])
		require.Empty(t, got[2])
	})
	t.Run("two ambiguous results", func(t *testing.T) {
		other := result("another", "x")
		require.Empty(t, toolResponseMatchesByCallEvent([]event.Event{a, c, late, other}))
		require.Empty(t, toolResponseMatchesByCallEvent([]event.Event{a, late, other}))
	})
	t.Run("sequential external results", func(t *testing.T) {
		got := toolResponseMatchesByCallEvent([]event.Event{a, late, c, result("another", "x")})
		require.Equal(t, []matchedToolResponseEvent{{1, []int{0}}}, got[0])
		require.Equal(t, []matchedToolResponseEvent{{3, []int{0}}}, got[2])
	})
	t.Run("mixed event and choice ordering", func(t *testing.T) {
		old := call("A", "x", "y", "z")
		mixed := result("resume", "y")
		mixed.Choices = append(mixed.Choices, late.Choices[0])
		got := toolResponseMatchesByCallEvent([]event.Event{old, c, mixed, result("A", "z"), result("C", "x")})
		require.Equal(t, []matchedToolResponseEvent{{2, []int{0, 1}}, {3, []int{0}}}, got[0])
		require.Equal(t, []matchedToolResponseEvent{{4, []int{0}}}, got[1])
	})
	t.Run("filtered result cannot resolve ambiguity", func(t *testing.T) {
		got := toolResponseMatchesByCallEventFiltered([]event.Event{a, c, late, result("C", "x")},
			func(i int, _ event.Event) bool { return i != 3 })
		require.Empty(t, got)
	})
}
