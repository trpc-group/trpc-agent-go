// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package openai

import (
	"context"
	"strings"
	"testing"

	sdk "github.com/openai/openai-go"
	openaiopt "github.com/openai/openai-go/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestPreTailoringSummaryRefusesLateRequestMutationOrUnapprovedInput(t *testing.T) {
	opts := []struct {
		name     string
		extra    Option
		approved bool
	}{
		{"no mutation", nil, true},
		{"late chat callback", WithChatRequestCallback(func(context.Context, *sdk.ChatCompletionNewParams) {}), true},
		{"late SDK option", WithOpenAIOptions(openaiopt.WithHeader("X-Example", "fixture")), true},
		{"messages override", WithExtraFields(map[string]any{"messages": []any{}}), true},
		{"input changed by wrapper", nil, false},
	}
	for i, tc := range opts {
		t.Run(tc.name, func(t *testing.T) {
			options := []Option{WithAPIKey("mock"), WithEnableTokenTailoring(true), WithMaxInputTokens(60)}
			if tc.extra != nil {
				options = append(options, tc.extra)
			}
			m := New("gpt-4o-mini", options...)
			request := &model.Request{Messages: []model.Message{
				model.NewSystemMessage("instruction"),
				model.NewUserMessage(strings.Repeat("old question ", 200)),
				model.NewAssistantMessage("old answer"),
				model.NewUserMessage("new question"),
			}}
			ctx, obs := modelrequest.ObserveTokenTailoring(context.Background(), nil)
			ctx = modelrequest.WithPreTailoringSummary(ctx, func(*model.Request) bool { return tc.approved })
			_, _, err := m.prepareChatRequest(ctx, request)
			require.NoError(t, err)
			records := obs.Snapshot()
			require.Len(t, records, 1)
			require.Equal(t, 2, records[0].AfterMessages)
			require.Equal(t, i == 0, records[0].PureBudgetCrop)
		})
	}
}
