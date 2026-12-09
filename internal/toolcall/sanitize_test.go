//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package toolcall

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/util/message"
	agentlog "trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type stubTool struct {
	decl *tool.Declaration
}

func (s stubTool) Declaration() *tool.Declaration { return s.decl }

type sanitizeLogContextKey struct{}

func TestSanitizeMessagesWithTools_DowngradesInvalidToolCallAndResult(t *testing.T) {
	in := []model.Message{
		model.NewUserMessage("hi"),
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte("{a:1}"),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_1",
			ToolName: "test_tool",
			Content:  "tool error",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 3) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Equal(t, model.RoleUser, out[1].Role)
		assert.Contains(t, out[1].Content, invalidToolCallTag)
		assert.Equal(t, model.RoleUser, out[2].Role)
		assert.Contains(t, out[2].Content, invalidToolResultTag)
	}
	for _, msg := range out {
		assert.NotEqual(t, model.RoleTool, msg.Role)
		assert.Empty(t, msg.ToolCalls)
	}
}

func TestSanitizeMessagesWithTools_DowngradesEmptyToolNameAndResult(t *testing.T) {
	for _, name := range []string{"", " \t\n"} {
		t.Run(fmt.Sprintf("name_%q", name), func(t *testing.T) {
			in := []model.Message{
				{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID: "call_empty_name",
							Function: model.FunctionDefinitionParam{
								Name:      name,
								Arguments: []byte(`{"command":"pwd"}`),
							},
						},
					},
				},
				{
					Role:     model.RoleTool,
					ToolID:   "call_empty_name",
					ToolName: name,
					Content:  "tool error",
				},
			}

			out := SanitizeMessagesWithTools(context.Background(), in, nil)
			if assert.Len(t, out, 2) {
				assert.Equal(t, model.RoleUser, out[0].Role)
				assert.Contains(t, out[0].Content, invalidToolCallTag)
				assert.Contains(t, out[0].Content, errFunctionNameEmpty.Error())
				assert.Equal(t, model.RoleUser, out[1].Role)
				assert.Contains(t, out[1].Content, invalidToolResultTag)
			}
			for _, msg := range out {
				assert.NotEqual(t, model.RoleTool, msg.Role)
				assert.Empty(t, msg.ToolCalls)
			}
		})
	}
}

func TestSanitizeMessagesWithTools_WarnsOnDowngradeWithoutPayload(t *testing.T) {
	original := agentlog.WarnfContext
	var messages []string
	contextMatches := 0
	agentlog.WarnfContext = func(ctx context.Context, format string, args ...any) {
		if ctx.Value(sanitizeLogContextKey{}) == "request" {
			contextMatches++
		}
		messages = append(messages, fmt.Sprintf(format, args...))
	}
	defer func() {
		agentlog.WarnfContext = original
	}()
	ctx := context.WithValue(context.Background(), sanitizeLogContextKey{}, "request")
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_invalid",
					Function: model.FunctionDefinitionParam{
						Name:      "invalid_tool",
						Arguments: []byte("{SECRET_ARGS"),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_invalid",
			ToolName: "invalid_tool",
			Content:  "SECRET_RESULT",
		},
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_orphan",
					Function: model.FunctionDefinitionParam{
						Name:      "orphan_tool",
						Arguments: []byte(`{"secret":"SECRET_ORPHAN_ARGS"}`),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_orphan_result",
			ToolName: "orphan_result_tool",
			Content:  "SECRET_ORPHAN_RESULT",
		},
	}
	out := SanitizeMessagesWithTools(ctx, in, nil)
	assert.Len(t, out, 4)
	assert.Len(t, messages, 4)
	assert.Equal(t, 4, contextMatches)
	allLogs := strings.Join(messages, "\n")
	assert.Contains(t, allLogs, "downgraded invalid tool call")
	assert.Contains(t, allLogs, "downgraded invalid tool result")
	assert.Contains(t, allLogs, "downgraded orphan tool call")
	assert.Contains(t, allLogs, "downgraded orphan tool result")
	assert.Contains(t, allLogs, "call_invalid")
	assert.Contains(t, allLogs, "call_orphan")
	assert.Contains(t, allLogs, "invalid_tool")
	assert.Contains(t, allLogs, "orphan_tool")
	assert.NotContains(t, allLogs, "SECRET_ARGS")
	assert.NotContains(t, allLogs, "SECRET_RESULT")
	assert.NotContains(t, allLogs, "SECRET_ORPHAN_ARGS")
	assert.NotContains(t, allLogs, "SECRET_ORPHAN_RESULT")
}

func TestSanitizeMessagesWithTools_PreservesNilMessagesSlice(t *testing.T) {
	var in []model.Message
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	assert.Nil(t, out)
}

func TestSanitizeMessagesWithTools_PreservesEmptyMessagesSlice(t *testing.T) {
	in := make([]model.Message, 0)
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	assert.NotNil(t, out)
	assert.Len(t, out, 0)
}

func TestSanitizeMessagesWithTools_PreservesValidToolRound(t *testing.T) {
	in := []model.Message{
		model.NewUserMessage("hi"),
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`{"a":1}`),
					},
				},
			},
		},
		{
			Role:    model.RoleTool,
			ToolID:  "call_1",
			Content: `{"ok":true}`,
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 3) {
		assert.Equal(t, model.RoleAssistant, out[1].Role)
		if assert.Len(t, out[1].ToolCalls, 1) {
			assert.Equal(t, []byte(`{"a":1}`), out[1].ToolCalls[0].Function.Arguments)
		}
		assert.Equal(t, model.RoleTool, out[2].Role)
		assert.Equal(t, "call_1", out[2].ToolID)
	}
}

func TestSanitizeMessagesWithTools_DowngradesDuplicateToolResult(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`{"a":1}`),
					},
				},
			},
		},
		{
			Role:    model.RoleTool,
			ToolID:  "call_1",
			Content: "first result",
		},
		{
			Role:    model.RoleTool,
			ToolID:  "call_1",
			Content: "duplicate result",
		},
	}

	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 3) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "first result", out[1].Content)
		assert.Equal(t, model.RoleUser, out[2].Role)
		assert.Contains(t, out[2].Content, orphanToolResultTag)
		assert.Contains(t, out[2].Content, "duplicate result")
	}
}

func TestSanitizeMessagesWithTools_NormalizesEmptyArgumentsToEmptyObject(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "no_args_tool",
						Arguments: []byte(""),
					},
				},
			},
		},
		{
			Role:   model.RoleTool,
			ToolID: "call_1",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 2) && assert.Len(t, out[0].ToolCalls, 1) {
		assert.Equal(t, []byte("{}"), out[0].ToolCalls[0].Function.Arguments)
	}
}

func TestSanitizeMessagesWithTools_SplitsMixedValidityToolRound(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_ok",
					Function: model.FunctionDefinitionParam{
						Name:      "ok_tool",
						Arguments: []byte(`{"a":1}`),
					},
				},
				{
					ID: "call_bad",
					Function: model.FunctionDefinitionParam{
						Name:      "bad_tool",
						Arguments: []byte("not-json"),
					},
				},
			},
		},
		{
			Role:   model.RoleTool,
			ToolID: "call_ok",
		},
		{
			Role:    model.RoleTool,
			ToolID:  "call_bad",
			Content: "bad tool error",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 4) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		if assert.Len(t, out[0].ToolCalls, 1) {
			assert.Equal(t, "call_ok", out[0].ToolCalls[0].ID)
		}
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "call_ok", out[1].ToolID)
		assert.Equal(t, model.RoleUser, out[2].Role)
		assert.Contains(t, out[2].Content, invalidToolCallTag)
		assert.Equal(t, model.RoleUser, out[3].Role)
		assert.Contains(t, out[3].Content, invalidToolResultTag)
	}
}

func TestSanitizeMessagesWithToolsResult_TracksSplitRoundSources(t *testing.T) {
	in := []model.Message{
		model.NewUserMessage("start"),
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_ok",
					Function: model.FunctionDefinitionParam{
						Name:      "ok_tool",
						Arguments: []byte(`{"a":1}`),
					},
				},
				{
					ID: "call_bad",
					Function: model.FunctionDefinitionParam{
						Name:      "bad_tool",
						Arguments: []byte("not-json"),
					},
				},
			},
		},
		{Role: model.RoleTool, ToolID: "call_ok", Content: "ok"},
		{Role: model.RoleTool, ToolID: "call_bad", Content: "bad"},
	}

	result := SanitizeMessagesWithToolsResult(
		context.Background(),
		in,
		nil,
	)

	assert.Len(t, result.Messages, 5)
	assert.Equal(t, []int{0, 1, 2, 1, 3}, result.SourceIndexes)
}

func TestSanitizeMessagesWithToolsResultOmitsIdentitySources(t *testing.T) {
	in := []model.Message{
		model.NewUserMessage("start"),
		model.NewAssistantMessage("answer"),
	}

	result := SanitizeMessagesWithToolsResult(
		context.Background(),
		in,
		nil,
	)

	assert.Equal(t, in, result.Messages)
	assert.Nil(t, result.SourceIndexes)
}

func TestSanitizeMessagesWithToolsResultOmitsIdentityToolRoundSources(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID: "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"query":"benchmark"}`),
				},
			}},
		},
		model.NewToolMessage("call_1", "lookup", "result"),
	}

	result := SanitizeMessagesWithToolsResult(
		context.Background(),
		in,
		nil,
	)

	assert.Equal(t, in, result.Messages)
	assert.Nil(t, result.SourceIndexes)
}

func TestSanitizeMessagesWithTools_DowngradesOrphanToolResult(t *testing.T) {
	in := []model.Message{
		{
			Role:    model.RoleTool,
			ToolID:  "call_orphan",
			Content: "orphan",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 1) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, orphanToolResultTag)
	}
}

func TestSanitizeMessagesWithTools_DowngradesOrphanToolCall(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`"string"`),
					},
				},
			},
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 1) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, orphanToolCallTag)
		assert.Contains(t, out[0].Content, "call_1")
	}
}

func TestSanitizeMessagesWithTools_DropsReasoningOnlyAssistantAfterOrphanToolCall(t *testing.T) {
	in := []model.Message{
		{
			Role:             model.RoleAssistant,
			ReasoningContent: "I should call the tool.",
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`{"a":1}`),
					},
				},
			},
		},
	}

	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 1) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, orphanToolCallTag)
		assert.Contains(t, out[0].Content, "call_1")
	}
}

func TestSanitizeMessagesWithTools_SplitsMatchedAndOrphanToolCalls(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_keep",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`{"a":1}`),
					},
				},
				{
					ID: "call_orphan",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`{"b":2}`),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_keep",
			ToolName: "test_tool",
			Content:  "ok",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 3) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		if assert.Len(t, out[0].ToolCalls, 1) {
			assert.Equal(t, "call_keep", out[0].ToolCalls[0].ID)
		}
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "call_keep", out[1].ToolID)
		assert.Equal(t, model.RoleUser, out[2].Role)
		assert.Contains(t, out[2].Content, orphanToolCallTag)
		assert.Contains(t, out[2].Content, "call_orphan")
	}
}

func TestSanitizeMessagesWithTools_PreservesNonObjectJSONArgumentsWhenToolsUnknown(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`"string"`),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_1",
			ToolName: "test_tool",
			Content:  "ok",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 2) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		if assert.Len(t, out[0].ToolCalls, 1) {
			assert.Equal(t, []byte(`"string"`), out[0].ToolCalls[0].Function.Arguments)
		}
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "call_1", out[1].ToolID)
	}
}

func TestSanitizeMessagesWithTools_DowngradesSchemaTypeMismatch(t *testing.T) {
	type input struct {
		A int `json:"a"`
	}
	fn := function.NewFunctionTool(
		func(context.Context, input) (string, error) { return "", nil },
		function.WithName("test_tool"),
		function.WithDescription("test tool"),
	)
	tools := map[string]tool.Tool{
		"test_tool": fn,
	}
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`{"a":"not-an-int"}`),
					},
				},
			},
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, tools)
	if assert.Len(t, out, 1) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, invalidToolCallTag)
		assert.Contains(t, out[0].Content, "expected integer")
		assert.Contains(t, out[0].Content, "$.a")
	}
}

func TestSanitizeMessagesWithTools_DowngradesNonObjectJSONArgumentsWhenSchemaExpectsObject(t *testing.T) {
	type input struct {
		A int `json:"a"`
	}
	fn := function.NewFunctionTool(
		func(context.Context, input) (string, error) { return "", nil },
		function.WithName("test_tool"),
		function.WithDescription("test tool"),
	)
	tools := map[string]tool.Tool{
		"test_tool": fn,
	}
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`"string"`),
					},
				},
			},
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, tools)
	if assert.Len(t, out, 1) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, invalidToolCallTag)
		assert.Contains(t, out[0].Content, "expected object")
	}
}

func TestSanitizeMessagesWithTools_PreservesStringArgumentsWhenSchemaAllows(t *testing.T) {
	fn := function.NewFunctionTool(
		func(context.Context, string) (string, error) { return "", nil },
		function.WithName("echo"),
		function.WithDescription("echo tool"),
	)
	tools := map[string]tool.Tool{
		"echo": fn,
	}
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "echo",
						Arguments: []byte(`"hi"`),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_1",
			ToolName: "echo",
			Content:  "ok",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, tools)
	if assert.Len(t, out, 2) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		if assert.Len(t, out[0].ToolCalls, 1) {
			assert.Equal(t, []byte(`"hi"`), out[0].ToolCalls[0].Function.Arguments)
		}
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "call_1", out[1].ToolID)
	}
}

func TestSanitizeMessagesWithTools_PreservesArrayArgumentsWhenSchemaAllows(t *testing.T) {
	fn := function.NewFunctionTool(
		func(context.Context, []string) ([]string, error) { return nil, nil },
		function.WithName("echo_list"),
		function.WithDescription("echo list tool"),
	)
	tools := map[string]tool.Tool{
		"echo_list": fn,
	}
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "echo_list",
						Arguments: []byte(`["a","b"]`),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_1",
			ToolName: "echo_list",
			Content:  "ok",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, tools)
	if assert.Len(t, out, 2) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		if assert.Len(t, out[0].ToolCalls, 1) {
			assert.Equal(t, []byte(`["a","b"]`), out[0].ToolCalls[0].Function.Arguments)
		}
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "call_1", out[1].ToolID)
	}
}

func TestSanitizeMessagesWithTools_PreservesNullArgumentsWhenToolsUnknown(t *testing.T) {
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`null`),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_1",
			ToolName: "test_tool",
			Content:  "ok",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, nil)
	if assert.Len(t, out, 2) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		if assert.Len(t, out[0].ToolCalls, 1) {
			assert.Equal(t, []byte(`null`), out[0].ToolCalls[0].Function.Arguments)
		}
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "call_1", out[1].ToolID)
	}
}

func TestSanitizeMessagesWithTools_DowngradesNullArgumentsWhenSchemaExpectsObject(t *testing.T) {
	type input struct {
		A int `json:"a"`
	}
	fn := function.NewFunctionTool(
		func(context.Context, input) (string, error) { return "", nil },
		function.WithName("test_tool"),
		function.WithDescription("test tool"),
	)
	tools := map[string]tool.Tool{
		"test_tool": fn,
	}
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`null`),
					},
				},
			},
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, tools)
	if assert.Len(t, out, 1) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, invalidToolCallTag)
		assert.Contains(t, out[0].Content, "expected object")
		assert.Contains(t, out[0].Content, "$")
	}
}

func TestSanitizeMessagesWithTools_PreservesNullArgumentsWhenSchemaAllowsNull(t *testing.T) {
	fn := function.NewFunctionTool(
		func(context.Context, any) (string, error) { return "", nil },
		function.WithName("nil_tool"),
		function.WithDescription("nil tool"),
		function.WithInputSchema(&tool.Schema{Type: "null"}),
	)
	tools := map[string]tool.Tool{
		"nil_tool": fn,
	}
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "nil_tool",
						Arguments: []byte(`null`),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_1",
			ToolName: "nil_tool",
			Content:  "ok",
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, tools)
	if assert.Len(t, out, 2) {
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		if assert.Len(t, out[0].ToolCalls, 1) {
			assert.Equal(t, []byte(`null`), out[0].ToolCalls[0].Function.Arguments)
		}
		assert.Equal(t, model.RoleTool, out[1].Role)
		assert.Equal(t, "call_1", out[1].ToolID)
	}
}

func TestResolveSchemaRef(t *testing.T) {
	defs := map[string]*tool.Schema{
		"Input": {Type: "object"},
	}
	assert.NotNil(t, resolveSchemaRef("#/$defs/Input", defs))
	assert.Nil(t, resolveSchemaRef("#/$defs/Missing", defs))
	assert.Nil(t, resolveSchemaRef("#/$defs/", defs))
	assert.Nil(t, resolveSchemaRef("https://example.com/schema.json", defs))
	assert.Nil(t, resolveSchemaRef("#/$defs/Input", nil))
}

func TestInferSchemaType(t *testing.T) {
	assert.Equal(t, "boolean", inferSchemaType(&tool.Schema{Type: "boolean"}))
	assert.Equal(t, "object", inferSchemaType(&tool.Schema{Properties: map[string]*tool.Schema{"a": {Type: "string"}}}))
	assert.Equal(t, "array", inferSchemaType(&tool.Schema{Items: &tool.Schema{Type: "string"}}))
	assert.Equal(t, "", inferSchemaType(&tool.Schema{}))
	assert.Equal(t, "", inferSchemaType(nil))
}

func TestValidateArgumentsAgainstSchema_NullArgsRefToObject(t *testing.T) {
	schema := &tool.Schema{
		Ref: "#/$defs/Input",
		Defs: map[string]*tool.Schema{
			"Input": {Properties: map[string]*tool.Schema{"a": {Type: "integer"}}},
		},
	}
	ok, reason := validateArgumentsAgainstSchema(nil, schema)
	assert.False(t, ok)
	assert.Contains(t, reason, "expected object")
}

func TestValidateArgumentsAgainstSchema_NullArgsUnknownRef(t *testing.T) {
	schema := &tool.Schema{
		Ref:  "#/$defs/Missing",
		Defs: map[string]*tool.Schema{"Other": {Type: "object"}},
	}
	ok, reason := validateArgumentsAgainstSchema(nil, schema)
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestValidateArgumentsAgainstSchema_NullArgsSchemaTypes(t *testing.T) {
	tests := []struct {
		schema *tool.Schema
		substr string
	}{
		{schema: &tool.Schema{Type: "array"}, substr: "expected array"},
		{schema: &tool.Schema{Type: "string"}, substr: "expected string"},
		{schema: &tool.Schema{Type: "boolean"}, substr: "expected boolean"},
		{schema: &tool.Schema{Type: "integer"}, substr: "expected integer"},
		{schema: &tool.Schema{Type: "number"}, substr: "expected number"},
	}
	for _, tt := range tests {
		ok, reason := validateArgumentsAgainstSchema(nil, tt.schema)
		assert.False(t, ok)
		assert.Contains(t, reason, tt.substr)
	}
}

func TestValidateToolCallArguments_SkipsWhenDeclarationMissing(t *testing.T) {
	tests := []struct {
		name  string
		tools map[string]tool.Tool
	}{
		{
			name: "nil declaration",
			tools: map[string]tool.Tool{
				"t": stubTool{decl: nil},
			},
		},
		{
			name: "nil input schema",
			tools: map[string]tool.Tool{
				"t": stubTool{decl: &tool.Declaration{Name: "t", InputSchema: nil}},
			},
		},
		{
			name:  "tool missing",
			tools: map[string]tool.Tool{},
		},
	}
	for _, tt := range tests {
		ok, reason := validateToolCallArguments("t", map[string]any{"a": 1}, tt.tools)
		assert.True(t, ok)
		assert.Empty(t, reason)
	}
}

func TestValidateValueAgainstSchema_ScalarTypes(t *testing.T) {
	ok, reason := validateValueAgainstSchema(true, &tool.Schema{Type: "boolean"}, nil, "$")
	assert.True(t, ok)
	assert.Empty(t, reason)

	ok, reason = validateValueAgainstSchema("x", &tool.Schema{Type: "boolean"}, nil, "$")
	assert.False(t, ok)
	assert.Contains(t, reason, "expected boolean")

	ok, reason = validateValueAgainstSchema(json.Number("1.25"), &tool.Schema{Type: "number"}, nil, "$")
	assert.True(t, ok)
	assert.Empty(t, reason)

	ok, reason = validateValueAgainstSchema(json.Number("1e309"), &tool.Schema{Type: "number"}, nil, "$")
	assert.True(t, ok)
	assert.Empty(t, reason)

	overLong := json.Number("1e" + strings.Repeat("9", maxJSONNumberTokenLen))
	ok, reason = validateValueAgainstSchema(overLong, &tool.Schema{Type: "number"}, nil, "$")
	assert.False(t, ok)
	assert.Contains(t, reason, "expected number")

	ok, reason = validateValueAgainstSchema(json.Number("not-a-number"), &tool.Schema{Type: "number"}, nil, "$")
	assert.False(t, ok)
	assert.Contains(t, reason, "expected number")

	ok, reason = validateValueAgainstSchema(json.Number("1.25"), &tool.Schema{Type: "integer"}, nil, "$")
	assert.False(t, ok)
	assert.Contains(t, reason, "expected integer")

	ok, reason = validateValueAgainstSchema(1.0, &tool.Schema{Type: "integer"}, nil, "$")
	assert.False(t, ok)
	assert.Contains(t, reason, "expected integer")
}

func TestSanitizeMessagesWithTools_DowngradesNumericBounds(t *testing.T) {
	const large = "9007199254740993"
	tools := map[string]tool.Tool{
		"bounded_search": stubTool{decl: &tool.Declaration{
			Name: "bounded_search",
			InputSchema: &tool.Schema{
				Type: "object",
				Properties: map[string]*tool.Schema{
					"page_size": {
						Type:    "integer",
						Minimum: "1",
						Maximum: "10",
					},
					"nested": {
						Type: "object",
						Properties: map[string]*tool.Schema{
							"cursor": {
								Type:             "integer",
								ExclusiveMinimum: large,
								ExclusiveMaximum: "9007199254740995",
							},
						},
					},
				},
			},
		}},
	}

	t.Run("above maximum", func(t *testing.T) {
		in := []model.Message{{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID: "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "bounded_search",
					Arguments: []byte(`{"page_size":11}`),
				},
			}},
		}}
		out := SanitizeMessagesWithTools(context.Background(), in, tools)
		require.Len(t, out, 1)
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, "above maximum")
		assert.Contains(t, out[0].Content, "$.page_size")
	})

	t.Run("below minimum", func(t *testing.T) {
		in := []model.Message{{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID: "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "bounded_search",
					Arguments: []byte(`{"page_size":0}`),
				},
			}},
		}}
		out := SanitizeMessagesWithTools(context.Background(), in, tools)
		require.Len(t, out, 1)
		assert.Contains(t, out[0].Content, "below minimum")
	})

	t.Run("nested exclusive bounds above 2^53", func(t *testing.T) {
		in := []model.Message{{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID: "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "bounded_search",
					Arguments: []byte(`{"nested":{"cursor":9007199254740993}}`),
				},
			}},
		}}
		out := SanitizeMessagesWithTools(context.Background(), in, tools)
		require.Len(t, out, 1)
		assert.Contains(t, out[0].Content, "exclusiveMinimum")
		assert.Contains(t, out[0].Content, "$.nested.cursor")
	})

	t.Run("nested exclusive maximum", func(t *testing.T) {
		in := []model.Message{{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID: "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "bounded_search",
					Arguments: []byte(`{"nested":{"cursor":9007199254740995}}`),
				},
			}},
		}}
		out := SanitizeMessagesWithTools(context.Background(), in, tools)
		require.Len(t, out, 1)
		assert.Contains(t, out[0].Content, "exclusiveMaximum")
	})

	t.Run("nested exclusive in range preserved", func(t *testing.T) {
		in := []model.Message{
			{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "bounded_search",
						Arguments: []byte(`{"page_size":5,"nested":{"cursor":9007199254740994}}`),
					},
				}},
			},
			{
				Role:    model.RoleTool,
				ToolID:  "call_1",
				Content: "ok",
			},
		}
		out := SanitizeMessagesWithTools(context.Background(), in, tools)
		require.Len(t, out, 2)
		assert.Equal(t, model.RoleAssistant, out[0].Role)
		assert.Equal(t, model.RoleTool, out[1].Role)
	})
}

func TestValidateNumericBounds_LargeInclusive(t *testing.T) {
	schema := &tool.Schema{
		Type:    "integer",
		Minimum: "9007199254740993",
		Maximum: "9007199254740993",
	}
	ok, reason := validateValueAgainstSchema(json.Number("9007199254740993"), schema, nil, "$.id")
	assert.True(t, ok)
	assert.Empty(t, reason)

	ok, reason = validateValueAgainstSchema(json.Number("9007199254740992"), schema, nil, "$.id")
	assert.False(t, ok)
	assert.Contains(t, reason, "below minimum")
}

func TestValidateNumericBounds_SkipsUnparsableBound(t *testing.T) {
	// An unparsable minimum must not disable a valid maximum.
	schema := &tool.Schema{
		Type:    "number",
		Minimum: "not-a-number",
		Maximum: "10",
	}
	ok, reason := validateNumericBounds(json.Number("11"), schema, "$")
	assert.False(t, ok)
	assert.Contains(t, reason, "above maximum")

	ok, reason = validateNumericBounds(json.Number("5"), schema, "$")
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestValidateNumericBounds_AnyOfNullableInteger(t *testing.T) {
	schema := &tool.Schema{
		AnyOf:   []*tool.Schema{{Type: "null"}, {Type: "integer"}},
		Minimum: "1",
		Maximum: "9007199254740993",
	}
	ok, reason := validateValueAgainstSchema(json.Number("0"), schema, nil, "$.limit")
	assert.False(t, ok)
	assert.Contains(t, reason, "below minimum")

	ok, reason = validateValueAgainstSchema(json.Number("9007199254740993"), schema, nil, "$.limit")
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestValidateValueAgainstSchema_StringPattern(t *testing.T) {
	schema := &tool.Schema{Type: "string", Pattern: "^[a-z0-9_-]+$"}

	ok, reason := validateValueAgainstSchema("user_123", schema, nil, "$.user_id")
	assert.True(t, ok)
	assert.Empty(t, reason)

	ok, reason = validateValueAgainstSchema("bad value", schema, nil, "$.user_id")
	assert.False(t, ok)
	assert.Contains(t, reason, "does not match pattern")
	assert.Contains(t, reason, "$.user_id")
}

func TestValidateValueAgainstSchema_StringPatternMatchesAnywhere(t *testing.T) {
	schema := &tool.Schema{Type: "string", Pattern: "abc"}

	ok, reason := validateValueAgainstSchema("123abc456", schema, nil, "$.value")
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestValidateStringValueAgainstSchema_EmptyPatternSkips(t *testing.T) {
	ok, reason := validateStringValueAgainstSchema("bad value", &tool.Schema{Type: "string"}, "$.value")
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestValidateValueAgainstSchema_InvalidStringPatternIsSkipped(t *testing.T) {
	schema := &tool.Schema{Type: "string", Pattern: "(?=abc)abc"}

	ok, reason := validateValueAgainstSchema("abc", schema, nil, "$.value")
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestSanitizeMessagesWithTools_DowngradesSchemaPatternMismatch(t *testing.T) {
	fn := function.NewFunctionTool(
		func(context.Context, struct {
			UserID string `json:"user_id" jsonschema:"pattern=^[a-z0-9_-]+$"`
		}) (string, error) {
			return "", nil
		},
		function.WithName("test_tool"),
		function.WithDescription("test tool"),
	)
	tools := map[string]tool.Tool{
		"test_tool": fn,
	}
	in := []model.Message{
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_1",
					Function: model.FunctionDefinitionParam{
						Name:      "test_tool",
						Arguments: []byte(`{"user_id":"bad value"}`),
					},
				},
			},
		},
	}
	out := SanitizeMessagesWithTools(context.Background(), in, tools)
	if assert.Len(t, out, 1) {
		assert.Equal(t, model.RoleUser, out[0].Role)
		assert.Contains(t, out[0].Content, invalidToolCallTag)
		assert.Contains(t, out[0].Content, "does not match pattern")
		assert.Contains(t, out[0].Content, "$.user_id")
	}
}

func TestValidateValueAgainstSchema_ArrayItemsNil(t *testing.T) {
	ok, reason := validateValueAgainstSchema([]any{json.Number("1")}, &tool.Schema{Type: "array"}, nil, "$")
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestValidateValueAgainstSchema_ArrayTypeMismatch(t *testing.T) {
	ok, reason := validateValueAgainstSchema(map[string]any{}, &tool.Schema{Type: "array"}, nil, "$")
	assert.False(t, ok)
	assert.Contains(t, reason, "expected array")
}

func TestSplitToolResults_GroupsByIDs(t *testing.T) {
	toolResults := []model.Message{
		{Role: model.RoleTool, ToolID: ""},
		{Role: model.RoleTool, ToolID: "valid"},
		{Role: model.RoleTool, ToolID: "invalid"},
		{Role: model.RoleTool, ToolID: "unknown"},
	}
	validIDs := map[string]struct{}{"valid": {}}
	invalidIDs := map[string]struct{}{"invalid": {}}
	split := splitToolResults(toolResults, 10, validIDs, invalidIDs)
	assert.Len(t, split.kept, 1)
	assert.Equal(t, 11, split.kept[0].sourceIndex)
	assert.Len(t, split.invalidByID["invalid"], 1)
	assert.Equal(t, 12, split.invalidByID["invalid"][0].sourceIndex)
	assert.Len(t, split.orphan, 2)
}

func TestIsEmptyAssistantMessage(t *testing.T) {
	assert.True(t, message.IsEmptyAssistantMessage(model.Message{Role: model.RoleAssistant}))
	assert.False(t, message.IsEmptyAssistantMessage(model.Message{Role: model.RoleUser}))
	assert.False(t, message.IsEmptyAssistantMessage(model.Message{Role: model.RoleAssistant, Content: "x"}))
	assert.True(t, message.IsEmptyAssistantMessage(model.Message{Role: model.RoleAssistant, ReasoningContent: "x"}))
	assert.False(t, message.IsEmptyAssistantMessage(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call_1"}}}))
}
