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
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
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
