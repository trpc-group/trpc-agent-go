// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package runner_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

type recordPreTailoringBudgetService struct {
	session.Service
	budgets chan int
}

func (s *recordPreTailoringBudgetService) EnqueueSummaryJob(ctx context.Context, _ *session.Session, _ string, _ bool) error {
	if view, ok := summaryview.FromContext(ctx); ok {
		s.budgets <- view.PreTailoringSummaryMaxCalls()
	}
	return nil
}

func TestRunnerCarriesPreTailoringSummaryBudgetOnlyWithOptIn(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"chat","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(gateway.Close)
	for _, tc := range []struct {
		enabled bool
		want    int
	}{{true, 3}, {false, 0}} {
		t.Run(fmt.Sprint(tc.enabled), func(t *testing.T) {
			ctx := context.Background()
			base := inmemory.NewSessionService()
			t.Cleanup(func() { require.NoError(t, base.Close()) })
			svc := &recordPreTailoringBudgetService{Service: base, budgets: make(chan int, 2)}
			key := session.Key{AppName: "test", UserID: "user", SessionID: "session"}
			old, err := base.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			for i, m := range []model.Message{
				model.NewUserMessage(strings.Repeat("word ", 1200)), model.NewAssistantMessage("old answer"),
			} {
				author := "agent"
				if i == 0 {
					author = "user"
				}
				e := event.New("old", author)
				e.FilterKey, e.Branch, e.RequestID = key.AppName, "agent", "old"
				e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion, Choices: []model.Choice{{Message: m}}}
				require.NoError(t, base.AppendEvent(ctx, old, e))
			}
			r := runner.NewRunner(key.AppName, llmagent.New("agent",
				llmagent.WithInstruction("instructions"), llmagent.WithAddSessionSummary(true),
				llmagent.WithAsyncSummaryFromPreTailoringHistory(tc.enabled), llmagent.WithPreTailoringSummaryMaxCalls(3),
				llmagent.WithModel(openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(gateway.URL),
					openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(400)))), runner.WithSessionService(svc))
			out, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("question"))
			require.NoError(t, err)
			for e := range out {
				if e.Response != nil {
					require.Nil(t, e.Response.Error)
				}
			}
			require.Len(t, svc.budgets, 1)
			require.Equal(t, tc.want, <-svc.budgets)
		})
	}
}
