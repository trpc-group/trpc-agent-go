//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package scripted_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestTextEmitsAllPartialDeltasBeforeFinalFrame(t *testing.T) {
	m := scripted.New("stream-text", scripted.Text("he", "llo"))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages: []model.Message{model.NewUserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
	var resps []*model.Response
	for r := range ch {
		resps = append(resps, r)
	}
	if len(resps) != 3 {
		t.Fatalf("got %d frames, want 3 (2 partials + 1 final)", len(resps))
	}
	if !resps[0].IsPartial || resps[0].Choices[0].Delta.Content != "he" {
		t.Fatalf("frame 0 = %+v, want partial delta \"he\"", resps[0])
	}
	if !resps[1].IsPartial || resps[1].Choices[0].Delta.Content != "llo" {
		t.Fatalf("frame 1 = %+v, want partial delta \"llo\"", resps[1])
	}
	if resps[2].IsPartial || !resps[2].Done || resps[2].Choices[0].Message.Content != "hello" {
		t.Fatalf("frame 2 = %+v, want final non-partial \"hello\"", resps[2])
	}
}

func TestStreamToolCallAssemblesChunks(t *testing.T) {
	m := scripted.New("stream-tool", scripted.StreamToolCall("call-1", "lookup", `{"id":`, `"A-1"`, `}`))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages: []model.Message{model.NewUserMessage("lookup")},
	})
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
	var resps []*model.Response
	for r := range ch {
		resps = append(resps, r)
	}
	if len(resps) != 4 {
		t.Fatalf("got %d frames, want 4", len(resps))
	}
	final := resps[3]
	if final.IsPartial || final.Done || len(final.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("final frame = %+v", final)
	}
	tc := final.Choices[0].Message.ToolCalls[0]
	if tc.ID != "call-1" || tc.Function.Name != "lookup" || string(tc.Function.Arguments) != `{"id":"A-1"}` {
		t.Fatalf("assembled tool call = %+v", tc)
	}
}

func TestRespondPanicReturnsTerminalError(t *testing.T) {
	m := scripted.New("panic", scripted.Respond(func(context.Context, *model.Request) ([]scripted.Frame, error) {
		panic("bad fixture")
	}))
	ch, err := m.GenerateContent(t.Context(), &model.Request{})
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r == nil || !r.Done || r.IsPartial || r.Error == nil ||
		r.Error.Type != model.ErrorTypeFlowError || !strings.Contains(r.Error.Message, "bad fixture") {
		t.Fatalf("expected terminal handler error, got %+v", r)
	}
	if _, ok := <-ch; ok {
		t.Fatal("unexpected frame after terminal error")
	}
}

func TestCanceledRespondPanicClosesWithoutFrame(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := scripted.New("canceled", scripted.Respond(func(context.Context, *model.Request) ([]scripted.Frame, error) {
		cancel()
		panic("canceled fixture")
	}))
	ch, err := m.GenerateContent(ctx, &model.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := <-ch; ok {
		t.Fatalf("unexpected frame after cancellation: %+v", r)
	}
}

func TestRequestsIsolateCallbackAndReaderMutations(t *testing.T) {
	lookup := function.NewFunctionTool(
		func(context.Context, struct{}) (string, error) { return "ok", nil },
		function.WithName("lookup"), function.WithDescription("Look up a value."),
	)
	newRequest := func() *model.Request {
		index, limit := 1, 64
		return &model.Request{
			Messages: []model.Message{
				{
					ToolCalls: []model.ToolCall{{
						Index:       &index,
						ExtraFields: map[string]any{"meta": map[string]any{"tag": "original"}},
					}},
					ContentParts: []model.ContentPart{{Image: &model.Image{Data: []byte("image")}}},
				},
				{ProviderData: &model.ProviderData{Payload: []byte(`{"id":"original"}`)}},
			},
			GenerationConfig: model.GenerationConfig{MaxTokens: &limit, Stop: []string{"stop"}},
			StructuredOutput: &model.StructuredOutput{
				JSONSchema: &model.JSONSchemaConfig{Schema: map[string]any{"type": "string"}},
			},
			Headers:     map[string]string{"X-Test": "original"},
			ExtraFields: map[string]any{"tags": []any{"original"}},
			Tools:       map[string]tool.Tool{"lookup": lookup},
		}
	}
	mutate := func(req *model.Request) {
		call := req.Messages[0].ToolCalls[0]
		*call.Index = 2
		call.ExtraFields["meta"].(map[string]any)["tag"] = "changed"
		req.Messages[0].ContentParts[0].Image.Data[0] = 'X'
		req.Messages[1].ProviderData.Payload[0] = 'X'
		*req.MaxTokens = 1
		req.Stop[0] = "changed"
		req.StructuredOutput.JSONSchema.Schema["type"] = "number"
		req.Headers["X-Test"] = "changed"
		req.ExtraFields["tags"].([]any)[0] = "changed"
		delete(req.Tools, "lookup")
	}
	step := scripted.Reply("ok")
	step.Before = func(_ context.Context, req *model.Request) error {
		mutate(req)
		return nil
	}
	m := scripted.New("snapshot", step)
	ch, err := m.GenerateContent(t.Context(), newRequest())
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	got := m.Requests()[0]
	if got.Tools["lookup"] != lookup || !reflect.DeepEqual(got, newRequest()) {
		t.Fatalf("callback changed the captured request: %+v", got)
	}
	mutate(got)
	if again := m.Requests()[0]; !reflect.DeepEqual(again, newRequest()) {
		t.Fatalf("reader changed the captured request: %+v", again)
	}
}
