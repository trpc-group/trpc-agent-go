// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
)

func TestRunnerAsyncPreTailoringHistoryIsRootOnly(t *testing.T) {
	const old, latest = "old private history", "current question"
	for _, name := range []string{"root", "agent tool"} {
		t.Run(name, func(t *testing.T) {
			isChild := name == "agent tool"
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			wire := make(chan []model.Message, 4)
			const answer = `{"id":"response","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Model    string
					Messages []model.Message
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if req.Model == "parent" {
					for _, msg := range req.Messages {
						if msg.Role == model.RoleTool {
							_, _ = io.WriteString(w, answer)
							return
						}
					}
					_, _ = io.WriteString(w, `{"id":"call","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"child-call","type":"function","function":{"name":"target","arguments":"{\"request\":\"current question\"}"}}]},"finish_reason":"tool_calls"}]}`)
					return
				}
				wire <- req.Messages
				_, _ = io.WriteString(w, answer)
			}))
			defer server.Close()

			svc := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			branch := "target"
			if isChild {
				branch = "parent"
			}
			for _, msg := range []model.Message{
				model.NewUserMessage(old + " " + strings.Repeat("history ", 1000)),
				model.NewAssistantMessage("old answer"),
			} {
				e := event.New("seed", string(msg.Role))
				e.FilterKey, e.Branch, e.RequestID = key.AppName, branch, "seed"
				e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion, Choices: []model.Choice{{Message: msg}}}
				require.NoError(t, svc.AppendEvent(ctx, sess, e))
			}

			before := make(chan []model.Message, 4)
			type views struct {
				parent        bool
				normal, async *summaryview.View
			}
			after := make(chan views, 4)
			cb := &model.Callbacks{
				BeforeModel: []model.BeforeModelCallbackStructured{func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
					before <- append([]model.Message(nil), args.Request.Messages...)
					return nil, nil
				}},
				AfterModel: []model.AfterModelCallbackStructured{func(ctx context.Context, _ *model.AfterModelArgs) (*model.AfterModelResult, error) {
					if inv, ok := agent.InvocationFromContext(ctx); ok {
						regular, _ := summaryview.Snapshot(inv)
						async, _ := summaryview.SnapshotForAsyncSummary(inv)
						after <- views{parent: inv.GetParentInvocation() != nil, normal: regular, async: async}
					}
					return nil, nil
				}},
			}
			target := llmagent.New("target", llmagent.WithInstruction("instructions"), llmagent.WithModelCallbacks(cb),
				llmagent.WithAddSessionSummary(true), llmagent.WithAsyncSummaryFromPreTailoringHistory(true),
				llmagent.WithModel(openai.New("target-model", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
					openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(180))))
			var entry agent.Agent = target
			if isChild {
				entry = llmagent.New("parent",
					llmagent.WithTools([]tool.Tool{agenttool.NewTool(target, agenttool.WithHistoryScope(agenttool.HistoryScopeParentBranch))}),
					llmagent.WithModel(openai.New("parent", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL))))
			}
			r := runner.NewRunner(key.AppName, entry, runner.WithSessionService(svc))
			events, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage(latest))
			require.NoError(t, err)
			for evt := range events {
				if evt.Response != nil {
					require.Nil(t, evt.Response.Error)
				}
			}
			require.Len(t, before, 1)
			initial, err := json.Marshal(<-before)
			require.NoError(t, err)
			require.Contains(t, string(initial), old, "the local request must include historical input before tailoring")
			require.Len(t, wire, 1)
			outbound := <-wire
			require.Len(t, outbound, 2)
			actual, err := json.Marshal(outbound)
			require.NoError(t, err)
			require.Contains(t, string(actual), latest)
			require.NotContains(t, string(actual), old, "the on-wire request must show actual removal")

			require.Len(t, after, 1)
			got := <-after
			require.Equal(t, isChild, got.parent)
			require.NotNil(t, got.normal)
			require.False(t, got.normal.Bound)
			require.Equal(t, summaryview.BindingReasonInvalidated, got.normal.BindingReason)
			require.NotNil(t, got.async)
			require.Equal(t, !isChild, summaryview.IsPreTailoring(summaryview.ContextWithView(ctx, got.async)))
			if isChild {
				require.False(t, got.async.Bound)
				require.Equal(t, summaryview.BindingReasonInvalidated, got.async.BindingReason)
			} else {
				require.True(t, got.async.Bound)
				require.Len(t, got.async.Items, 2)
				require.Contains(t, got.async.Items[0].Message.Content, old)
				require.Equal(t, "old answer", got.async.Items[1].Message.Content)
			}
		})
	}
}
