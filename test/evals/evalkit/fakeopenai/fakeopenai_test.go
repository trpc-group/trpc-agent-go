//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package fakeopenai_test

import (
	"context"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/fakeopenai"
)

func TestChatSSEFragmentedToolCall(t *testing.T) {
	srv := fakeopenai.New(
		fakeopenai.ChatSSEToolCall("call-chat-1", "lookup", `{"ord`, `er_id":"`, `ORD-1"}`),
	)
	defer srv.Close()

	m := openai.New("fake-chat",
		openai.WithAPIKey("test-key"),
		openai.WithBaseURL(srv.BaseURLV1()),
	)
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("lookup ORD-1")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
	var finalToolCall *model.ToolCall
	for resp := range ch {
		if resp.Error != nil {
			t.Fatalf("unexpected error response: %+v", resp.Error)
		}
		if !resp.IsPartial && len(resp.Choices) > 0 && len(resp.Choices[0].Message.ToolCalls) > 0 {
			tc := resp.Choices[0].Message.ToolCalls[0]
			finalToolCall = &tc
		}
	}
	if finalToolCall == nil {
		t.Fatal("expected assembled non-partial tool call from Chat SSE stream")
	}
	if finalToolCall.ID != "call-chat-1" || finalToolCall.Function.Name != "lookup" ||
		string(finalToolCall.Function.Arguments) != `{"order_id":"ORD-1"}` {
		t.Fatalf("unexpected assembled tool call: %+v", finalToolCall)
	}
}

func TestResponsesSSEFragmentedToolCall(t *testing.T) {
	srv := fakeopenai.New(
		fakeopenai.ResponsesSSEToolCall("resp-1", "fc-1", "call-resp-1", "lookup", `{"tick`, `et":"`, `TKT-9"}`),
	)
	defer srv.Close()

	m := responses.New("fake-resp",
		responses.WithAPIKey("test-key"),
		responses.WithBaseURL(srv.URL()),
	)
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("lookup TKT-9")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
	var finalToolCall *model.ToolCall
	for resp := range ch {
		if resp.Error != nil {
			t.Fatalf("unexpected error response: %+v", resp.Error)
		}
		if !resp.IsPartial && len(resp.Choices) > 0 && len(resp.Choices[0].Message.ToolCalls) > 0 {
			tc := resp.Choices[0].Message.ToolCalls[0]
			finalToolCall = &tc
		}
	}
	if finalToolCall == nil {
		t.Fatal("expected assembled non-partial tool call from Responses SSE stream")
	}
	if finalToolCall.ID != "call-resp-1" || finalToolCall.Function.Name != "lookup" ||
		string(finalToolCall.Function.Arguments) != `{"ticket":"TKT-9"}` {
		t.Fatalf("unexpected assembled tool call: %+v", finalToolCall)
	}
}
