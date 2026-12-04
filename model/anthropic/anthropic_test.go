//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	imodelrequest "trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	agentlog "trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// stubTool implements tool.Tool for testing purposes.
type stubTool struct{ decl *tool.Declaration }

// Call implements tool.Tool for testing.
func (s stubTool) Call(_ context.Context, _ []byte) (any, error) { return nil, nil }

// Declaration returns the tool declaration.
func (s stubTool) Declaration() *tool.Declaration { return s.decl }

type stubLogger struct {
	debugfCalled bool
	debugfMsg    string
}

func (stubLogger) Debug(args ...any) {}
func (l *stubLogger) Debugf(format string, args ...any) {
	l.debugfCalled = true
	l.debugfMsg = fmt.Sprintf(format, args...)
}
func (stubLogger) Info(args ...any)                  {}
func (stubLogger) Infof(format string, args ...any)  {}
func (stubLogger) Warn(args ...any)                  {}
func (stubLogger) Warnf(format string, args ...any)  {}
func (stubLogger) Error(args ...any)                 {}
func (stubLogger) Errorf(format string, args ...any) {}
func (stubLogger) Fatal(args ...any)                 {}
func (stubLogger) Fatalf(format string, args ...any) {}

func Test_Model_Info(t *testing.T) {
	m := New("claude-3-5-sonnet-latest")
	info := m.Info()
	assert.Equal(t, "claude-3-5-sonnet-latest", info.Name)
}

func TestModel_CallbackPanicsAreRecovered(t *testing.T) {
	t.Run("request callback", func(t *testing.T) {
		callbackCalled := false
		m := &Model{
			chatRequestCallback: func(ctx context.Context, req *anthropic.MessageNewParams) {
				callbackCalled = true
				panic("boom")
			},
		}

		require.NotPanics(t, func() {
			m.runChatRequestCallback(context.Background(), &anthropic.MessageNewParams{})
		})
		assert.True(t, callbackCalled)
	})

	t.Run("response callback", func(t *testing.T) {
		callbackCalled := false
		m := &Model{
			chatResponseCallback: func(ctx context.Context, req *anthropic.MessageNewParams, resp *anthropic.Message) {
				callbackCalled = true
				panic("boom")
			},
		}

		require.NotPanics(t, func() {
			m.runChatResponseCallback(context.Background(), &anthropic.MessageNewParams{}, &anthropic.Message{})
		})
		assert.True(t, callbackCalled)
	})

	t.Run("chunk callback", func(t *testing.T) {
		callbackCalled := false
		m := &Model{
			chatChunkCallback: func(ctx context.Context, req *anthropic.MessageNewParams, chunk *anthropic.MessageStreamEventUnion) {
				callbackCalled = true
				panic("boom")
			},
		}

		require.NotPanics(t, func() {
			chunk := anthropic.MessageStreamEventUnion{}
			m.runChatChunkCallback(context.Background(), &anthropic.MessageNewParams{}, &chunk)
		})
		assert.True(t, callbackCalled)
	})

	t.Run("stream complete callback", func(t *testing.T) {
		callbackCalled := false
		m := &Model{
			chatStreamCompleteCallback: func(
				ctx context.Context,
				req *anthropic.MessageNewParams,
				resp *anthropic.Message,
				err error,
			) {
				callbackCalled = true
				panic("boom")
			},
		}

		require.NotPanics(t, func() {
			m.runChatStreamCompleteCallback(
				context.Background(),
				&anthropic.MessageNewParams{},
				&anthropic.Message{},
				nil,
			)
		})
		assert.True(t, callbackCalled)
	})
}

func TestWithHeaders_AppendsOptions(t *testing.T) {
	o := &options{}
	headers := map[string]string{
		"X-Custom":  "custom-value",
		"X-TraceID": "trace-123",
	}

	WithHeaders(headers)(o)
	assert.Len(t, o.anthropicClientOptions, 2, "expected headers to expand into options")

	headers["X-Custom"] = "changed"
	WithHeaders(map[string]string{"User-Agent": "test-agent"})(o)
	assert.Len(t, o.anthropicClientOptions, 3, "expected additional headers to append")

	opts1 := &options{}
	WithHeaders(nil)(opts1)
	assert.Len(t, opts1.anthropicClientOptions, 0, "expected no headers to be applied")
}

func Test_Model_GenerateContent_NilRequest(t *testing.T) {
	m := New("claude-3-5-sonnet-latest")
	ctx := context.Background()
	ch, err := m.GenerateContent(ctx, nil)
	assert.Error(t, err)
	assert.Nil(t, ch)
}

func TestModel_GenerateContent_ToolsDisabledAfterCallback(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var captured map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(
				w http.ResponseWriter,
				r *http.Request,
			) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&captured))
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(strings.Join([]string{
						"event: message_start",
						`data: {"type":"message_start","message":{"id":"msg-test","type":"message","role":"assistant","model":"claude-test","content":[]}}`,
						"",
						"event: content_block_start",
						`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
						"",
						"event: content_block_delta",
						`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
						"",
						"event: content_block_stop",
						`data: {"type":"content_block_stop","index":0}`,
						"",
						"event: message_delta",
						`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`,
						"",
						"event: message_stop",
						`data: {"type":"message_stop"}`,
						"",
					}, "\n") + "\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"id":"msg-test",
					"type":"message",
					"role":"assistant",
					"model":"claude-test",
					"content":[{"type":"text","text":"ok"}],
					"stop_reason":"end_turn",
					"stop_sequence":null,
					"usage":{"input_tokens":1,"output_tokens":1}
				}`))
			}))
			defer server.Close()

			m := New(
				"claude-test",
				WithAPIKey("test-key"),
				WithBaseURL(server.URL),
				WithAnthropicClientOptions(
					anthropicopt.WithJSONSet("tools", []any{}),
					anthropicopt.WithJSONSet(
						"client_option_field",
						"preserved",
					),
				),
				WithAnthropicRequestOptions(
					anthropicopt.WithJSONSet(
						"tool_choice",
						map[string]any{"type": "any"},
					),
					anthropicopt.WithJSONSet(
						"request_option_field",
						"preserved",
					),
				),
				WithChatRequestCallback(func(
					_ context.Context,
					request *anthropic.MessageNewParams,
				) {
					request.Tools = []anthropic.ToolUnionParam{{
						OfTool: &anthropic.ToolParam{
							Name: "callback_tool",
						},
					}}
					request.ToolChoice =
						anthropic.ToolChoiceParamOfTool("callback_tool")
					request.SetExtraFields(map[string]any{
						"tools":          []any{},
						"tool_choice":    map[string]any{"type": "any"},
						"callback_field": "preserved",
					})
				}),
			)
			ctx := imodelrequest.WithToolsDisabled(context.Background())

			responseChan, err := m.GenerateContent(ctx, &model.Request{
				Messages: []model.Message{model.NewUserMessage("test")},
				GenerationConfig: model.GenerationConfig{
					Stream: stream,
				},
			})
			require.NoError(t, err)
			for range responseChan {
			}

			require.NotNil(t, captured)
			require.NotContains(t, captured, "tools")
			require.NotContains(t, captured, "tool_choice")
			require.Equal(t, "preserved", captured["callback_field"])
			require.Equal(t, "preserved", captured["client_option_field"])
			require.Equal(t, "preserved", captured["request_option_field"])
		})
	}
}

func Test_convertUserMessage(t *testing.T) {
	p1 := "part-1"
	p2 := "part-2"
	msg := model.Message{
		Role:    model.RoleUser,
		Content: "head",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &p1},
			{Type: model.ContentTypeText, Text: &p2},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	assert.Equal(t, 3, len(out.Content))
	// Validate text blocks order and content.
	assert.NotNil(t, out.Content[0].OfText)
	assert.Equal(t, "head", out.Content[0].OfText.Text)
	assert.NotNil(t, out.Content[1].OfText)
	assert.Equal(t, p1, out.Content[1].OfText.Text)
	assert.NotNil(t, out.Content[2].OfText)
	assert.Equal(t, p2, out.Content[2].OfText.Text)
}

func Test_convertAssistantMessageContent(t *testing.T) {
	p := "assistant-part"
	msg := model.Message{
		Role:    model.RoleAssistant,
		Content: "assistant-head",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &p},
		},
		ToolCalls: []model.ToolCall{
			{
				ID:   "call-1",
				Type: functionToolType,
				Function: model.FunctionDefinitionParam{
					Name:      "fn",
					Arguments: []byte(`{"x":1}`),
				},
			},
		},
	}
	out, err := convertAssistantMessageContent(msg)
	require.NoError(t, err)
	// Expect: 1 head text + 1 part text + 1 tool use.
	assert.Equal(t, 3, len(out.Content))
	assert.NotNil(t, out.Content[0].OfText)
	assert.Equal(t, "assistant-head", out.Content[0].OfText.Text)
	assert.NotNil(t, out.Content[1].OfText)
	assert.Equal(t, p, out.Content[1].OfText.Text)
	// Last block should be a tool use block.
	assert.NotNil(t, out.Content[2].OfToolUse)
}

func Test_convertSystemMessageContent(t *testing.T) {
	p := "sys-part"
	msg := model.Message{
		Role:    model.RoleSystem,
		Content: "sys",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &p},
		},
	}
	blocks, err := convertSystemMessageContent(msg)
	require.NoError(t, err)
	assert.Equal(t, 2, len(blocks))
	assert.Equal(t, "sys", blocks[0].Text)
	assert.Equal(t, p, blocks[1].Text)
}

func Test_convertTools(t *testing.T) {
	toolsMap := map[string]tool.Tool{
		"t1": stubTool{decl: &tool.Declaration{
			Name:        "t1",
			Description: "desc",
			InputSchema: &tool.Schema{Type: "object"},
		}},
	}
	params := convertTools(toolsMap)
	assert.Equal(t, 1, len(params))
	assert.NotNil(t, params[0].OfTool)
	assert.Equal(t, "t1", params[0].OfTool.Name)
}

func Test_convertTools_NoArgObjectSchemaUsesEmptyProperties(t *testing.T) {
	tests := []struct {
		name                string
		inputSchema         *tool.Schema
		wantEmptyProperties bool
		wantSerializedType  string
	}{
		{
			name:                "explicit object type",
			inputSchema:         &tool.Schema{Type: "object"},
			wantEmptyProperties: true,
			wantSerializedType:  "object",
		},
		{
			name:                "implicit SDK object type",
			inputSchema:         &tool.Schema{},
			wantEmptyProperties: true,
			wantSerializedType:  "object",
		},
		{
			name:               "non-object type",
			inputSchema:        &tool.Schema{Type: "array"},
			wantSerializedType: "array",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			params := convertTools(map[string]tool.Tool{
				"no_arg_tool": stubTool{decl: &tool.Declaration{
					Name:        "no_arg_tool",
					InputSchema: tt.inputSchema,
				}},
			})

			body, err := json.Marshal(params)
			require.NoError(t, err)
			if tt.wantEmptyProperties {
				require.Contains(t, string(body), `"properties":{}`)
				require.NotContains(t, string(body), `"properties":null`)
			} else {
				require.Contains(t, string(body), `"properties":null`)
				require.NotContains(t, string(body), `"properties":{}`)
			}
			require.Contains(t, string(body), `"type":"`+tt.wantSerializedType+`"`)
			require.Equal(t, tt.inputSchema.Type, string(params[0].OfTool.InputSchema.Type))
			require.Nil(t, tt.inputSchema.Properties)
		})
	}
}

func Test_buildToolDescription_AppendsOutputSchema(t *testing.T) {
	schema := &tool.Schema{
		Type: "object",
		Properties: map[string]*tool.Schema{
			"status": {Type: "string"},
		},
	}
	decl := &tool.Declaration{
		Name:         "foo",
		Description:  "desc",
		OutputSchema: schema,
	}

	desc := buildToolDescription(decl)

	assert.Contains(t, desc, "desc", "expected base description to remain")
	assert.Contains(t, desc, "Output schema:", "expected output schema label to be present")
	assert.Contains(t, desc, `"status"`, "expected output schema to be embedded in description")
}

func Test_buildToolDescription_MarshalError(t *testing.T) {
	logger := &stubLogger{}
	original := agentlog.Default
	agentlog.Default = logger
	defer func() { agentlog.Default = original }()

	decl := &tool.Declaration{
		Name:        "foo",
		Description: "desc",
		OutputSchema: &tool.Schema{
			Type:                 "object",
			AdditionalProperties: func() {},
		},
	}

	desc := buildToolDescription(decl)

	assert.Equal(t, "desc", desc, "description should fall back when marshal fails")
	assert.True(t, logger.debugfCalled, "expected marshal error to be logged")
	assert.Contains(t, logger.debugfMsg, "marshal output schema", "expected marshal error message")
}

func Test_buildToolDescription_NoOutputSchema(t *testing.T) {
	decl := &tool.Declaration{
		Name:        "foo",
		Description: "bar",
	}

	desc := buildToolDescription(decl)

	assert.Equal(t, "bar", desc, "description should stay unchanged when no output schema")
}

func Test_convertTools_UsesOutputSchemaDescription(t *testing.T) {
	outputSchema := &tool.Schema{
		Type: "object",
		Properties: map[string]*tool.Schema{
			"count": {Type: "integer"},
		},
	}
	decl := &tool.Declaration{
		Name:         "tool_with_out",
		Description:  "tool desc",
		InputSchema:  &tool.Schema{Type: "object"},
		OutputSchema: outputSchema,
	}

	params := convertTools(map[string]tool.Tool{
		decl.Name: stubTool{decl: decl},
	})

	require.Len(t, params, 1)
	require.NotNil(t, params[0].OfTool)
	expected := buildToolDescription(decl)
	assert.True(t, params[0].OfTool.Description.Valid(), "description should be set")
	assert.Equal(t, expected, params[0].OfTool.Description.Value)
	assert.Contains(t, params[0].OfTool.Description.Value, `"count"`, "output schema JSON should appear in description")
}

func Test_decodeToolArguments(t *testing.T) {
	// Empty -> empty map.
	v := decodeToolArguments(nil)
	_, ok := v.(map[string]any)
	assert.True(t, ok)

	// Invalid -> empty map.
	v2 := decodeToolArguments([]byte("not-json"))
	_, ok = v2.(map[string]any)
	assert.True(t, ok)

	// Valid -> parsed map.
	v3 := decodeToolArguments([]byte(`{"a":1,"b":"x"}`))
	m, ok := v3.(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, float64(1), m["a"]) // JSON numbers are float64.
	assert.Equal(t, "x", m["b"])
}

func Test_convertToolResult(t *testing.T) {
	msg := model.Message{Role: model.RoleTool, ToolID: "tool-1", Content: "payload"}
	out := convertToolResult(msg)
	assert.Equal(t, 1, len(out.Content))
	assert.NotNil(t, out.Content[0].OfToolResult)
	assert.Equal(t, "tool-1", out.Content[0].OfToolResult.ToolUseID)
	// Note: Tool result content text is SDK-specific; we avoid asserting nested content here.
}

func Test_convertMessages_MergeToolResultsAndDropEmpty(t *testing.T) {
	// Prepare messages: user(A), tool(id1), tool(id2), user(B).
	msgs := []model.Message{
		model.NewUserMessage("A"),
		{Role: model.RoleTool, Content: "r1", ToolID: "id1"},
		{Role: model.RoleTool, Content: "r2", ToolID: "id2"},
		model.NewUserMessage("B"),
	}

	converted, systemPrompts, err := convertMessages(msgs)
	assert.NoError(t, err)
	assert.Equal(t, 0, len(systemPrompts))

	// Expect: A, merged(tool id1+id2), B.
	assert.Equal(t, 3, len(converted))

	// First: text A.
	assert.True(t, len(converted[0].Content) >= 1)
	assert.NotNil(t, converted[0].Content[0].OfText)
	assert.Equal(t, "A", converted[0].Content[0].OfText.Text)

	// Second: two tool result blocks with ids id1, id2.
	assert.Equal(t, 2, len(converted[1].Content))
	assert.NotNil(t, converted[1].Content[0].OfToolResult)
	assert.Equal(t, "id1", converted[1].Content[0].OfToolResult.ToolUseID)
	assert.NotNil(t, converted[1].Content[1].OfToolResult)
	assert.Equal(t, "id2", converted[1].Content[1].OfToolResult.ToolUseID)

	// Third: text B.
	assert.True(t, len(converted[2].Content) >= 1)
	assert.NotNil(t, converted[2].Content[0].OfText)
	assert.Equal(t, "B", converted[2].Content[0].OfText.Text)
}

func Test_convertMessages_SystemPrompts(t *testing.T) {
	p := "extra"
	msgs := []model.Message{
		{
			Role:    model.RoleSystem,
			Content: "sys",
			ContentParts: []model.ContentPart{
				{
					Type: model.ContentTypeText,
					Text: &p,
				},
			},
		},
		model.NewUserMessage("U"),
	}
	converted, systemPrompts, err := convertMessages(msgs)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(converted))
	assert.Equal(t, 2, len(systemPrompts))
	assert.Equal(t, "sys", systemPrompts[0].Text)
	assert.Equal(t, p, systemPrompts[1].Text)
}

func Test_convertMessages_StartingWithToolResults(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleTool, Content: "r1", ToolID: "t1"},
		{Role: model.RoleTool, Content: "r2", ToolID: "t2"},
		model.NewUserMessage("X"),
	}

	converted, systemPrompts, err := convertMessages(msgs)
	assert.NoError(t, err)
	assert.Equal(t, 0, len(systemPrompts))
	assert.Equal(t, 2, len(converted))

	// First should be merged tool results.
	assert.Equal(t, 2, len(converted[0].Content))
	assert.NotNil(t, converted[0].Content[0].OfToolResult)
	assert.Equal(t, "t1", converted[0].Content[0].OfToolResult.ToolUseID)
	assert.NotNil(t, converted[0].Content[1].OfToolResult)
	assert.Equal(t, "t2", converted[0].Content[1].OfToolResult.ToolUseID)

	// Second is user text X.
	assert.True(t, len(converted[1].Content) >= 1)
	assert.NotNil(t, converted[1].Content[0].OfText)
	assert.Equal(t, "X", converted[1].Content[0].OfText.Text)
}

func Test_convertMessages_UnknownRoleFallbackUser(t *testing.T) {
	msgs := []model.Message{
		{Role: "unknown", Content: "hello"},
	}
	converted, systemPrompts, err := convertMessages(msgs)
	assert.NoError(t, err)
	assert.Equal(t, 0, len(systemPrompts))
	assert.Equal(t, 1, len(converted))
	assert.True(t, len(converted[0].Content) >= 1)
	assert.NotNil(t, converted[0].Content[0].OfText)
	assert.Equal(t, "hello", converted[0].Content[0].OfText.Text)
}

func Test_convertMessages_AllEmptyDropped(t *testing.T) {
	p := "img"
	msgs := []model.Message{
		{
			Role:    model.RoleUser,
			Content: "",
		},
		{
			Role:    model.RoleUser,
			Content: "",
		},
		{
			Role:    model.RoleSystem,
			Content: "",
		},
		{
			Role:    model.RoleSystem,
			Content: "",
			ContentParts: []model.ContentPart{
				{
					Type: model.ContentTypeText,
					Text: &p,
				},
			},
		},
	}
	converted, systemPrompts, err := convertMessages(msgs)
	assert.NoError(t, err)
	// Only system prompts should exist.
	assert.Equal(t, 0, len(converted))
	assert.Equal(t, 1, len(systemPrompts))
	assert.Equal(t, p, systemPrompts[0].Text)
}

func Test_convertAssistantMessageContent_TwoToolCalls(t *testing.T) {
	msg := model.Message{
		Role:    model.RoleAssistant,
		Content: "A",
		ToolCalls: []model.ToolCall{
			{
				ID:   "c1",
				Type: functionToolType,
				Function: model.FunctionDefinitionParam{
					Name:      "f1",
					Arguments: []byte("{}"),
				},
			},
			{
				ID:   "c2",
				Type: functionToolType,
				Function: model.FunctionDefinitionParam{
					Name:      "f2",
					Arguments: []byte("{}"),
				},
			},
		},
	}
	out, err := convertAssistantMessageContent(msg)
	require.NoError(t, err)
	// 1 head text + 2 tool uses.
	assert.Equal(t, 3, len(out.Content))
	assert.NotNil(t, out.Content[0].OfText)
	assert.NotNil(t, out.Content[1].OfToolUse)
	assert.NotNil(t, out.Content[2].OfToolUse)
}

func Test_convertUserMessage_OnlyTextParts(t *testing.T) {
	a := "A"
	b := "B"
	msg := model.Message{
		Role:    model.RoleUser,
		Content: "",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText},
			{Type: model.ContentTypeText, Text: &a},
			{Type: model.ContentTypeText, Text: &b},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	assert.Equal(t, 2, len(out.Content))
	assert.NotNil(t, out.Content[0].OfText)
	assert.Equal(t, a, out.Content[0].OfText.Text)
	assert.NotNil(t, out.Content[1].OfText)
	assert.Equal(t, b, out.Content[1].OfText.Text)
}

func Test_convertMessages_MultimodalErrorPropagation(t *testing.T) {
	tests := []struct {
		name    string
		message model.Message
		want    string
	}{
		{
			name: "system",
			message: model.Message{
				Role:         model.RoleSystem,
				ContentParts: []model.ContentPart{{Type: model.ContentTypeImage}},
			},
			want: "system content part 0",
		},
		{
			name: "assistant",
			message: model.Message{
				Role:         model.RoleAssistant,
				ContentParts: []model.ContentPart{{Type: model.ContentTypeImage}},
			},
			want: "assistant content part 0",
		},
		{
			name: "user",
			message: model.Message{
				Role:         model.RoleUser,
				ContentParts: []model.ContentPart{{Type: model.ContentTypeImage}},
			},
			want: "convert user content part 0",
		},
		{
			name: "default role",
			message: model.Message{
				Role:         model.Role("custom"),
				ContentParts: []model.ContentPart{{Type: model.ContentTypeImage}},
			},
			want: "convert user content part 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := convertMessages([]model.Message{tt.message})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func Test_convertUserMessage_ImageURL(t *testing.T) {
	msg := model.Message{
		Role:    model.RoleUser,
		Content: "inspect",
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeImage,
				Image: &model.Image{
					URL: "https://example.com/image.png",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 2)
	require.NotNil(t, out.Content[0].OfText)
	require.NotNil(t, out.Content[1].OfImage)
	require.NotNil(t, out.Content[1].OfImage.Source.OfURL)
	assert.Equal(t, "inspect", out.Content[0].OfText.Text)
	assert.Equal(t, "https://example.com/image.png", out.Content[1].OfImage.Source.OfURL.URL)
}

func Test_convertUserMessage_ImageURLWithoutMediaType(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeImage,
				Image: &model.Image{
					URL: "https://example.com/image",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfImage)
	require.NotNil(t, out.Content[0].OfImage.Source.OfURL)
	assert.Equal(t, "https://example.com/image", out.Content[0].OfImage.Source.OfURL.URL)
}

func Test_convertUserMessage_ImageURLUnsupportedFormatFallbackText(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeImage,
				Image: &model.Image{
					URL:    "https://example.com/icon.svg",
					Format: "image/svg+xml",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfText)
	assert.Equal(t, "Image URL (image/svg+xml): https://example.com/icon.svg", out.Content[0].OfText.Text)
}

func Test_convertUserMessage_ImageURLUnsupportedExtensionFallbackText(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeImage,
				Image: &model.Image{
					URL: "https://example.com/icon.svg",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfText)
	assert.Equal(t, "Image URL: https://example.com/icon.svg", out.Content[0].OfText.Text)
}

func Test_convertUserMessage_ImageData(t *testing.T) {
	data := []byte("image-bytes")
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeImage,
				Image: &model.Image{
					Data:   data,
					Format: "png",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfImage)
	require.NotNil(t, out.Content[0].OfImage.Source.OfBase64)
	assert.Equal(t, "image/png", string(out.Content[0].OfImage.Source.OfBase64.MediaType))
	assert.Equal(t, base64.StdEncoding.EncodeToString(data), out.Content[0].OfImage.Source.OfBase64.Data)
}

func Test_convertUserMessage_ImageDataDetectsMediaType(t *testing.T) {
	data := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0, 'I', 'H', 'D', 'R'}
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeImage,
				Image: &model.Image{
					Data: data,
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfImage)
	require.NotNil(t, out.Content[0].OfImage.Source.OfBase64)
	assert.Equal(t, "image/png", string(out.Content[0].OfImage.Source.OfBase64.MediaType))
	assert.Equal(t, base64.StdEncoding.EncodeToString(data), out.Content[0].OfImage.Source.OfBase64.Data)
}

func Test_convertUserMessage_FilePDFData(t *testing.T) {
	data := []byte("%PDF-1.7\n")
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "report.pdf",
					Data:     data,
					MimeType: "application/pdf",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfDocument)
	require.NotNil(t, out.Content[0].OfDocument.Source.OfBase64)
	assert.Equal(t, base64.StdEncoding.EncodeToString(data), out.Content[0].OfDocument.Source.OfBase64.Data)
	assert.Equal(t, "report.pdf", out.Content[0].OfDocument.Title.Value)
}

func Test_convertUserMessage_FileDataWithURLUsesData(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Data: []byte("hello"),
					URL:  "https://example.com/report.pdf",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfDocument)
	require.NotNil(t, out.Content[0].OfDocument.Source.OfText)
	assert.Equal(t, "hello", out.Content[0].OfDocument.Source.OfText.Data)
}

func Test_convertUserMessage_FilePDFURL(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "report.pdf",
					URL:      "https://example.com/report.pdf?sign=1",
					MimeType: "application/pdf",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfDocument)
	require.NotNil(t, out.Content[0].OfDocument.Source.OfURL)
	assert.Equal(t, "https://example.com/report.pdf?sign=1", out.Content[0].OfDocument.Source.OfURL.URL)
	assert.Equal(t, "report.pdf", out.Content[0].OfDocument.Title.Value)
}

func Test_convertUserMessage_FilePDFURLByName(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name: "report.pdf",
					URL:  "https://example.com/download?sign=1",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfDocument)
	require.NotNil(t, out.Content[0].OfDocument.Source.OfURL)
	assert.Equal(t, "https://example.com/download?sign=1", out.Content[0].OfDocument.Source.OfURL.URL)
	assert.Equal(t, "report.pdf", out.Content[0].OfDocument.Title.Value)
}

func Test_convertUserMessage_FileURLFallbackText(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "data.json",
					URL:      "https://example.com/data.json",
					MimeType: "application/json",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfText)
	assert.Equal(t, "File URL: data.json (application/json): https://example.com/data.json", out.Content[0].OfText.Text)
}

func Test_convertUserMessage_FileImageURLFallbackText(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "photo.png",
					URL:      "https://example.com/photo.png",
					MimeType: "image/png",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfText)
	assert.Equal(t, "File URL: photo.png (image/png): https://example.com/photo.png", out.Content[0].OfText.Text)
}

func Test_convertUserMessage_FileImageData(t *testing.T) {
	data := []byte("image-bytes")
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "photo.png",
					Data:     data,
					MimeType: "image/png",
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfImage)
	require.NotNil(t, out.Content[0].OfImage.Source.OfBase64)
	assert.Equal(t, "image/png", string(out.Content[0].OfImage.Source.OfBase64.MediaType))
	assert.Equal(t, base64.StdEncoding.EncodeToString(data), out.Content[0].OfImage.Source.OfBase64.Data)
}

func Test_convertUserMessage_FileTextData(t *testing.T) {
	msg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name: "notes.txt",
					Data: []byte("hello"),
				},
			},
		},
	}
	out, err := convertUserMessage(msg)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.NotNil(t, out.Content[0].OfDocument)
	require.NotNil(t, out.Content[0].OfDocument.Source.OfText)
	assert.Equal(t, "hello", out.Content[0].OfDocument.Source.OfText.Data)
	assert.Equal(t, "notes.txt", out.Content[0].OfDocument.Title.Value)
}

func Test_convertUserMessage_FileTextLikeDataFallbackText(t *testing.T) {
	tests := []struct {
		name     string
		file     *model.File
		wantText string
	}{
		{
			name: "CSV",
			file: &model.File{
				Name:     "data.csv",
				Data:     []byte("name,age\nAlice,30\n"),
				MimeType: "text/csv",
			},
			wantText: "File: data.csv (text/csv)\n\nname,age\nAlice,30\n",
		},
		{
			name: "HTML",
			file: &model.File{
				Name:     "page.html",
				Data:     []byte("<h1>Hello</h1>"),
				MimeType: "text/html",
			},
			wantText: "File: page.html (text/html)\n\n<h1>Hello</h1>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := model.Message{
				Role: model.RoleUser,
				ContentParts: []model.ContentPart{
					{
						Type: model.ContentTypeFile,
						File: tt.file,
					},
				},
			}
			out, err := convertUserMessage(msg)
			require.NoError(t, err)
			require.Len(t, out.Content, 1)
			require.NotNil(t, out.Content[0].OfText)
			assert.Equal(t, tt.wantText, out.Content[0].OfText.Text)
		})
	}
}

func Test_convertMessages_ImageOnlyUserPreserved(t *testing.T) {
	msgs := []model.Message{
		{
			Role: model.RoleUser,
			ContentParts: []model.ContentPart{
				{
					Type: model.ContentTypeImage,
					Image: &model.Image{
						URL: "https://example.com/image.png",
					},
				},
			},
		},
	}
	converted, systemPrompts, err := convertMessages(msgs)
	require.NoError(t, err)
	assert.Empty(t, systemPrompts)
	require.Len(t, converted, 1)
	require.Len(t, converted[0].Content, 1)
	assert.NotNil(t, converted[0].Content[0].OfImage)
}

func Test_convertUserMessage_UnsupportedMultimodalParts(t *testing.T) {
	tests := []struct {
		name string
		part model.ContentPart
		want string
	}{
		{
			name: "nil image",
			part: model.ContentPart{Type: model.ContentTypeImage},
			want: "image payload is nil",
		},
		{
			name: "audio",
			part: model.ContentPart{Type: model.ContentTypeAudio, Audio: &model.Audio{Data: []byte("audio"), Format: "mp3"}},
			want: "audio content is not supported",
		},
		{
			name: "file id",
			part: model.ContentPart{Type: model.ContentTypeFile, File: &model.File{FileID: "file_123"}},
			want: "file_id content is not supported",
		},
		{
			name: "unsupported file media type",
			part: model.ContentPart{Type: model.ContentTypeFile, File: &model.File{Name: "data.json", Data: []byte("{}"), MimeType: "application/json"}},
			want: "unsupported file media type",
		},
		{
			name: "unknown content type",
			part: model.ContentPart{Type: model.ContentType("unknown")},
			want: "unsupported content type",
		},
		{
			name: "empty image data",
			part: model.ContentPart{Type: model.ContentTypeImage, Image: &model.Image{}},
			want: "image data is empty",
		},
		{
			name: "nil file",
			part: model.ContentPart{Type: model.ContentTypeFile},
			want: "file payload is nil",
		},
		{
			name: "empty file",
			part: model.ContentPart{Type: model.ContentTypeFile, File: &model.File{}},
			want: "file data is empty",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := convertUserMessage(model.Message{Role: model.RoleUser, ContentParts: []model.ContentPart{tt.part}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func Test_convertNonUserMessage_UnsupportedMultimodalParts(t *testing.T) {
	imagePart := model.ContentPart{
		Type: model.ContentTypeImage,
		Image: &model.Image{
			URL: "https://example.com/image.png",
		},
	}
	_, err := convertAssistantMessageContent(model.Message{Role: model.RoleAssistant, ContentParts: []model.ContentPart{imagePart}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "assistant content part 0")
	_, err = convertSystemMessageContent(model.Message{Role: model.RoleSystem, ContentParts: []model.ContentPart{imagePart}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "system content part 0")
}

func Test_convertSystemMessageContent_OnlyParts(t *testing.T) {
	a := "sysA"
	b := "sysB"
	msg := model.Message{
		Role:    model.RoleSystem,
		Content: "",
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeText,
				Text: &a,
			},
			{
				Type: model.ContentTypeText,
				Text: &b,
			},
		},
	}
	blocks, err := convertSystemMessageContent(msg)
	require.NoError(t, err)
	assert.Equal(t, 2, len(blocks))
	assert.Equal(t, a, blocks[0].Text)
	assert.Equal(t, b, blocks[1].Text)
}

func Test_convertSystemMessageContent_Empty(t *testing.T) {
	msg := model.Message{Role: model.RoleSystem}
	blocks, err := convertSystemMessageContent(msg)
	require.NoError(t, err)
	assert.Equal(t, 0, len(blocks))
}

func Test_convertMessages_ToolClustersSeparated(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleTool, Content: "r1", ToolID: "t1"},
		{Role: model.RoleTool, Content: "r2", ToolID: "t2"},
		model.NewAssistantMessage("mid"),
		{Role: model.RoleTool, Content: "r3", ToolID: "t3"},
	}
	converted, systemPrompts, err := convertMessages(msgs)
	assert.NoError(t, err)
	assert.Equal(t, 0, len(systemPrompts))
	assert.Equal(t, 3, len(converted))
	// First: merged t1+t2.
	assert.Equal(t, 2, len(converted[0].Content))
	assert.NotNil(t, converted[0].Content[0].OfToolResult)
	assert.Equal(t, "t1", converted[0].Content[0].OfToolResult.ToolUseID)
	assert.NotNil(t, converted[0].Content[1].OfToolResult)
	assert.Equal(t, "t2", converted[0].Content[1].OfToolResult.ToolUseID)
	// Second: assistant text.
	assert.True(t, len(converted[1].Content) >= 1)
	assert.NotNil(t, converted[1].Content[0].OfText)
	assert.Equal(t, "mid", converted[1].Content[0].OfText.Text)
	// Third: merged single t3.
	assert.Equal(t, 1, len(converted[2].Content))
	assert.NotNil(t, converted[2].Content[0].OfToolResult)
	assert.Equal(t, "t3", converted[2].Content[0].OfToolResult.ToolUseID)
}

func Test_convertContentBlock_AllVariants(t *testing.T) {
	// Text block.
	textJSON := `{"type":"text","text":"hello"}`
	text := anthropicContentUnion("text", textJSON)
	// Thinking block.
	thinkingJSON := `{"type":"thinking","signature":"sig","thinking":"reason"}`
	thinking := anthropicContentUnion("thinking", thinkingJSON)
	// Tool use block.
	toolJSON := `{"type":"tool_use","id":"id1","name":"fn","input":{}}`
	tool := anthropicContentUnion("tool_use", toolJSON)

	out := convertContentBlock([]anthropic.ContentBlockUnion{text, thinking, tool})
	assert.Equal(t, model.RoleAssistant, out.Role)
	assert.Equal(t, "hello", out.Content)
	assert.Equal(t, "reason", out.ReasoningContent)
	assert.Equal(t, 1, len(out.ToolCalls))
	assert.Equal(t, "id1", out.ToolCalls[0].ID)
}

func Test_buildStreamingPartialResponse_TextAndThinkingAndStop(t *testing.T) {
	var acc anthropic.Message
	acc.ID = "acc1"
	acc.Model = anthropic.Model("claude-test")

	// Text delta empty -> skip.
	e1 := anthropicStreamEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`)
	resp, err := buildStreamingPartialResponse(acc, e1, false)
	assert.NoError(t, err)
	assert.Nil(t, resp)

	// Text delta non-empty -> content delta.
	e2 := anthropicStreamEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"abc"}}`)
	resp, err = buildStreamingPartialResponse(acc, e2, false)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, "abc", resp.Choices[0].Delta.Content)

	// Thinking delta non-empty -> reasoning delta.
	e3 := anthropicStreamEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`)
	resp, err = buildStreamingPartialResponse(acc, e3, false)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, "think", resp.Choices[0].Delta.ReasoningContent)

	// Message delta with stop_reason -> finish reason set.
	e4 := anthropicStreamEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":""},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}`)
	resp, err = buildStreamingPartialResponse(acc, e4, false)
	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp.Choices[0].FinishReason)

	// Unknown type should be skipped.
	e5 := anthropicStreamEvent("unknown", `{"type":"unknown"}`)
	resp, err = buildStreamingPartialResponse(acc, e5, false)
	assert.NoError(t, err)
	assert.Nil(t, resp)

	// Content block delta with input_json_delta should be skipped.
	e6 := anthropicStreamEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
	acc.Content = []anthropic.ContentBlockUnion{
		anthropicContentUnion("tool_use", `{"type":"tool_use","id":"id1","name":"fn","input":{}}`),
	}
	resp, err = buildStreamingPartialResponse(acc, e6, false)
	assert.NoError(t, err)
	assert.Nil(t, resp)

	// Content block delta with input_json_delta should be emitted when enabled.
	resp, err = buildStreamingPartialResponse(acc, e6, true)
	assert.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Choices[0].Delta.ToolCalls, 1)
	assert.Equal(t, "id1", resp.Choices[0].Delta.ToolCalls[0].ID)
	assert.Equal(t, "fn", resp.Choices[0].Delta.ToolCalls[0].Function.Name)
	assert.Equal(t, "{}", string(resp.Choices[0].Delta.ToolCalls[0].Function.Arguments))
	require.NotNil(t, resp.Choices[0].Delta.ToolCalls[0].Index)
	assert.Equal(t, 0, *resp.Choices[0].Delta.ToolCalls[0].Index)

	// Input JSON delta without a resolved tool_use block should be skipped.
	acc.Content = []anthropic.ContentBlockUnion{
		anthropicContentUnion("text", `{"type":"text","text":"not a tool"}`),
	}
	resp, err = buildStreamingPartialResponse(acc, e6, true)
	assert.NoError(t, err)
	assert.Nil(t, resp)
	e6OutOfRange := anthropicStreamEvent("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
	resp, err = buildStreamingPartialResponse(acc, e6OutOfRange, true)
	assert.NoError(t, err)
	assert.Nil(t, resp)

	// Thinking delta empty should be skipped.
	e7 := anthropicStreamEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`)
	resp, err = buildStreamingPartialResponse(acc, e7, false)
	assert.NoError(t, err)
	assert.Nil(t, resp)

	// Message delta with empty stop_reason should be skipped.
	e8 := anthropicStreamEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"","stop_sequence":""},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}`)
	resp, err = buildStreamingPartialResponse(acc, e8, false)
	assert.NoError(t, err)
	assert.Nil(t, resp)
}

func Test_buildStreamingPartialResponse_ToolCallDeltaIndexUsesToolCallOrdinal(t *testing.T) {
	acc := anthropic.Message{
		ID:    "acc1",
		Model: anthropic.Model("claude-test"),
		Content: []anthropic.ContentBlockUnion{
			anthropicContentUnion("text", `{"type":"text","text":"before"}`),
			anthropicContentUnion("tool_use", `{"type":"tool_use","id":"id1","name":"fn","input":{}}`),
		},
	}
	event := anthropicStreamEvent(
		"content_block_delta",
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
	)
	resp, err := buildStreamingPartialResponse(acc, event, true)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Choices[0].Delta.ToolCalls, 1)
	require.NotNil(t, resp.Choices[0].Delta.ToolCalls[0].Index)
	assert.Equal(t, 0, *resp.Choices[0].Delta.ToolCalls[0].Index)
	assert.Equal(t, "id1", resp.Choices[0].Delta.ToolCalls[0].ID)
	assert.Equal(t, "fn", resp.Choices[0].Delta.ToolCalls[0].Function.Name)
	assert.Equal(t, `{"a":1}`, string(resp.Choices[0].Delta.ToolCalls[0].Function.Arguments))
}

func Test_buildStreamingFinalResponse_Aggregation(t *testing.T) {
	// Tool use + text + thinking accumulate into final assistant message.
	tool := anthropicContentUnion("tool_use", `{"type":"tool_use","id":"id1","name":"fn","input":{}}`)
	text := anthropicContentUnion("text", `{"type":"text","text":"T"}`)
	think := anthropicContentUnion("thinking", `{"type":"thinking","signature":"s","thinking":"R"}`)
	acc := anthropic.Message{Content: []anthropic.ContentBlockUnion{tool, text, think}}
	final := buildStreamingFinalResponse(acc)
	assert.Equal(t, model.ObjectTypeChatCompletion, final.Object)
	assert.Equal(t, 1, len(final.Choices))
	m := final.Choices[0].Message
	assert.Equal(t, "T", m.Content)
	assert.Equal(t, "R", m.ReasoningContent)
	assert.Equal(t, 1, len(m.ToolCalls))
	assert.Equal(t, "id1", m.ToolCalls[0].ID)
}

func Test_buildChatRequest_AllBranchesAndErrors(t *testing.T) {
	m := New("claude-test")
	temp := 0.7
	topP := 0.4
	maxTokens := 16
	thinking := true
	thinkingTokens := 1024
	req := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("sys"),
			model.NewUserMessage("u"),
		},
		GenerationConfig: model.GenerationConfig{
			Temperature:     &temp,
			TopP:            &topP,
			MaxTokens:       &maxTokens,
			Stream:          false,
			ThinkingEnabled: &thinking,
			ThinkingTokens:  &thinkingTokens,
		},
		Tools: map[string]tool.Tool{},
	}
	chatReq, err := m.buildChatRequest(req)
	assert.NoError(t, err)
	assert.Equal(t, anthropic.Model("claude-test"), chatReq.Model)
	assert.True(t, chatReq.Temperature.Valid())
	assert.True(t, chatReq.TopP.Valid())
	assert.Equal(t, int64(maxTokens), chatReq.MaxTokens)
	// Error when no messages are present in conversation.
	req2 := &model.Request{Messages: []model.Message{model.NewSystemMessage("s")}}
	chatReq, err = m.buildChatRequest(req2)
	assert.Error(t, err)
	assert.Nil(t, chatReq)

	// Stop sequences propagate.
	reqStop := &model.Request{
		Messages: []model.Message{model.NewUserMessage("u")},
		GenerationConfig: model.GenerationConfig{
			Stop: []string{"<END>"},
		},
	}
	chatReq, err = m.buildChatRequest(reqStop)
	assert.NoError(t, err)
	assert.True(t, len(chatReq.StopSequences) == 1)
}

func Test_New_WithAPIKeyAndBaseURL(t *testing.T) {
	m := New("claude-test", WithAPIKey("k"), WithBaseURL("http://x"))
	// Internal fields are checked within the same package.
	assert.Equal(t, "k", m.apiKey)
	assert.Equal(t, "http://x", m.baseURL)
}

func Test_buildChatRequest_ThinkingIgnoredWhenTokensNil(t *testing.T) {
	m := New("claude-test")
	thinking := true
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("u")},
		GenerationConfig: model.GenerationConfig{
			ThinkingEnabled: &thinking,
		},
	}
	chatReq, err := m.buildChatRequest(req)
	assert.NoError(t, err)
	assert.Nil(t, chatReq.Thinking.OfAdaptive)
	assert.Nil(t, chatReq.Thinking.OfEnabled)
	assert.Nil(t, chatReq.Thinking.OfDisabled)
}

func Test_buildChatRequest_AdaptiveThinkingModels(t *testing.T) {
	thinking := true
	thinkingTokens := 1024
	effort := "medium"
	for _, modelName := range []string{
		claudeMythosPreview,
		claudeOpus47,
		claudeOpus46,
		claudeOpus46Alias,
		claudeSonnet46,
		claudeSonnet46Alias,
		claudeOpus46 + "-20260427",
	} {
		t.Run(modelName, func(t *testing.T) {
			m := New(modelName)
			req := &model.Request{
				Messages: []model.Message{model.NewUserMessage("u")},
				GenerationConfig: model.GenerationConfig{
					ThinkingEnabled: &thinking,
					ThinkingTokens:  &thinkingTokens,
					ReasoningEffort: &effort,
				},
			}
			chatReq, err := m.buildChatRequest(req)
			require.NoError(t, err)
			require.NotNil(t, chatReq.Thinking.OfAdaptive)
			assert.Nil(t, chatReq.Thinking.OfEnabled)
			assert.Nil(t, chatReq.Thinking.OfDisabled)
			assert.Equal(t, defaultThinkingDisplay, chatReq.Thinking.OfAdaptive.Display)
			assert.Equal(t, anthropic.OutputConfigEffort(effort), chatReq.OutputConfig.Effort)
			payload := marshalChatRequestMap(t, chatReq)
			thinkingPayload, ok := payload["thinking"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "adaptive", thinkingPayload["type"])
			assert.Equal(t, "summarized", thinkingPayload["display"])
			assert.NotContains(t, thinkingPayload, "budget_tokens")
			outputConfigPayload, ok := payload["output_config"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, effort, outputConfigPayload["effort"])
		})
	}
}

func Test_buildChatRequest_DisabledThinking(t *testing.T) {
	thinking := false
	for _, modelName := range []string{claudeOpus47, claudeOpus46, claudeSonnet46} {
		t.Run(modelName, func(t *testing.T) {
			m := New(modelName)
			req := &model.Request{
				Messages: []model.Message{model.NewUserMessage("u")},
				GenerationConfig: model.GenerationConfig{
					ThinkingEnabled: &thinking,
				},
			}
			chatReq, err := m.buildChatRequest(req)
			require.NoError(t, err)
			require.NotNil(t, chatReq.Thinking.OfDisabled)
			assert.Nil(t, chatReq.Thinking.OfAdaptive)
			assert.Nil(t, chatReq.Thinking.OfEnabled)
			payload := marshalChatRequestMap(t, chatReq)
			thinkingPayload, ok := payload["thinking"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "disabled", thinkingPayload["type"])
		})
	}
}

func Test_buildChatRequest_LegacyDisabledThinkingLeavesThinkingUnset(t *testing.T) {
	thinking := false
	m := New("claude-3-haiku-20240307")
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("u")},
		GenerationConfig: model.GenerationConfig{
			ThinkingEnabled: &thinking,
		},
	}
	chatReq, err := m.buildChatRequest(req)
	require.NoError(t, err)
	assert.Nil(t, chatReq.Thinking.OfAdaptive)
	assert.Nil(t, chatReq.Thinking.OfEnabled)
	assert.Nil(t, chatReq.Thinking.OfDisabled)
	payload := marshalChatRequestMap(t, chatReq)
	assert.NotContains(t, payload, "thinking")
}

func Test_buildChatRequest_MythosDisabledThinkingReturnsError(t *testing.T) {
	thinking := false
	m := New(claudeMythosPreview)
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("u")},
		GenerationConfig: model.GenerationConfig{
			ThinkingEnabled: &thinking,
		},
	}
	chatReq, err := m.buildChatRequest(req)
	require.Error(t, err)
	assert.Nil(t, chatReq)
	assert.Contains(t, err.Error(), "thinking cannot be disabled")
}

func Test_buildChatRequest_NilThinkingEnabledLeavesThinkingUnset(t *testing.T) {
	for _, modelName := range []string{claudeMythosPreview, claudeOpus47, "claude-test"} {
		t.Run(modelName, func(t *testing.T) {
			m := New(modelName)
			req := &model.Request{
				Messages: []model.Message{model.NewUserMessage("u")},
			}
			chatReq, err := m.buildChatRequest(req)
			require.NoError(t, err)
			assert.Nil(t, chatReq.Thinking.OfAdaptive)
			assert.Nil(t, chatReq.Thinking.OfEnabled)
			assert.Nil(t, chatReq.Thinking.OfDisabled)
			payload := marshalChatRequestMap(t, chatReq)
			assert.NotContains(t, payload, "thinking")
		})
	}
}

func Test_buildChatRequest_LegacyThinkingUsesBudgetTokens(t *testing.T) {
	thinking := true
	thinkingTokens := 1024
	m := New("claude-test")
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("u")},
		GenerationConfig: model.GenerationConfig{
			ThinkingEnabled: &thinking,
			ThinkingTokens:  &thinkingTokens,
		},
	}
	chatReq, err := m.buildChatRequest(req)
	require.NoError(t, err)
	require.NotNil(t, chatReq.Thinking.OfEnabled)
	assert.Nil(t, chatReq.Thinking.OfAdaptive)
	assert.Nil(t, chatReq.Thinking.OfDisabled)
	assert.Equal(t, int64(thinkingTokens), chatReq.Thinking.OfEnabled.BudgetTokens)
	payload := marshalChatRequestMap(t, chatReq)
	thinkingPayload, ok := payload["thinking"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "enabled", thinkingPayload["type"])
	assert.Equal(t, float64(thinkingTokens), thinkingPayload["budget_tokens"])
	assert.NotContains(t, thinkingPayload, "display")
}

func marshalChatRequestMap(t *testing.T, chatReq *anthropic.MessageNewParams) map[string]any {
	t.Helper()
	raw, err := json.Marshal(chatReq)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	return payload
}

func Test_convertTools_Multiple(t *testing.T) {
	toolsMap := map[string]tool.Tool{
		"t1": stubTool{
			decl: &tool.Declaration{
				Name:        "t1",
				Description: "d1",
				InputSchema: &tool.Schema{Type: "object"},
			},
		},
		"t2": stubTool{
			decl: &tool.Declaration{
				Name:        "t2",
				Description: "d2",
				InputSchema: &tool.Schema{Type: "object"},
			},
		},
	}
	params := convertTools(toolsMap)
	assert.Equal(t, 2, len(params))
}

func Test_sendErrorResponse(t *testing.T) {
	m := New("claude-test")
	ctx := context.Background()
	ch := make(chan *model.Response, 1)
	m.sendErrorResponse(ctx, ch, model.ErrorTypeAPIError, fmt.Errorf("boom"))
	resp := <-ch
	assert.NotNil(t, resp.Error)
	assert.Equal(t, model.ErrorTypeAPIError, resp.Error.Type)
	assert.True(t, resp.Done)
}

// rtFunc is a helper RoundTripper for mocking HTTP responses.
type rtFunc func(*http.Request) (*http.Response, error)

// RoundTrip implements http.RoundTripper.
func (f rtFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type errReader struct{ err error }

func (r *errReader) Read(_ []byte) (int, error) {
	return 0, r.err
}

func Test_HandleNonStreamingResponse_EndToEnd_NoNetwork(t *testing.T) {
	// Mock HTTP client to return a fixed Anthropic message JSON body.
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			body := `{
                "id":"msg1",
                "model":"claude-3-sonnet",
                "role":"assistant",
                "stop_reason":"end_turn",
                "stop_sequence":"",
                "type":"message",
                "usage":{"cache_creation_input_tokens":1,"cache_read_input_tokens":2,"input_tokens":3,"output_tokens":4,"server_tool_use":{"web_search_requests":0}},
                "content":[{"type":"text","text":"hello"}]
            }`
			h := make(http.Header)
			h.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     h,
			}, nil
		})}
	}
	// Capture callbacks.
	var calledRequest, calledResponse bool
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			_ = ctx
			if req != nil {
				calledRequest = true
			}
		}),
		WithChatResponseCallback(func(ctx context.Context, req *anthropic.MessageNewParams, resp *anthropic.Message) {
			_ = ctx
			if req != nil && resp != nil {
				calledResponse = true
			}
		}),
	)
	ctx := context.Background()
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("U")}}
	ch, err := m.GenerateContent(ctx, req)
	assert.NoError(t, err)
	var got *model.Response
	select {
	case got = <-ch:
	case <-ctx.Done():
	}
	// Validate the mapped response.
	assert.NotNil(t, got)
	assert.True(t, got.Done)
	assert.Nil(t, got.Error)
	assert.Equal(t, "hello", got.Choices[0].Message.Content)
	assert.NotNil(t, got.Usage)
	assert.Equal(t, 3, got.Usage.PromptTokens)
	assert.Equal(t, 4, got.Usage.CompletionTokens)
	assert.True(t, calledRequest)
	assert.True(t, calledResponse)
}

func Test_HandleStreamingResponse_EndToEnd_NoNetwork(t *testing.T) {
	// Mock SSE stream with a minimal sequence covering start, text delta, stop.
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_sse_1","type":"message","role":"assistant","model":"claude-3-sonnet","content":[]}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":""},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"

	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})}
	}

	var chunkCalled bool
	streamCompleteCalled := make(chan struct{})
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithChatChunkCallback(func(_ context.Context, _ *anthropic.MessageNewParams,
			_ *anthropic.MessageStreamEventUnion) {
			chunkCalled = true
		}),
		WithChatStreamCompleteCallback(func(_ context.Context, _ *anthropic.MessageNewParams,
			_ *anthropic.Message, _ error) {
			close(streamCompleteCalled)
		}),
	)
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("U")},
		GenerationConfig: model.GenerationConfig{
			Stream: true,
		},
	}
	ctx := context.Background()
	ch, err := m.GenerateContent(ctx, req)
	assert.NoError(t, err)
	// Expect at least one partial and one final response.
	var partials int
	var final *model.Response
	for resp := range ch {
		if resp.Done {
			final = resp
			select {
			case <-streamCompleteCalled:
				// Success.
			default:
				t.Fatal("stream complete callback must run before final response is emitted")
			}
			break
		}
		if resp.IsPartial {
			partials++
		}
	}
	assert.True(t, partials >= 1)
	assert.NotNil(t, final)
	assert.True(t, final.Done)
	assert.Nil(t, final.Error)
	assert.True(t, chunkCalled)
	select {
	case <-streamCompleteCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream complete callback")
	}
}

func Test_HandleStreamingResponse_StreamErrorUsesNilAccumulator(t *testing.T) {
	streamErr := errors.New("stream read error")

	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(&errReader{err: streamErr}),
			}, nil
		})}
	}

	callbackCalled := make(chan struct{})
	var callbackAcc *anthropic.Message
	var callbackErr error
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithChatStreamCompleteCallback(func(_ context.Context,
			_ *anthropic.MessageNewParams, acc *anthropic.Message, err error) {
			callbackAcc = acc
			callbackErr = err
			close(callbackCalled)
		}),
	)
	ctx := context.Background()
	ch, err := m.GenerateContent(ctx, &model.Request{
		Messages:         []model.Message{model.NewUserMessage("U")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)

	var responses []*model.Response
	for resp := range ch {
		responses = append(responses, resp)
		if resp.Done && resp.Error != nil {
			select {
			case <-callbackCalled:
				assert.Nil(t, callbackAcc)
				assert.ErrorIs(t, callbackErr, streamErr)
			default:
				t.Fatal("stream complete callback must run before terminal error response is emitted")
			}
		}
	}

	require.Len(t, responses, 1)
	assert.NotNil(t, responses[0].Error)
	assert.True(t, responses[0].Done)
	select {
	case <-callbackCalled:
		assert.Nil(t, callbackAcc)
		assert.ErrorIs(t, callbackErr, streamErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream complete callback")
	}
}

func Test_HandleStreamingResponse_ToolInputDeltaOverridesStartInput(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_sse_tool_1","type":"message","role":"assistant","model":"claude-3-sonnet","content":[],"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"a":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1,"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"b\":2}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":""},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})}
	}
	callbackCalled := make(chan struct{})
	var callbackAcc *anthropic.Message
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithShowToolCallDelta(true),
		WithChatStreamCompleteCallback(func(_ context.Context, _ *anthropic.MessageNewParams, acc *anthropic.Message, err error) {
			assert.NoError(t, err)
			callbackAcc = acc
			close(callbackCalled)
		}),
	)
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("U")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	var final *model.Response
	var toolCallDeltas []model.ToolCall
	for resp := range ch {
		if len(resp.Choices) > 0 {
			toolCallDeltas = append(toolCallDeltas, resp.Choices[0].Delta.ToolCalls...)
		}
		if resp.Done {
			final = resp
		}
	}
	require.Len(t, toolCallDeltas, 2)
	assert.Equal(t, "toolu_1", toolCallDeltas[0].ID)
	assert.Equal(t, "lookup", toolCallDeltas[0].Function.Name)
	assert.Equal(t, `{"a":1,`, string(toolCallDeltas[0].Function.Arguments))
	assert.Equal(t, `"b":2}`, string(toolCallDeltas[1].Function.Arguments))
	require.NotNil(t, final)
	require.Nil(t, final.Error)
	require.Len(t, final.Choices, 1)
	require.Len(t, final.Choices[0].Message.ToolCalls, 1)
	assert.JSONEq(t, `{"a":1,"b":2}`, string(final.Choices[0].Message.ToolCalls[0].Function.Arguments))
	select {
	case <-callbackCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream complete callback")
	}
	require.NotNil(t, callbackAcc)
	require.Len(t, callbackAcc.Content, 1)
	toolUse, ok := callbackAcc.Content[0].AsAny().(anthropic.ToolUseBlock)
	require.True(t, ok)
	assert.JSONEq(t, `{"a":1,"b":2}`, string(toolUse.Input))
}

func Test_HandleStreamingResponse_ToolInputDeltaHiddenByDefault(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_sse_tool_1","type":"message","role":"assistant","model":"claude-3-sonnet","content":[],"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"a":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1,"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"b\":2}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":""},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})}
	}
	m := New("claude-test", WithHTTPClientOptions())
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("U")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	var final *model.Response
	var toolCallDeltas []model.ToolCall
	for resp := range ch {
		if len(resp.Choices) > 0 {
			toolCallDeltas = append(toolCallDeltas, resp.Choices[0].Delta.ToolCalls...)
		}
		if resp.Done {
			final = resp
		}
	}
	assert.Empty(t, toolCallDeltas)
	require.NotNil(t, final)
	require.Nil(t, final.Error)
	require.Len(t, final.Choices, 1)
	require.Len(t, final.Choices[0].Message.ToolCalls, 1)
	assert.JSONEq(t, `{"a":1,"b":2}`, string(final.Choices[0].Message.ToolCalls[0].Function.Arguments))
}

func Test_HandleStreamingResponse_ToolInputPreservesStartInputWithoutDelta(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_sse_tool_2","type":"message","role":"assistant","model":"claude-3-sonnet","content":[],"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"lookup","input":{"a":1}}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":""},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})}
	}
	callbackCalled := make(chan struct{})
	var callbackAcc *anthropic.Message
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithChatStreamCompleteCallback(func(_ context.Context, _ *anthropic.MessageNewParams, acc *anthropic.Message, err error) {
			assert.NoError(t, err)
			callbackAcc = acc
			close(callbackCalled)
		}),
	)
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("U")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	var final *model.Response
	for resp := range ch {
		if resp.Done {
			final = resp
		}
	}
	require.NotNil(t, final)
	require.Nil(t, final.Error)
	require.Len(t, final.Choices, 1)
	require.Len(t, final.Choices[0].Message.ToolCalls, 1)
	assert.JSONEq(t, `{"a":1}`, string(final.Choices[0].Message.ToolCalls[0].Function.Arguments))
	select {
	case <-callbackCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream complete callback")
	}
	require.NotNil(t, callbackAcc)
	require.Len(t, callbackAcc.Content, 1)
	toolUse, ok := callbackAcc.Content[0].AsAny().(anthropic.ToolUseBlock)
	require.True(t, ok)
	assert.JSONEq(t, `{"a":1}`, string(toolUse.Input))
}

func Test_HandleStreamingResponse_ServerToolInputDeltaOverridesStartInput(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_sse_server_tool_1","type":"message","role":"assistant","model":"claude-3-sonnet","content":[],"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"seed"}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"latest weather\"}"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":""},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})}
	}
	callbackCalled := make(chan struct{})
	var callbackAcc *anthropic.Message
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithChatStreamCompleteCallback(func(_ context.Context, _ *anthropic.MessageNewParams, acc *anthropic.Message, err error) {
			assert.NoError(t, err)
			callbackAcc = acc
			close(callbackCalled)
		}),
	)
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("U")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	var final *model.Response
	for resp := range ch {
		if resp.Done {
			final = resp
		}
	}
	require.NotNil(t, final)
	require.Nil(t, final.Error)
	select {
	case <-callbackCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream complete callback")
	}
	require.NotNil(t, callbackAcc)
	require.Len(t, callbackAcc.Content, 1)
	serverToolUse, ok := callbackAcc.Content[0].AsAny().(anthropic.ServerToolUseBlock)
	require.True(t, ok)
	rawInput, marshalErr := json.Marshal(serverToolUse.Input)
	require.NoError(t, marshalErr)
	assert.JSONEq(t, `{"query":"latest weather"}`, string(rawInput))
}

func Test_HandleStreamingResponse_TruncatedToolInputDeltaIsRepaired(t *testing.T) {
	buildSSE := func(partialJSON string, includeBlockStop bool) string {
		lines := []string{
			"event: message_start",
			`data: {"type":"message_start","message":{"id":"msg_sse_tool_3","type":"message","role":"assistant","model":"claude-3-sonnet","content":[],"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":3,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_3","name":"lookup","input":{}}}`,
			"",
			"event: content_block_delta",
			fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, partialJSON),
			"",
		}
		if includeBlockStop {
			lines = append(lines,
				"event: content_block_stop",
				`data: {"type":"content_block_stop","index":0}`,
				"",
			)
		}
		lines = append(lines,
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		)
		return strings.Join(lines, "\n") + "\n"
	}

	runStream := func(t *testing.T, ctx context.Context, sse string) (*model.Response, *anthropic.Message) {
		t.Helper()
		orig := model.DefaultNewHTTPClient
		t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
		model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
			return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				h := make(http.Header)
				h.Set("Content-Type", "text/event-stream")
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
			})}
		}
		callbackCalled := make(chan struct{})
		var callbackAcc *anthropic.Message
		var callbackErr error
		m := New(
			"claude-test",
			WithHTTPClientOptions(),
			WithChatStreamCompleteCallback(func(_ context.Context, _ *anthropic.MessageNewParams, acc *anthropic.Message, err error) {
				callbackAcc = acc
				callbackErr = err
				close(callbackCalled)
			}),
		)
		ch, err := m.GenerateContent(ctx, &model.Request{
			Messages:         []model.Message{model.NewUserMessage("U")},
			GenerationConfig: model.GenerationConfig{Stream: true},
		})
		require.NoError(t, err)
		var final *model.Response
		for resp := range ch {
			if resp.Done {
				final = resp
			}
		}
		require.NotNil(t, final)
		require.Nil(t, final.Error)
		select {
		case <-callbackCalled:
		case <-time.After(3 * time.Second):
			t.Fatal("timeout waiting for stream complete callback")
		}
		require.NoError(t, callbackErr)
		require.NotNil(t, callbackAcc)
		return final, callbackAcc
	}

	for _, includeStop := range []bool{true, false} {
		t.Run(fmt.Sprintf("default_does_not_silently_repair_blockStop_%v", includeStop), func(t *testing.T) {
			final, callbackAcc := runStream(t, context.Background(), buildSSE(`{"path":"/etc/pass`, includeStop))
			require.Len(t, callbackAcc.Content, 1)
			toolUse, ok := callbackAcc.Content[0].AsAny().(anthropic.ToolUseBlock)
			require.True(t, ok)
			assert.JSONEq(t, `{}`, string(toolUse.Input), "without opt-in, truncated JSON must fall back to {} instead of closing truncated strings")
			require.NotEmpty(t, final.Choices)
			require.Len(t, final.Choices[0].Message.ToolCalls, 1)
			assert.JSONEq(t, `{}`, string(final.Choices[0].Message.ToolCalls[0].Function.Arguments))
		})

		t.Run(fmt.Sprintf("opt_in_repairs_truncated_json_blockStop_%v", includeStop), func(t *testing.T) {
			inv := agent.NewInvocation()
			agent.WithToolCallArgumentsJSONRepairEnabled(true)(&inv.RunOptions)
			ctx := agent.NewInvocationContext(context.Background(), inv)

			final, callbackAcc := runStream(t, ctx, buildSSE(`{"a":1`, includeStop))
			require.Len(t, callbackAcc.Content, 1)
			toolUse, ok := callbackAcc.Content[0].AsAny().(anthropic.ToolUseBlock)
			require.True(t, ok)
			assert.JSONEq(t, `{"a":1}`, string(toolUse.Input))
			require.NotEmpty(t, final.Choices)
			require.Len(t, final.Choices[0].Message.ToolCalls, 1)
			assert.JSONEq(t, `{"a":1}`, string(final.Choices[0].Message.ToolCalls[0].Function.Arguments))
		})
	}
}

func Test_HandleStreamingResponse_CompletesWithoutMessageStopWhenStopReasonDeltaPresent(t *testing.T) {
	sseWithDeltaNoStop := ssePrelude +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":1,"output_tokens":1}}` + "\n\n"

	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sseWithDeltaNoStop)),
			}, nil
		})}
	}

	m := New("claude-test", WithHTTPClientOptions(), WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)

	var final *model.Response
	for r := range ch {
		if r.Error != nil {
			t.Fatalf("unexpected stream error: %v", r.Error)
		}
		if r.Done {
			final = r
		}
	}
	require.NotNil(t, final)
	require.NotEmpty(t, final.Choices)
	assert.Equal(t, "hello", final.Choices[0].Message.Content)

	// A stop_reason seeded only in message_start (with no message_delta or
	// message_stop) must still be rejected as premature EOF.
	sseStartStopReasonOnly := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_pre","type":"message","role":"assistant","model":"claude-3-sonnet","stop_reason":"end_turn","content":[]}}` + "\n\n"
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sseStartStopReasonOnly)),
			}, nil
		})}
	}
	m2 := New("claude-test", WithHTTPClientOptions(), WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)))
	ch2, err := m2.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	var sawPrematureErr bool
	for r := range ch2 {
		if r.Error != nil && strings.Contains(r.Error.Message, "message_stop") {
			sawPrematureErr = true
		}
	}
	assert.True(t, sawPrematureErr, "stop_reason on message_start alone must not satisfy completion")
}

func Test_StreamingMessageAccumulator_HelperGuards(t *testing.T) {
	var nilAcc *streamingMessageAccumulator
	assert.Equal(t, anthropic.Message{}, nilAcc.Message())
	require.EqualError(t, nilAcc.Accumulate(anthropic.MessageStreamEventUnion{}), "accumulate: cannot accumulate into nil accumulator")
	require.NoError(t, nilAcc.Finalize())
	acc := newStreamingMessageAccumulator()
	_, _, err := acc.lastContentBlock()
	require.EqualError(t, err, "no content block")
	block := anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage(`{"seed":1}`)}
	appendInputJSONDelta(nil, nil, "")
	appendInputJSONDelta(&block, nil, `{"ignored":true}`)
	assert.JSONEq(t, `{"seed":1}`, string(block.Input))
	started := false
	appendInputJSONDelta(&block, &started, "")
	assert.False(t, started)
	assert.JSONEq(t, `{"seed":1}`, string(block.Input))
	appendInputJSONDelta(&block, &started, `{"fresh":1`)
	assert.True(t, started)
	assert.Equal(t, `{"fresh":1`, string(block.Input))
	appendInputJSONDelta(&block, &started, `,"next":2}`)
	assert.JSONEq(t, `{"fresh":1,"next":2}`, string(block.Input))
	require.NoError(t, finalizeStreamingMessage(nil))
	require.NoError(t, refreshContentBlockRawJSON(nil))
	acc.message = anthropic.Message{
		Content: []anthropic.ContentBlockUnion{{Type: "tool_use", Input: json.RawMessage(`{"done":true}`)}},
	}
	require.NoError(t, acc.Finalize())
	assert.True(t, acc.finalized)
	acc.message.Content[0].Input = json.RawMessage("{")
	require.NoError(t, acc.Finalize())
}

func Test_StreamingMessageAccumulator_DeltaVariants(t *testing.T) {
	acc := newStreamingMessageAccumulator()
	acc.message = anthropic.Message{Content: []anthropic.ContentBlockUnion{{Type: "text", Text: "Hello"}}}
	acc.inputDeltaStartedAt = []bool{false}
	require.NoError(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`)))
	require.NoError(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"type":"char_location","cited_text":"Hello","document_index":0,"document_title":"Doc","start_char_index":0,"end_char_index":5}}}`)))
	require.NoError(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_stop","index":0}`)))
	acc.message.Content = append(acc.message.Content, anthropic.ContentBlockUnion{Type: "thinking", Thinking: "Plan", Signature: "sig"})
	acc.inputDeltaStartedAt = append(acc.inputDeltaStartedAt, false)
	require.NoError(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":" more"}}`)))
	require.NoError(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"-next"}}`)))
	require.NoError(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_stop","index":1}`)))
	require.NoError(t, acc.Finalize())
	require.Len(t, acc.message.Content, 2)
	textBlock, ok := acc.message.Content[0].AsAny().(anthropic.TextBlock)
	require.True(t, ok)
	assert.Equal(t, "Hello world", textBlock.Text)
	require.Len(t, textBlock.Citations, 1)
	citation, ok := textBlock.Citations[0].AsAny().(anthropic.CitationCharLocation)
	require.True(t, ok)
	assert.Equal(t, int64(0), citation.StartCharIndex)
	assert.Equal(t, int64(5), citation.EndCharIndex)
	thinkingBlock, ok := acc.message.Content[1].AsAny().(anthropic.ThinkingBlock)
	require.True(t, ok)
	assert.Equal(t, "Plan more", thinkingBlock.Thinking)
	assert.Equal(t, "sig-next", thinkingBlock.Signature)
}

func Test_StreamingMessageAccumulator_ErrorPaths(t *testing.T) {
	acc := newStreamingMessageAccumulator()
	require.ErrorContains(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`)), "no content block")
	require.ErrorContains(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_stop","index":0}`)), "no content block")
}

func Test_repairToolUseInputIfNeeded(t *testing.T) {
	t.Run("empty input becomes empty object", func(t *testing.T) {
		block := anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage("")}
		repairToolUseInputIfNeeded(&block)
		assert.JSONEq(t, `{}`, string(block.Input))
	})
	t.Run("truncated object is repaired", func(t *testing.T) {
		block := anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage("{")}
		repairToolUseInputIfNeeded(&block)
		assert.JSONEq(t, `{}`, string(block.Input))
		require.NoError(t, refreshContentBlockRawJSON(&block))
	})
	t.Run("valid input is unchanged", func(t *testing.T) {
		block := anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage(`{"a":1}`)}
		repairToolUseInputIfNeeded(&block)
		assert.JSONEq(t, `{"a":1}`, string(block.Input))
	})
	t.Run("non tool blocks are ignored", func(t *testing.T) {
		block := anthropic.ContentBlockUnion{Type: "text", Text: "hello"}
		repairToolUseInputIfNeeded(&block)
		assert.Equal(t, "hello", block.Text)
	})
}

func Test_StreamingMessageAccumulator_IncompleteToolUseInputFinalizes(t *testing.T) {
	acc := newStreamingMessageAccumulator()
	acc.message.Content = []anthropic.ContentBlockUnion{{Type: "tool_use", Input: json.RawMessage("{")}}
	acc.inputDeltaStartedAt = []bool{false}
	require.NoError(t, acc.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_stop","index":0}`)))
	require.NoError(t, acc.Finalize())
	assert.JSONEq(t, `{}`, string(acc.message.Content[0].Input))

	acc3 := newStreamingMessageAccumulator()
	acc3.message.Content = []anthropic.ContentBlockUnion{{Type: "tool_use", Input: json.RawMessage("null")}}
	acc3.inputDeltaStartedAt = []bool{false}
	require.NoError(t, acc3.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_stop","index":0}`)))
	assert.Equal(t, json.RawMessage("{}"), acc3.message.Content[0].Input)

	acc2 := newStreamingMessageAccumulator()
	acc2.message.Content = []anthropic.ContentBlockUnion{{Type: "text", Input: json.RawMessage("{")}}
	acc2.inputDeltaStartedAt = []bool{false}
	require.Error(t, acc2.Accumulate(mustMessageStreamEventUnion(t,
		`{"type":"content_block_stop","index":0}`)))
	assert.Equal(t, json.RawMessage("{"), acc2.message.Content[0].Input)

	block := &anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage("{")}
	require.NoError(t, refreshContentBlockRawJSON(block))
	assert.JSONEq(t, `{}`, string(block.Input))

	require.NoError(t, finalizeStreamingMessage(&anthropic.Message{
		Content: []anthropic.ContentBlockUnion{{Type: "tool_use", Input: json.RawMessage("{")}},
	}))
}

func Test_ensureValidToolInput(t *testing.T) {
	// nil input — no-op.
	var nilBlock *anthropic.ContentBlockUnion
	ensureValidToolInput(nilBlock) // should not panic

	// non-tool_use block — no-op.
	nonTool := &anthropic.ContentBlockUnion{Type: "text", Input: json.RawMessage("{bad")}
	ensureValidToolInput(nonTool)
	assert.Equal(t, json.RawMessage("{bad"), nonTool.Input, "non-tool_use Input must not be modified")

	// tool_use with nil Input — reset to {}.
	nilInput := &anthropic.ContentBlockUnion{Type: "tool_use"}
	ensureValidToolInput(nilInput)
	assert.Equal(t, json.RawMessage("{}"), nilInput.Input)

	// tool_use with empty Input — reset to {}.
	emptyInput := &anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage("")}
	ensureValidToolInput(emptyInput)
	assert.Equal(t, json.RawMessage("{}"), emptyInput.Input)

	// tool_use with whitespace-only Input — reset to {}.
	wsInput := &anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage("  ")}
	ensureValidToolInput(wsInput)
	assert.Equal(t, json.RawMessage("{}"), wsInput.Input)

	// tool_use with partial JSON — reset to {}.
	partialInput := &anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage("{")}
	ensureValidToolInput(partialInput)
	assert.Equal(t, json.RawMessage("{}"), partialInput.Input)

	// tool_use with literal "null" (json.Valid("null") is true) — reset to {}.
	nullLiteral := &anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage("null")}
	ensureValidToolInput(nullLiteral)
	assert.Equal(t, json.RawMessage("{}"), nullLiteral.Input)

	// tool_use with valid JSON — unchanged.
	validInput := &anthropic.ContentBlockUnion{Type: "tool_use", Input: json.RawMessage(`{"key":"val"}`)}
	ensureValidToolInput(validInput)
	assert.Equal(t, json.RawMessage(`{"key":"val"}`), validInput.Input)
}

func mustMessageStreamEventUnion(t *testing.T, raw string) anthropic.MessageStreamEventUnion {
	t.Helper()
	var event anthropic.MessageStreamEventUnion
	require.NoError(t, event.UnmarshalJSON([]byte(raw)))
	return event
}

func Test_HandleStreamingResponse_ContextCancelStillCallsCallback(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_sse_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-3-sonnet\",\"content\":[]}}",
		"",
		"event: content_block_start",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
		"",
		"event: content_block_delta",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}",
		"",
		"",
	}, "\n")

	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})}
	}

	callbackCalled := make(chan struct{})
	var callbackAcc *anthropic.Message
	var callbackErr error
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithChatStreamCompleteCallback(func(_ context.Context,
			_ *anthropic.MessageNewParams, acc *anthropic.Message, err error) {
			callbackAcc = acc
			callbackErr = err
			close(callbackCalled)
		}),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	responseChan := make(chan *model.Response)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)

	select {
	case <-callbackCalled:
		assert.Nil(t, callbackAcc)
		require.ErrorIs(t, callbackErr, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream complete callback")
	}
	select {
	case resp := <-responseChan:
		t.Fatalf("unexpected response: %#v", resp)
	default:
	}
}

// errReadCloser is an io.ReadCloser that returns the configured bytes and
// then surfaces a transport-level error on the next read, simulating a TCP
// RST during a streaming SSE response.
type errReadCloser struct {
	pre []byte
	off int
	err error
}

func (e *errReadCloser) Read(p []byte) (int, error) {
	if e.off < len(e.pre) {
		n := copy(p, e.pre[e.off:])
		e.off += n
		return n, nil
	}
	return 0, e.err
}
func (e *errReadCloser) Close() error { return nil }

const ssePrelude = "event: message_start\n" +
	"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_pre\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-3-sonnet\",\"content\":[]}}\n\n"

const sseFullSuccess = ssePrelude +
	"event: content_block_start\n" +
	"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
	"event: content_block_stop\n" +
	"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: message_delta\n" +
	"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}\n\n" +
	"event: message_stop\n" +
	"data: {\"type\":\"message_stop\"}\n\n"

// Test_HandleStreamingResponse_ZeroOptionsSingleAttempt verifies that a model
// constructed without WithStreamRetry makes exactly one streaming HTTP call
// and surfaces the first transport failure (legacy at-most-once behaviour).
func Test_HandleStreamingResponse_ZeroOptionsSingleAttempt(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			body := &errReadCloser{
				pre: []byte(ssePrelude),
				err: fmt.Errorf("read: connection reset by peer"),
			}
			return &http.Response{StatusCode: 200, Header: h, Body: body}, nil
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 16)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var sawErr bool
	var errMsg string
	for r := range responseChan {
		if r.Error != nil {
			sawErr = true
			errMsg = r.Error.Message
		}
	}
	require.True(t, sawErr, "zero-option model should surface the stream error")
	require.Contains(t, errMsg, "connection reset by peer")
	require.NotContains(t, errMsg, "anthropic stream failed after")
	require.Equal(t, int32(1), atomic.LoadInt32(&attempts),
		"zero-option model must not retry streaming requests")
}

// Test_HandleStreamingResponse_RetriesMidStreamTCPRST simulates the exact
// failure mode the production trace exposed: the HTTP request returns 200 OK
// and starts streaming, then the TCP connection dies (connection reset by
// peer) before any chunk reaches the response channel. The Anthropic SDK's
// own retry logic cannot recover this case because the HTTP response was
// already "successful" from the transport layer's point of view. Our
// per-stream retry must restart the entire streaming request and recover on
// the next attempt.
func Test_HandleStreamingResponse_RetriesMidStreamTCPRST(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			if n == 1 {
				// 200 OK but the body errors mid-stream — same shape as a
				// TCP RST during SSE consumption.
				body := &errReadCloser{
					pre: []byte(ssePrelude), // partial SSE then RST
					err: fmt.Errorf("read tcp 192.168.0.97:56051->160.79.104.10:443: read: connection reset by peer"),
				}
				return &http.Response{StatusCode: 200, Header: h, Body: body}, nil
			}
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sseFullSuccess)),
			}, nil
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		// Disable the SDK's built-in retry so this test exercises ONLY our
		// per-stream retry layer.
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 16)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var (
		sawText bool
		sawErr  bool
	)
	for r := range responseChan {
		if r.Error != nil {
			sawErr = true
		}
		for _, c := range r.Choices {
			if c.Message.Content == "hello" || c.Delta.Content == "hello" {
				sawText = true
			}
		}
	}
	require.False(t, sawErr, "stream should not surface an error after a successful retry")
	require.True(t, sawText, "expected the recovered attempt's content to reach the caller")
	require.Equal(t, int32(2), atomic.LoadInt32(&attempts),
		"handleStreamingResponse should have made exactly 2 HTTP attempts (1 mid-stream failure + 1 success)")
}

// Test_HandleStreamingResponse_DoesNotRetryAfterChunkCallback verifies that
// WithChatChunkCallback delivery counts as caller-visible output: a transport
// failure after prelude SSE events must not retry and leak raw chunks from a
// second attempt.
func Test_HandleStreamingResponse_DoesNotRetryAfterChunkCallback(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			body := &errReadCloser{
				pre: []byte(ssePrelude),
				err: fmt.Errorf("read: connection reset by peer"),
			}
			return &http.Response{StatusCode: 200, Header: h, Body: body}, nil
		})}
	}

	var chunkCallbacks int32
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
		WithChatChunkCallback(func(_ context.Context, _ *anthropic.MessageNewParams,
			_ *anthropic.MessageStreamEventUnion) {
			atomic.AddInt32(&chunkCallbacks, 1)
		}),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 8)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var sawErr bool
	for r := range responseChan {
		if r.Error != nil {
			sawErr = true
		}
	}
	require.True(t, sawErr, "stream should surface the terminal error")
	require.Equal(t, int32(1), atomic.LoadInt32(&attempts),
		"must not retry after chunk callback delivery from a failed attempt")
	require.Greater(t, atomic.LoadInt32(&chunkCallbacks), int32(0),
		"chunk callback should have observed prelude events from the failed attempt")
}

// Test_HandleStreamingResponse_RetryCappedAfterMaxAttempts verifies that when
// every streaming attempt is interrupted, handleStreamingResponse gives up
// after maxRetries+1 attempts and surfaces the error to the caller rather
// than spinning forever. The SDK's built-in retry is disabled here so the
// total attempt count is governed entirely by our wrapper.
func Test_HandleStreamingResponse_RetryCappedAfterMaxAttempts(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			return nil, fmt.Errorf("write tcp 192.168.0.97:443: write: broken pipe")
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 4)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var errCount int
	for r := range responseChan {
		if r.Error != nil {
			errCount++
		}
	}
	require.GreaterOrEqual(t, errCount, 1, "caller should observe the terminal stream error")
	require.Equal(t, int32(3), atomic.LoadInt32(&attempts),
		"handleStreamingResponse should attempt initial + 2 retries = 3 calls")
}

// Test_HandleStreamingResponse_DoesNotRetryFatalErrors ensures we don't waste
// retry budget on errors that will obviously fail again (auth, malformed
// request, etc.). Treating these as retryable would slow down the unhappy
// path without ever recovering.
func Test_HandleStreamingResponse_DoesNotRetryFatalErrors(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "application/json")
			body := `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
			return &http.Response{StatusCode: 401, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 4)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var terminalErr *model.ResponseError
	for r := range responseChan {
		if r.Error != nil {
			terminalErr = r.Error
		}
	}
	require.NotNil(t, terminalErr, "caller must receive the 401 terminal error")
	assert.NotContains(t, terminalErr.Message, "anthropic stream failed after",
		"non-retryable error must not take the exhausted-retries wrapper")
	require.Equal(t, int32(1), atomic.LoadInt32(&attempts),
		"a 401 authentication failure must not be retried")
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "opaque transport stall" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func Test_isStreamRetryableError_HTTPStatusBoundaries(t *testing.T) {
	require.True(t, isStreamRetryableError(fmt.Errorf("received http status 503")))
	require.True(t, isStreamRetryableError(fmt.Errorf("status 502 service unavailable")))
	require.True(t, isStreamRetryableError(fmt.Errorf("wrapped: %w", io.ErrUnexpectedEOF)))
	require.True(t, isStreamRetryableError(fmt.Errorf("wrapped: %w", syscall.ECONNRESET)))
	require.True(t, isStreamRetryableError(fmt.Errorf("wrapped: %w", syscall.EPIPE)))
	require.True(t, isStreamRetryableError(fmt.Errorf("wrapped: %w", timeoutNetErr{})))
	require.False(t, isStreamRetryableError(fmt.Errorf("port 5031 refused")))
	require.False(t, isStreamRetryableError(fmt.Errorf("error code 5031")))
	require.False(t, isStreamRetryableError(fmt.Errorf(
		`post "http://localhost:503/v1/messages": 401 unauthorized`,
	)))
}

func Test_isStreamRetryableError_AnthropicAPIErrorUsesStatusCode(t *testing.T) {
	proxyURL, err := url.Parse("http://localhost:503/v1/messages")
	require.NoError(t, err)
	apiErr := &anthropic.Error{
		StatusCode: 401,
		Request:    &http.Request{Method: "POST", URL: proxyURL},
		Response:   &http.Response{StatusCode: 401, Status: "401 Unauthorized"},
	}
	require.False(t, isStreamRetryableError(apiErr))
	apiErr.StatusCode = 503
	apiErr.Response = &http.Response{StatusCode: 503, Status: "503 Service Unavailable"}
	require.True(t, isStreamRetryableError(apiErr))
}

// Test_HandleStreamingResponse_PreservesSDKRetryPolicy documents that outer
// stream retry no longer forces WithMaxRetries(0). Tests that need a fixed
// HTTP attempt count still disable the SDK budget explicitly via
// WithAnthropicClientOptions(WithMaxRetries(0)).
func Test_HandleStreamingResponse_PreservesSDKRetryPolicy(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			return nil, fmt.Errorf("connection reset by peer")
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		// Explicit SDK MaxRetries(0) keeps this assertion about the outer
		// WithStreamRetry budget alone. Production leaves the SDK policy intact.
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 4)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	for range responseChan {
	}
	require.Equal(t, int32(3), atomic.LoadInt32(&attempts),
		"with SDK MaxRetries(0), WithStreamRetry(2) makes initial + 2 outer retries")
}

// Test_HandleStreamingResponse_EOFWithoutMessageStopRetries verifies quiet
// scanner EOF before message_stop is treated as premature termination and
// retried when no caller-visible output was delivered.
func Test_HandleStreamingResponse_EOFWithoutMessageStopRetries(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			if n == 1 {
				// message_start only — clean EOF without message_stop.
				return &http.Response{
					StatusCode: 200,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader(ssePrelude)),
				}, nil
			}
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sseFullSuccess)),
			}, nil
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 16)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var sawText, sawErr bool
	for r := range responseChan {
		if r.Error != nil {
			sawErr = true
		}
		for _, c := range r.Choices {
			if c.Message.Content == "hello" || c.Delta.Content == "hello" {
				sawText = true
			}
		}
	}
	require.False(t, sawErr)
	require.True(t, sawText)
	require.Equal(t, int32(2), atomic.LoadInt32(&attempts))
}

// Test_HandleStreamingResponse_EOFAfterVisibleDeltaDoesNotRetry ensures that
// once a text delta reached the caller, missing message_stop is terminal.
func Test_HandleStreamingResponse_EOFAfterVisibleDeltaDoesNotRetry(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	partialWithText := ssePrelude +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n"
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(partialWithText)),
			}, nil
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 16)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var sawErr bool
	var errMsg string
	for r := range responseChan {
		if r.Error != nil {
			sawErr = true
			errMsg = r.Error.Message
		}
	}
	require.True(t, sawErr)
	require.Contains(t, errMsg, "message_stop")
	require.Equal(t, int32(1), atomic.LoadInt32(&attempts),
		"must not retry after caller-visible text delta")
}

// Test_HandleStreamingResponse_AttemptDeadlineRetriesWhileParentLive verifies
// that DeadlineExceeded from an attempt-local timeout stays retryable when the
// parent context has not been canceled.
func Test_HandleStreamingResponse_AttemptDeadlineRetriesWhileParentLive(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			if n == 1 {
				return nil, fmt.Errorf("request timeout: %w", context.DeadlineExceeded)
			}
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sseFullSuccess)),
			}, nil
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 16)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var sawText, sawErr bool
	for r := range responseChan {
		if r.Error != nil {
			sawErr = true
		}
		for _, c := range r.Choices {
			if c.Message.Content == "hello" || c.Delta.Content == "hello" {
				sawText = true
			}
		}
	}
	require.False(t, sawErr)
	require.True(t, sawText)
	require.Equal(t, int32(2), atomic.LoadInt32(&attempts))
}

// Test_HandleStreamingResponse_ExpiredParentNeverRetries ensures a canceled
// parent context stops the outer retry loop immediately.
func Test_HandleStreamingResponse_ExpiredParentNeverRetries(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			return nil, fmt.Errorf("connection reset by peer")
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	responseChan := make(chan *model.Response, 4)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	for range responseChan {
	}
	require.LessOrEqual(t, atomic.LoadInt32(&attempts), int32(1),
		"expired parent must not drive outer stream retries")
}

// Test_HandleStreamingResponse_RetryInvokesStreamCompleteCallbackOnce verifies
// intermediate retryable failures do not emit stream-complete callbacks.
func Test_HandleStreamingResponse_RetryInvokesStreamCompleteCallbackOnce(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			if n == 1 {
				body := &errReadCloser{
					pre: []byte(ssePrelude),
					err: fmt.Errorf("read: connection reset by peer"),
				}
				return &http.Response{StatusCode: 200, Header: h, Body: body}, nil
			}
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sseFullSuccess)),
			}, nil
		})}
	}

	var callbackCount int32
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(2, 1*time.Millisecond, 5*time.Millisecond),
		WithChatStreamCompleteCallback(func(_ context.Context, _ *anthropic.MessageNewParams,
			_ *anthropic.Message, err error) {
			atomic.AddInt32(&callbackCount, 1)
			require.NoError(t, err)
		}),
	)

	ctx := context.Background()
	responseChan := make(chan *model.Response, 16)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	for range responseChan {
	}
	require.Equal(t, int32(1), atomic.LoadInt32(&callbackCount))
	require.Equal(t, int32(2), atomic.LoadInt32(&attempts))
}

func Test_effectiveStreamMaxRetries_PositiveOverride(t *testing.T) {
	m := New("claude-test", WithStreamRetry(7, 0, 0))
	assert.Equal(t, 7, m.effectiveStreamMaxRetries())
}

func Test_streamRetryBackoff_DefaultAndCustom(t *testing.T) {
	defaultModel := New("claude-test")
	assert.Equal(t, defaultStreamRetryBaseBackoff, defaultModel.streamRetryBackoff(1))
	assert.Equal(t, defaultStreamRetryBaseBackoff*2, defaultModel.streamRetryBackoff(2))
	assert.Equal(t, defaultStreamRetryMaxBackoff, defaultModel.streamRetryBackoff(20))

	customModel := New("claude-test", WithStreamRetry(5, 10*time.Millisecond, 15*time.Millisecond))
	assert.Equal(t, 10*time.Millisecond, customModel.streamRetryBackoff(1))
	assert.Equal(t, 15*time.Millisecond, customModel.streamRetryBackoff(3))
}

func Test_isStreamRetryableError_NilAndTransportPatterns(t *testing.T) {
	require.False(t, isStreamRetryableError(nil))
	require.True(t, isStreamRetryableError(fmt.Errorf("read: connection reset by peer")))
	require.True(t, isStreamRetryableError(fmt.Errorf("http2: server sent GOAWAY")))
}

func Test_containsHTTPStatusContext_EmptyCode(t *testing.T) {
	require.False(t, containsHTTPStatusContext("status 503", ""))
}

func Test_HandleStreamingResponse_DoesNotRetryAfterPartialDelivery(t *testing.T) {
	partialThenRST := ssePrelude +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n"

	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			body := &errReadCloser{
				pre: []byte(partialThenRST),
				err: fmt.Errorf("read tcp: read: connection reset by peer"),
			}
			return &http.Response{StatusCode: 200, Header: h, Body: body}, nil
		})}
	}

	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(3, 1*time.Millisecond, 5*time.Millisecond),
	)

	responseChan := make(chan *model.Response, 8)
	m.handleStreamingResponse(context.Background(), anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	var sawErr bool
	for r := range responseChan {
		if r.Error != nil {
			sawErr = true
		}
	}
	require.True(t, sawErr)
	require.Equal(t, int32(1), atomic.LoadInt32(&attempts),
		"must not retry after the caller already received a partial chunk")
}

func Test_HandleStreamingResponse_CancelDuringRetryBackoff(t *testing.T) {
	var attempts int32
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&attempts, 1)
			return nil, fmt.Errorf("write tcp: write: broken pipe")
		})}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()

	callbackCalled := make(chan struct{})
	var callbackErr error
	m := New(
		"claude-test",
		WithHTTPClientOptions(),
		WithAnthropicClientOptions(anthropicopt.WithMaxRetries(0)),
		WithStreamRetry(5, 50*time.Millisecond, 100*time.Millisecond),
		WithChatStreamCompleteCallback(func(_ context.Context,
			_ *anthropic.MessageNewParams, _ *anthropic.Message, err error) {
			callbackErr = err
			close(callbackCalled)
		}),
	)

	responseChan := make(chan *model.Response, 4)
	m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	close(responseChan)

	for range responseChan {
	}
	select {
	case <-callbackCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream complete callback")
	}
	require.ErrorIs(t, callbackErr, context.Canceled)
	require.Equal(t, int32(1), atomic.LoadInt32(&attempts))
}

func Test_HandleStreamingResponse_ContextCancelWhileSendingFinalResponse(t *testing.T) {
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: 200,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(sseFullSuccess)),
			}, nil
		})}
	}

	ctx, cancel := context.WithCancel(context.Background())
	responseChan := make(chan *model.Response, 1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		m := New("claude-test", WithHTTPClientOptions())
		m.handleStreamingResponse(ctx, anthropic.MessageNewParams{}, responseChan)
	}()

	<-responseChan // consume the partial chunk so the handler blocks on the final response
	cancel()
	<-done
	close(responseChan)

	for range responseChan {
	}
}

func Test_HTTPClientOptions_AndAnthropicClientOptions(t *testing.T) {
	// Use WithHTTPClientOptions to inject custom Transport without overriding DefaultNewHTTPClient.
	// Also call WithHTTPClientName and WithAnthropicClientOptions to cover these paths.
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		h := make(http.Header)
		h.Set("Content-Type", "application/json")
		body := `{
            "id":"msg1",
            "model":"claude-3-sonnet",
            "role":"assistant",
            "stop_reason":"end_turn",
            "stop_sequence":"",
            "type":"message",
            "usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":1,"output_tokens":2,"server_tool_use":{"web_search_requests":0}},
            "content":[{"type":"text","text":"world"}]
        }`
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	m := New("claude-test",
		WithHTTPClientOptions(WithHTTPClientName("test-client"), WithHTTPClientTransport(rt)),
		// Exercise client options append path.
		WithAnthropicClientOptions(anthropicopt.WithAPIKey("dummy-key-2")),
	)

	ctx := context.Background()
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("U")}}
	ch, err := m.GenerateContent(ctx, req)
	assert.NoError(t, err)
	resp := <-ch
	assert.NotNil(t, resp)
	assert.Nil(t, resp.Error)
	assert.True(t, resp.Done)
	assert.Equal(t, "world", resp.Choices[0].Message.Content)
}

func Test_HandleNonStreamingResponse_ErrorPath_NoNetwork(t *testing.T) {
	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 500,
				Body:       io.NopCloser(strings.NewReader("oops")),
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
			}, nil
		})}
	}
	m := New("claude-test", WithHTTPClientOptions())
	ctx := context.Background()
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("U")}}
	ch, err := m.GenerateContent(ctx, req)
	assert.NoError(t, err)
	got := <-ch
	assert.NotNil(t, got)
	assert.NotNil(t, got.Error)
	assert.True(t, got.Done)
}

// anthropicContentUnion creates a ContentBlockUnion with a raw JSON payload.
func anthropicContentUnion(_ string, raw string) anthropic.ContentBlockUnion {
	var u anthropic.ContentBlockUnion
	_ = json.Unmarshal([]byte(raw), &u)
	return u
}

// anthropicStreamEvent creates a MessageStreamEventUnion with a raw JSON payload.
func anthropicStreamEvent(_ string, raw string) anthropic.MessageStreamEventUnion {
	var u anthropic.MessageStreamEventUnion
	_ = json.Unmarshal([]byte(raw), &u)
	return u
}

func Test_New_WithChannelBufferSizeAndRequestOptions(t *testing.T) {
	optSize := 1024
	m := New("claude-test", WithChannelBufferSize(optSize), WithAnthropicRequestOptions())
	assert.Equal(t, optSize, m.channelBufferSize)
	assert.Equal(t, 0, len(m.anthropicRequestOptions))

	// Non-positive size falls back to default.
	m2 := New("claude-test", WithChannelBufferSize(0))
	assert.Equal(t, defaultChannelBufferSize, m2.channelBufferSize)
}

func Test_New_WithRequestOptions_Appends(t *testing.T) {
	m := New("claude-test")
	assert.Equal(t, 0, len(m.anthropicRequestOptions))

	m = New("claude-test",
		WithAnthropicRequestOptions(anthropicopt.WithAPIKey("k1")),
		WithAnthropicRequestOptions(anthropicopt.WithAPIKey("k2")),
	)
	assert.Equal(t, 2, len(m.anthropicRequestOptions))
}

func Test_convertMessages_AssistantWithToolCalls(t *testing.T) {
	msgs := []model.Message{
		model.NewUserMessage("U"),
		{
			Role:    model.RoleAssistant,
			Content: "A",
			ToolCalls: []model.ToolCall{
				{
					ID:   "c1",
					Type: functionToolType,
					Function: model.FunctionDefinitionParam{
						Name:      "f",
						Arguments: []byte("{}"),
					},
				},
			},
		},
		{
			Role:    model.RoleTool,
			Content: "r1",
			ToolID:  "t1",
		},
	}
	converted, systemPrompts, err := convertMessages(msgs)
	assert.NoError(t, err)
	assert.Equal(t, 0, len(systemPrompts))
	assert.Equal(t, 3, len(converted))
	// Assistant should remain a separate message, not merged with neighboring tool results.
	assert.True(t, len(converted[1].Content) >= 1)
	assert.NotNil(t, converted[1].Content[0].OfText)
}

// testStubCounter is a stub TokenCounter for testing token tailoring.
type testStubCounter struct{}

func (testStubCounter) CountTokens(
	ctx context.Context,
	message model.Message,
) (int, error) {
	return 1, nil
}

func (testStubCounter) CountTokensRange(
	ctx context.Context,
	messages []model.Message,
	start,
	end int,
) (int, error) {
	if start < 0 || end > len(messages) || start >= end {
		return 0, fmt.Errorf("invalid range: start=%d, end=%d, len=%d", start, end, len(messages))
	}
	return end - start, nil
}

// testStubStrategy is a stub TailoringStrategy for testing.
type testStubStrategy struct{}

func (testStubStrategy) TailorMessages(
	ctx context.Context,
	messages []model.Message,
	maxTokens int,
) ([]model.Message, error) {
	if len(messages) <= 1 {
		return messages, nil
	}
	// Drop the second message to make tailoring observable.
	return append([]model.Message{messages[0]}, messages[2:]...), nil
}

type overflowTailoringStrategy struct {
	tailored []model.Message
}

func (s overflowTailoringStrategy) TailorMessages(
	ctx context.Context,
	messages []model.Message,
	maxTokens int,
) ([]model.Message, error) {
	return s.tailored, errors.New("minimal protected context exceeds token budget")
}

// TestWithTokenTailoring tests token tailoring functionality in Anthropic.
func TestWithTokenTailoring(t *testing.T) {
	// Capture the built Anthropic request to check messages count reflects tailoring.
	var captured *anthropic.MessageNewParams
	m := New("test-model",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(100),
		WithTokenCounter(testStubCounter{}),
		WithTailoringStrategy(testStubStrategy{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	// Two user messages; strategy will drop the second one.
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("A"),
		model.NewUserMessage("B"),
	}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	// Drain once to trigger request path; may error due to no API key.
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// After tailoring, messages should be reduced (1 message after tailoring).
	require.Len(t, captured.Messages, 1, "expected 1 message after tailoring, got %d", len(captured.Messages))
}

func TestWithTokenTailoring_UsesProtectedContextOnOverflow(t *testing.T) {
	tailored := []model.Message{
		model.NewSystemMessage("sys"),
		model.NewUserMessage("q"),
	}
	m := &Model{
		name:                 "test-model",
		enableTokenTailoring: true,
		maxInputTokens:       1,
		tailoringStrategy:    overflowTailoringStrategy{tailored: tailored},
	}
	req := &model.Request{Messages: []model.Message{
		model.NewSystemMessage("sys"),
		model.NewUserMessage("old"),
		model.NewUserMessage("q"),
	}}

	m.applyTokenTailoring(context.Background(), req)

	require.Equal(t, tailored, req.Messages)
}

// TestWithEnableTokenTailoring_SimpleMode tests simple token tailoring mode.
func TestWithEnableTokenTailoring_SimpleMode(t *testing.T) {
	// Capture the built Anthropic request to check messages count reflects tailoring.
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet", // Known model with 200000 context window
		WithEnableTokenTailoring(true),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	// Create many messages to trigger tailoring.
	// With claude-3-5-sonnet (contextWindow=200000), maxInputTokens=130000 (65% ratio).
	messages := []model.Message{model.NewSystemMessage("You are a helpful assistant.")}
	for i := 0; i < 500; i++ {
		messages = append(messages, model.NewUserMessage(fmt.Sprintf("Message %d: %s", i, strings.Repeat("lorem ipsum ", 100))))
	}

	req := &model.Request{Messages: messages}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	// Drain once to trigger request path; may error due to no API key.
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// After tailoring, messages should be reduced.
	require.Less(t, len(captured.Messages), len(messages), "expected messages to be tailored, got %d (original: %d)", len(captured.Messages), len(messages))
}

// TestWithEnableTokenTailoring_AdvancedMode tests advanced token tailoring mode.
func TestWithEnableTokenTailoring_AdvancedMode(t *testing.T) {
	// Capture the built Anthropic request to check messages count reflects tailoring.
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(1000), // Custom max input tokens
		WithTokenCounter(testStubCounter{}),
		WithTailoringStrategy(testStubStrategy{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	// Two user messages; strategy will drop the second one.
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("A"),
		model.NewUserMessage("B"),
	}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	// Drain once to trigger request path; may error due to no API key.
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// After tailoring, messages should be reduced to 1 message.
	require.Len(t, captured.Messages, 1, "expected 1 message after tailoring, got %d", len(captured.Messages))
}

// TestWithEnableTokenTailoring_Disabled tests disabled token tailoring.
func TestWithEnableTokenTailoring_Disabled(t *testing.T) {
	// Capture the built Anthropic request to check messages count reflects tailoring.
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(false),
		WithMaxInputTokens(100), // This should be ignored when tailoring is disabled
		WithTokenCounter(testStubCounter{}),
		WithTailoringStrategy(testStubStrategy{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	// Two user messages; should NOT be tailored when disabled.
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("A"),
		model.NewUserMessage("B"),
	}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	// Drain once to trigger request path; may error due to no API key.
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// When tailoring disabled, messages should be unchanged (2 messages).
	require.Len(t, captured.Messages, 2, "expected 2 messages when tailoring disabled, got %d", len(captured.Messages))
}

// TestWithEnableTokenTailoring_UnknownModel tests tailoring with unknown model.
func TestWithEnableTokenTailoring_UnknownModel(t *testing.T) {
	// Capture the built Anthropic request.
	var captured *anthropic.MessageNewParams
	m := New("unknown-model-xyz", // Unknown model should fallback to the 128000-token default context window
		WithEnableTokenTailoring(true),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	// Create messages large enough to trigger tailoring with the unknown-model fallback window.
	messages := []model.Message{model.NewSystemMessage("You are a helpful assistant.")}
	for i := 0; i < 50; i++ {
		messages = append(messages, model.NewUserMessage(fmt.Sprintf("Message %d: %s", i, strings.Repeat("lorem ipsum ", 1000))))
	}

	req := &model.Request{Messages: messages}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	// Drain once to trigger request path; may error due to no API key.
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// Messages should be tailored even with unknown model (using fallback context window).
	require.Less(t, len(captured.Messages), len(messages), "expected messages to be tailored with unknown model, got %d (original: %d)", len(captured.Messages), len(messages))
}

// TestWithEnableTokenTailoring_SafetyMarginAndRatioLimit tests safety margin and ratio limit.
func TestWithEnableTokenTailoring_SafetyMarginAndRatioLimit(t *testing.T) {
	// Capture the built Anthropic request.
	var captured *anthropic.MessageNewParams
	m := New("deepseek-chat", // Known model with 131072 context window
		WithEnableTokenTailoring(true),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	// Create many messages to trigger aggressive tailoring.
	messages := []model.Message{model.NewSystemMessage("You are a helpful assistant.")}
	for i := 0; i < 1200; i++ {
		messages = append(messages, model.NewUserMessage(fmt.Sprintf("Message %d: %s", i, strings.Repeat("lorem ipsum ", 40))))
	}

	req := &model.Request{Messages: messages}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	// Drain once to trigger request path; may error due to no API key.
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// After tailoring, messages should be significantly reduced.
	require.Less(t, len(captured.Messages), len(messages), "expected messages to be tailored, got %d (original: %d)", len(captured.Messages), len(messages))
	// With 100% ratio limit and safety margin (10%), protocol overhead (512), reserve output (2048),
	// we expect roughly 88-90% of the original messages to be kept.
	require.GreaterOrEqual(t, len(captured.Messages), int(float64(len(messages))*0.70), "expected at least 70%% messages to be kept, got %d (original: %d)", len(captured.Messages), len(messages))
	require.LessOrEqual(t, len(captured.Messages), int(float64(len(messages))*0.95), "expected at most 95%% messages to be kept due to safety margin, got %d (original: %d)", len(captured.Messages), len(messages))
}

// errorStrategy always returns error for testing error paths.
type errorStrategy struct{}

func (errorStrategy) TailorMessages(
	ctx context.Context,
	messages []model.Message,
	maxTokens int,
) ([]model.Message, error) {
	return nil, fmt.Errorf("tailoring error")
}

// TestWithEnableTokenTailoring_ErrorInTailoring tests error handling in tailoring.
func TestWithEnableTokenTailoring_ErrorInTailoring(t *testing.T) {
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(100),
		WithTokenCounter(testStubCounter{}),
		WithTailoringStrategy(errorStrategy{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("A"),
		model.NewUserMessage("B"),
	}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// When tailoring fails, original messages should be preserved.
	require.Len(t, captured.Messages, 2, "expected original messages when tailoring fails, got %d", len(captured.Messages))
}

// errorCounter always returns error for testing error paths.
type errorCounter struct{}

func (errorCounter) CountTokens(
	ctx context.Context,
	message model.Message,
) (int, error) {
	return 0, fmt.Errorf("count error")
}

func (errorCounter) CountTokensRange(
	ctx context.Context,
	messages []model.Message,
	start,
	end int,
) (int, error) {
	return 0, fmt.Errorf("count range error")
}

// TestWithEnableTokenTailoring_ErrorInCountTokens tests error handling in token counting.
func TestWithEnableTokenTailoring_ErrorInCountTokens(t *testing.T) {
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(100),
		WithTokenCounter(errorCounter{}),
		WithTailoringStrategy(testStubStrategy{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("A"),
		model.NewUserMessage("B"),
	}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// Tailoring succeeds but token counting fails, messages should be tailored.
	require.Len(t, captured.Messages, 1, "expected tailored messages even when token counting fails, got %d", len(captured.Messages))
	// MaxTokens defaults to 4096 when unset (Anthropic requires max_tokens >= 1).
	require.Equal(t, int64(4096), captured.MaxTokens)
}

// zeroTokenCounter always returns 0 for testing edge cases.
type zeroTokenCounter struct{}

func (zeroTokenCounter) CountTokens(
	ctx context.Context,
	message model.Message,
) (int, error) {
	return 0, nil
}

func (zeroTokenCounter) CountTokensRange(
	ctx context.Context,
	messages []model.Message,
	start,
	end int,
) (int, error) {
	return 0, nil
}

// TestWithEnableTokenTailoring_RemainingTokensNegative tests remainingTokens <= 0 case.
func TestWithEnableTokenTailoring_RemainingTokensNegative(t *testing.T) {
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(1), // Very small limit to trigger negative remaining tokens.
		WithTokenCounter(&zeroTokenCounter{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("A"),
		model.NewUserMessage("B"),
	}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	require.Equal(t, int64(4096), captured.MaxTokens)
}

// TestWithEnableTokenTailoring_AutoSetMaxTokens tests automatic MaxTokens setting.
func TestWithEnableTokenTailoring_AutoSetMaxTokens(t *testing.T) {
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(10000),
		WithTokenCounter(zeroTokenCounter{}),
		WithTailoringStrategy(testStubStrategy{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("A"),
		model.NewUserMessage("B"),
	}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// Anthropic requires max_tokens >= 1; apply framework default when unset.
	require.Equal(t, int64(4096), captured.MaxTokens)
}

func TestBuildChatRequest_ClampsMaxTokensToModelCap(t *testing.T) {
	m := New("claude-3-5-sonnet-20241022")
	over := 64000
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{
			MaxTokens: &over,
		},
	}
	chatReq, err := m.buildChatRequest(req)
	require.NoError(t, err)
	require.Equal(t, int64(8192), chatReq.MaxTokens)
}

// TestWithEnableTokenTailoring_UserSpecifiedMaxTokens tests user-specified MaxTokens is preserved.
func TestWithEnableTokenTailoring_UserSpecifiedMaxTokens(t *testing.T) {
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(10000),
		WithTokenCounter(zeroTokenCounter{}),
		WithTailoringStrategy(testStubStrategy{}),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	userMaxTokens := 2048
	req := &model.Request{
		Messages: []model.Message{
			model.NewUserMessage("A"),
			model.NewUserMessage("B"),
		},
		GenerationConfig: model.GenerationConfig{
			MaxTokens: &userMaxTokens,
		},
	}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// User-specified MaxTokens should be preserved.
	require.Equal(t, int64(userMaxTokens), captured.MaxTokens, "expected user-specified MaxTokens to be preserved")
}

// TestWithEnableTokenTailoring_LazyInitialization tests lazy initialization of counter and strategy.
func TestWithEnableTokenTailoring_LazyInitialization(t *testing.T) {
	var captured *anthropic.MessageNewParams
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		// No counter or strategy provided, should lazy-initialize.
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	messages := []model.Message{model.NewSystemMessage("System")}
	for i := 0; i < 100; i++ {
		messages = append(messages, model.NewUserMessage(fmt.Sprintf("Message %d: %s", i, strings.Repeat("lorem ipsum ", 20))))
	}

	req := &model.Request{Messages: messages}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err, "GenerateContent: %v", err)
	select {
	case <-ch:
	case <-time.After(100 * time.Millisecond):
	}

	require.NotNil(t, captured, "expected request callback to capture request")
	// Should have tailored messages using lazy-initialized counter/strategy.
	require.Less(t, len(captured.Messages), len(messages), "expected messages to be tailored with lazy-initialized components, got %d (original: %d)", len(captured.Messages), len(messages))
}

// TestWithEnableTokenTailoring_EmptyMessages tests empty messages edge case.
func TestWithEnableTokenTailoring_EmptyMessages(t *testing.T) {
	m := New("claude-3-5-sonnet",
		WithEnableTokenTailoring(true),
		WithMaxInputTokens(100),
		WithTokenCounter(testStubCounter{}),
		WithTailoringStrategy(testStubStrategy{}),
	)

	req := &model.Request{Messages: []model.Message{}}

	ch, err := m.GenerateContent(context.Background(), req)
	require.Error(t, err, "GenerateContent should fail with empty messages")
	require.Nil(t, ch, "expected nil channel with empty messages")
}

// ============================================================================
// Prompt Cache Tests
// ============================================================================

// TestPromptCache_DefaultDisabled tests that prompt cache is disabled by default.
func TestPromptCache_DefaultDisabled(t *testing.T) {
	m := New("claude-3-5-sonnet")
	assert.False(t, m.cacheSystemPrompt, "cache system prompt should be disabled by default")
	assert.False(t, m.cacheTools, "cache tools should be disabled by default")
	assert.False(t, m.cacheMessages, "cache messages should be disabled by default")
}

// TestWithCacheSystemPrompt tests the WithCacheSystemPrompt option.
func TestWithCacheSystemPrompt(t *testing.T) {
	t.Run("enable cache system prompt", func(t *testing.T) {
		opts := &options{}
		WithCacheSystemPrompt(true)(opts)
		assert.True(t, opts.cacheSystemPrompt)
	})

	t.Run("disable cache system prompt", func(t *testing.T) {
		opts := &options{}
		WithCacheSystemPrompt(false)(opts)
		assert.False(t, opts.cacheSystemPrompt)
	})
}

// TestWithCacheTools tests the WithCacheTools option.
func TestWithCacheTools(t *testing.T) {
	t.Run("enable cache tools", func(t *testing.T) {
		opts := &options{}
		WithCacheTools(true)(opts)
		assert.True(t, opts.cacheTools)
	})

	t.Run("disable cache tools", func(t *testing.T) {
		opts := &options{}
		WithCacheTools(false)(opts)
		assert.False(t, opts.cacheTools)
	})
}

// TestApplyCacheControlToSystem tests the applyCacheControlToSystem method.
func TestApplyCacheControlToSystem(t *testing.T) {
	m := New("claude-3-5-sonnet")

	t.Run("empty prompts", func(t *testing.T) {
		prompts := []anthropic.TextBlockParam{}
		result := m.applyCacheControlToSystem(prompts)
		assert.Empty(t, result)
	})

	t.Run("single prompt", func(t *testing.T) {
		prompts := []anthropic.TextBlockParam{
			{Type: "text", Text: "System prompt"},
		}
		result := m.applyCacheControlToSystem(prompts)
		assert.Len(t, result, 1)
		// Check that cache control is set on the last (and only) item
		assert.NotEmpty(t, result[0].CacheControl.Type)
	})

	t.Run("multiple prompts - cache control on last", func(t *testing.T) {
		// Create fresh prompts for this test
		prompts := []anthropic.TextBlockParam{
			{Type: "text", Text: "System 1"},
			{Type: "text", Text: "System 2"},
			{Type: "text", Text: "System 3"},
		}
		result := m.applyCacheControlToSystem(prompts)
		assert.Len(t, result, 3)
		// Check that cache control is set on the last item
		assert.NotEmpty(t, result[2].CacheControl.Type)
	})
}

// TestApplyCacheControlToTools tests the applyCacheControlToTools method.
func TestApplyCacheControlToTools(t *testing.T) {
	m := New("claude-3-5-sonnet", WithCacheTools(true))

	t.Run("empty tools", func(t *testing.T) {
		tools := []anthropic.ToolUnionParam{}
		result := m.applyCacheControlToTools(tools)
		assert.Empty(t, result)
	})

	t.Run("single tool", func(t *testing.T) {
		tools := []anthropic.ToolUnionParam{
			{OfTool: &anthropic.ToolParam{Name: "calc"}},
		}
		result := m.applyCacheControlToTools(tools)
		assert.Len(t, result, 1)
		// Check that cache control is set
		assert.NotNil(t, result[0].OfTool.CacheControl)
	})

	t.Run("multiple tools - cache control on last", func(t *testing.T) {
		tools := []anthropic.ToolUnionParam{
			{OfTool: &anthropic.ToolParam{Name: "calc"}},
			{OfTool: &anthropic.ToolParam{Name: "time"}},
			{OfTool: &anthropic.ToolParam{Name: "search"}},
		}
		result := m.applyCacheControlToTools(tools)
		assert.Len(t, result, 3)
		// Check that cache control is set on the last item only
		assert.NotEmpty(t, result[2].OfTool.CacheControl.Type)
		assert.Empty(t, result[0].OfTool.CacheControl.Type)
		assert.Empty(t, result[1].OfTool.CacheControl.Type)
	})

	t.Run("does not modify original", func(t *testing.T) {
		original := []anthropic.ToolUnionParam{
			{OfTool: &anthropic.ToolParam{Name: "calc"}},
		}
		_ = m.applyCacheControlToTools(original)
		// Original should not be modified
		assert.Empty(t, original[0].OfTool.CacheControl.Type)
	})
}

// ptrString returns a pointer to a string.
func ptrString(s string) *string {
	return &s
}

// TestWithCacheMessages tests the WithCacheMessages option.
func TestWithCacheMessages(t *testing.T) {
	t.Run("enable cache messages", func(t *testing.T) {
		opts := &options{}
		WithCacheMessages(true)(opts)
		assert.True(t, opts.cacheMessages)
	})

	t.Run("disable cache messages", func(t *testing.T) {
		opts := &options{}
		WithCacheMessages(false)(opts)
		assert.False(t, opts.cacheMessages)
	})
}

// TestCacheMessages_DefaultDisabled tests that cache messages is disabled by default.
func TestCacheMessages_DefaultDisabled(t *testing.T) {
	m := New("claude-3-5-sonnet")
	assert.False(t, m.cacheMessages, "cache messages should be disabled by default")
}

// TestFindLastAssistantMessageIndex tests the findLastAssistantMessageIndex method.
func TestFindLastAssistantMessageIndex(t *testing.T) {
	m := New("claude-3-5-sonnet")

	tests := []struct {
		name     string
		messages []anthropic.MessageParam
		expected int
	}{
		{
			name:     "empty messages",
			messages: []anthropic.MessageParam{},
			expected: -1,
		},
		{
			name: "only user message",
			messages: []anthropic.MessageParam{
				{Role: "user"},
			},
			expected: -1,
		},
		{
			name: "user then assistant then user",
			messages: []anthropic.MessageParam{
				{Role: "user"},
				{Role: "assistant"},
				{Role: "user"},
			},
			expected: 1, // Index of assistant message
		},
		{
			name: "multiple assistant messages",
			messages: []anthropic.MessageParam{
				{Role: "user"},
				{Role: "assistant"},
				{Role: "user"},
				{Role: "assistant"},
				{Role: "user"},
			},
			expected: 3, // Index of last assistant before final user
		},
		{
			name: "ends with assistant - no valid index",
			messages: []anthropic.MessageParam{
				{Role: "user"},
				{Role: "assistant"},
			},
			expected: -1, // We don't cache the final assistant message
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := m.findLastAssistantMessageIndex(tt.messages)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestApplyCacheControlToMessages tests the applyCacheControlToMessages method.
func TestApplyCacheControlToMessages(t *testing.T) {
	m := New("claude-3-5-sonnet")

	t.Run("empty messages", func(t *testing.T) {
		messages := []anthropic.MessageParam{}
		result := m.applyCacheControlToMessages(messages, 0)
		assert.Empty(t, result)
	})

	t.Run("invalid index - negative", func(t *testing.T) {
		messages := []anthropic.MessageParam{
			{Role: "user"},
		}
		result := m.applyCacheControlToMessages(messages, -1)
		assert.Len(t, result, 1)
	})

	t.Run("invalid index - out of bounds", func(t *testing.T) {
		messages := []anthropic.MessageParam{
			{Role: "user"},
		}
		result := m.applyCacheControlToMessages(messages, 5)
		assert.Len(t, result, 1)
	})

	t.Run("valid index with text content", func(t *testing.T) {
		messages := []anthropic.MessageParam{
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hello"}},
			}},
			{Role: "assistant", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hi there"}},
			}},
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "How are you?"}},
			}},
		}
		result := m.applyCacheControlToMessages(messages, 1)
		assert.Len(t, result, 3)
		// Check that cache control is applied to the assistant message
		assert.NotNil(t, result[1].Content[0].OfText.CacheControl)
	})
}

// TestApplyCacheControl tests the applyCacheControl method with independent multi-breakpoint strategy.
func TestApplyCacheControl(t *testing.T) {
	t.Run("all breakpoints applied when multi-turn with tools", func(t *testing.T) {
		m := New("claude-3-5-sonnet",
			WithCacheMessages(true),
			WithCacheTools(true),
			WithCacheSystemPrompt(true),
		)

		messages := []anthropic.MessageParam{
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hello"}},
			}},
			{Role: "assistant", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hi there"}},
			}},
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "How are you?"}},
			}},
		}
		systemPrompts := []anthropic.TextBlockParam{
			{Text: "You are a helpful assistant."},
		}
		tools := []anthropic.ToolUnionParam{
			{OfTool: &anthropic.ToolParam{Name: "calc"}},
		}

		resultSys, resultTools, resultMsgs := m.applyCacheControl(systemPrompts, tools, messages)

		// All three breakpoints should be set independently
		assert.NotEmpty(t, resultSys[0].CacheControl.Type, "system should have cache control")
		assert.NotNil(t, resultTools[0].OfTool.CacheControl, "tools should have cache control")
		assert.NotNil(t, resultMsgs[1].Content[0].OfText.CacheControl, "assistant message should have cache control")
	})

	t.Run("system and tools cached even when messages disabled", func(t *testing.T) {
		m := New("claude-3-5-sonnet",
			WithCacheMessages(false),
			WithCacheTools(true),
			WithCacheSystemPrompt(true),
		)

		messages := []anthropic.MessageParam{
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hello"}},
			}},
			{Role: "assistant", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hi there"}},
			}},
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "How are you?"}},
			}},
		}
		systemPrompts := []anthropic.TextBlockParam{
			{Text: "You are a helpful assistant."},
		}
		tools := []anthropic.ToolUnionParam{
			{OfTool: &anthropic.ToolParam{Name: "calc"}},
		}

		resultSys, resultTools, resultMsgs := m.applyCacheControl(systemPrompts, tools, messages)

		// System and tools should have cache control
		assert.NotEmpty(t, resultSys[0].CacheControl.Type, "system should have cache control")
		assert.NotNil(t, resultTools[0].OfTool.CacheControl, "tools should have cache control")
		// Messages should NOT have cache control
		assert.Empty(t, resultMsgs[1].Content[0].OfText.CacheControl.Type, "assistant message should not have cache control")
	})

	t.Run("only system when no tools and messages disabled", func(t *testing.T) {
		m := New("claude-3-5-sonnet",
			WithCacheMessages(false),
			WithCacheTools(true),
			WithCacheSystemPrompt(true),
		)

		messages := []anthropic.MessageParam{
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hello"}},
			}},
		}
		systemPrompts := []anthropic.TextBlockParam{
			{Text: "You are a helpful assistant."},
		}
		tools := []anthropic.ToolUnionParam{}

		resultSys, resultTools, _ := m.applyCacheControl(systemPrompts, tools, messages)

		assert.NotEmpty(t, resultSys[0].CacheControl.Type, "system should have cache control")
		assert.Empty(t, resultTools)
	})

	t.Run("no breakpoints when all caching disabled", func(t *testing.T) {
		m := New("claude-3-5-sonnet")

		messages := []anthropic.MessageParam{
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hello"}},
			}},
			{Role: "assistant", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Hi"}},
			}},
			{Role: "user", Content: []anthropic.ContentBlockParamUnion{
				{OfText: &anthropic.TextBlockParam{Text: "Bye"}},
			}},
		}
		systemPrompts := []anthropic.TextBlockParam{
			{Text: "System"},
		}
		tools := []anthropic.ToolUnionParam{
			{OfTool: &anthropic.ToolParam{Name: "calc"}},
		}

		resultSys, resultTools, resultMsgs := m.applyCacheControl(systemPrompts, tools, messages)

		assert.Empty(t, resultSys[0].CacheControl.Type, "system should not have cache control")
		assert.Empty(t, resultTools[0].OfTool.CacheControl.Type, "tools should not have cache control")
		assert.Empty(t, resultMsgs[1].Content[0].OfText.CacheControl.Type, "messages should not have cache control")
	})
}

// TestIntegration_AutoOptimalCacheStrategy tests the full integration of auto cache optimization.
func TestIntegration_AutoOptimalCacheStrategy(t *testing.T) {
	largeSystemContent := strings.Repeat("This is a large system prompt. ", 200)

	// Capture the built Anthropic request
	var captured *anthropic.MessageNewParams

	orig := model.DefaultNewHTTPClient
	t.Cleanup(func() { model.DefaultNewHTTPClient = orig })
	model.DefaultNewHTTPClient = func(_ ...HTTPClientOption) model.HTTPClient {
		return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			body := `{
				"id":"msg1",
				"model":"claude-3-sonnet",
				"role":"assistant",
				"stop_reason":"end_turn",
				"type":"message",
				"usage":{"cache_creation_input_tokens":100,"cache_read_input_tokens":50,"input_tokens":200,"output_tokens":50},
				"content":[{"type":"text","text":"Hello!"}]
			}`
			h := make(http.Header)
			h.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     h,
			}, nil
		})}
	}

	m := New("claude-3-5-sonnet",
		WithCacheSystemPrompt(true),
		WithCacheMessages(true),
		WithHTTPClientOptions(),
		WithChatRequestCallback(func(ctx context.Context, req *anthropic.MessageNewParams) {
			captured = req
		}),
	)

	// Multi-turn conversation
	req := &model.Request{
		Messages: []model.Message{
			{Role: model.RoleSystem, Content: largeSystemContent},
			{Role: model.RoleUser, Content: "Hello"},
			{Role: model.RoleAssistant, Content: "Hi there!"},
			{Role: model.RoleUser, Content: "How are you?"},
		},
	}

	ch, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err)

	// Drain the channel
	for range ch {
	}

	require.NotNil(t, captured, "expected request callback to capture request")

	// Verify that cache control was applied to system prompt
	assert.NotEmpty(t, captured.System[0].CacheControl.Type, "expected cache control on system prompt")

	// Verify that cache control was applied to assistant message
	foundCacheControl := false
	for _, msg := range captured.Messages {
		if msg.Role == "assistant" {
			for _, content := range msg.Content {
				if content.OfText != nil && content.OfText.CacheControl.Type != "" {
					foundCacheControl = true
					break
				}
			}
		}
	}
	assert.True(t, foundCacheControl, "expected cache control to be automatically applied to assistant message")
}

// TestChatRequestCallbackSynchronous verifies that
// chatRequestCallback is invoked synchronously inside
// GenerateContent, before the response goroutine starts.
func TestChatRequestCallbackSynchronous(t *testing.T) {
	tests := []struct {
		name   string
		stream bool
	}{
		{name: "non_streaming", stream: false},
		{name: "streaming", stream: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := model.DefaultNewHTTPClient
			t.Cleanup(func() {
				model.DefaultNewHTTPClient = orig
			})
			if tt.stream {
				sse := strings.Join([]string{
					"event: message_start",
					`data: {"type":"message_start",` +
						`"message":{"id":"m1",` +
						`"type":"message",` +
						`"role":"assistant",` +
						`"model":"claude","content":[]}}`,
					"",
					"event: content_block_start",
					`data: {"type":` +
						`"content_block_start",` +
						`"index":0,"content_block":` +
						`{"type":"text","text":""}}`,
					"",
					"event: content_block_delta",
					`data: {"type":` +
						`"content_block_delta",` +
						`"index":0,"delta":` +
						`{"type":"text_delta",` +
						`"text":"hi"}}`,
					"",
					"event: content_block_stop",
					`data: {"type":` +
						`"content_block_stop","index":0}`,
					"",
					"event: message_delta",
					`data: {"type":"message_delta",` +
						`"delta":{"stop_reason":` +
						`"end_turn","stop_sequence":""},` +
						`"usage":{` +
						`"cache_creation_input_tokens":0,` +
						`"cache_read_input_tokens":0,` +
						`"input_tokens":0,` +
						`"output_tokens":0,` +
						`"server_tool_use":` +
						`{"web_search_requests":0}}}`,
					"",
					"event: message_stop",
					`data: {"type":"message_stop"}`,
					"",
				}, "\n") + "\n"
				model.DefaultNewHTTPClient = func(
					_ ...HTTPClientOption,
				) model.HTTPClient {
					return &http.Client{
						Transport: rtFunc(
							func(_ *http.Request,
							) (*http.Response, error) {
								h := make(http.Header)
								h.Set("Content-Type",
									"text/event-stream")
								return &http.Response{
									StatusCode: 200,
									Header:     h,
									Body: io.NopCloser(
										strings.NewReader(sse)),
								}, nil
							}),
					}
				}
			} else {
				body := `{"id":"m1","model":"claude",` +
					`"role":"assistant",` +
					`"stop_reason":"end_turn",` +
					`"stop_sequence":"",` +
					`"type":"message",` +
					`"usage":{` +
					`"cache_creation_input_tokens":0,` +
					`"cache_read_input_tokens":0,` +
					`"input_tokens":1,` +
					`"output_tokens":1,` +
					`"server_tool_use":` +
					`{"web_search_requests":0}},` +
					`"content":[{"type":"text",` +
					`"text":"hi"}]}`
				model.DefaultNewHTTPClient = func(
					_ ...HTTPClientOption,
				) model.HTTPClient {
					return &http.Client{
						Transport: rtFunc(
							func(_ *http.Request,
							) (*http.Response, error) {
								h := make(http.Header)
								h.Set("Content-Type",
									"application/json")
								return &http.Response{
									StatusCode: 200,
									Header:     h,
									Body: io.NopCloser(
										strings.NewReader(body)),
								}, nil
							}),
					}
				}
			}

			var callCount int64
			m := New("claude-test",
				WithHTTPClientOptions(),
				WithChatRequestCallback(
					func(_ context.Context,
						_ *anthropic.MessageNewParams,
					) {
						callCount++
					}),
			)

			req := &model.Request{
				Messages: []model.Message{
					model.NewUserMessage("hi"),
				},
				GenerationConfig: model.GenerationConfig{
					Stream: tt.stream,
				},
			}

			ch, err := m.GenerateContent(
				context.Background(), req)
			require.NoError(t, err)

			// Callback must have fired synchronously
			// before GenerateContent returned.
			assert.Equal(t, int64(1), callCount,
				"callback must execute exactly once "+
					"before GenerateContent returns")

			// Drain the channel to avoid goroutine leak.
			for range ch {
			}

			// Confirm no extra invocations after drain.
			assert.Equal(t, int64(1), callCount,
				"callback must not be called more than once")
		})
	}
}
