//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type chatInterruptedScriptedModel struct {
	mu       sync.Mutex
	requests []*model.Request
	steps    []func(*model.Request) *model.Response
}

func (m *chatInterruptedScriptedModel) Info() model.Info {
	return model.Info{Name: "chat-scripted"}
}

func (m *chatInterruptedScriptedModel) SupportsInterruptedToolResults() bool {
	return true
}

func (m *chatInterruptedScriptedModel) GenerateContent(
	_ context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.mu.Lock()
	cloned := &model.Request{Messages: append([]model.Message(nil), req.Messages...)}
	idx := len(m.requests)
	m.requests = append(m.requests, cloned)
	var rsp *model.Response
	if idx < len(m.steps) {
		rsp = m.steps[idx](cloned)
	} else {
		rsp = &model.Response{
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("fallback")}},
		}
	}
	m.mu.Unlock()

	ch := make(chan *model.Response, 1)
	ch <- rsp
	close(ch)
	return ch, nil
}

func (m *chatInterruptedScriptedModel) recordedRequests() []*model.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*model.Request, len(m.requests))
	copy(out, m.requests)
	return out
}

func TestCancelToolCalls_ChatCompletionsRequestOnlyWithoutMutatingSession(t *testing.T) {
	type slowArgs struct {
		OrderID string `json:"order_id"`
	}
	type orderResult struct {
		OrderID string `json:"order_id"`
		Paid    bool   `json:"paid"`
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	exited := make(chan struct{})

	slowTool := function.NewFunctionTool(
		func(_ context.Context, args slowArgs) (orderResult, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			close(exited)
			return orderResult{OrderID: args.OrderID, Paid: true}, nil
		},
		function.WithName("pay_order"),
		function.WithDescription("Pay an order"),
	)

	mdl := &chatInterruptedScriptedModel{
		steps: []func(*model.Request) *model.Response{
			func(*model.Request) *model.Response {
				return &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{{
								ID:   "call-slow-1",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      "pay_order",
									Arguments: []byte(`{"order_id":"ORD-100"}`),
								},
							}},
						},
					}},
				}
			},
			func(*model.Request) *model.Response {
				return &model.Response{
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage("previous call was interrupted")}},
				}
			},
		},
	}

	svc := sessioninmemory.NewSessionService()
	defer svc.Close()

	ag := llmagent.New(
		"order-agent",
		llmagent.WithModel(mdl),
		llmagent.WithTools([]tool.Tool{slowTool}),
	)
	r := NewRunner("app", ag, WithSessionService(svc))
	defer r.Close()
	mr := r.(ManagedRunner)

	ch1, err := r.Run(
		context.Background(),
		"user-1",
		"sess-1",
		model.NewUserMessage("pay ORD-100"),
		agent.WithRequestID("req-1"),
	)
	require.NoError(t, err)

	toolCallSeen := make(chan struct{}, 1)
	go func() {
		<-entered
		<-toolCallSeen
		require.True(t, mr.Cancel("req-1"))
	}()

	for evt := range ch1 {
		if evt != nil && evt.IsToolCallResponse() {
			select {
			case toolCallSeen <- struct{}{}:
			default:
			}
		}
	}

	// Verify Session.Events contains ZERO forged tool.response events and Session.State is clean.
	sess, err := svc.GetSession(context.Background(), session.Key{
		AppName: "app", UserID: "user-1", SessionID: "sess-1",
	})
	require.NoError(t, err)
	sess.EventMu.RLock()
	for i := range sess.Events {
		require.False(t, sess.Events[i].IsToolResultResponse(), "must not forge tool.response into Session.Events")
	}
	sess.EventMu.RUnlock()
	require.Empty(t, sess.SnapshotState())

	// Immediately run Turn 2 while Turn 1's slow tool is still blocked.
	ch2, err := r.Run(
		context.Background(),
		"user-1",
		"sess-1",
		model.NewUserMessage("what happened?"),
		agent.WithRequestID("req-2"),
	)
	require.NoError(t, err)
	for range ch2 {
	}

	// Verify Turn 2 LLM request had native assistant(tool_calls) -> role=tool pairing
	// with zero [orphan_tool_call] downgrade.
	reqs := mdl.recordedRequests()
	require.Len(t, reqs, 2)
	var foundToolMsg bool
	for _, msg := range reqs[1].Messages {
		require.NotContains(t, msg.Content, "[orphan_tool_call]")
		if msg.Role == model.RoleTool && msg.ToolID == "call-slow-1" {
			foundToolMsg = true
			require.Contains(t, strings.ToLower(msg.Content), "interrupted")
			require.Contains(t, strings.ToLower(msg.Content), "unknown")
		}
	}
	require.True(t, foundToolMsg, "expected request-only role=tool message in Turn 2 request")

	// Release the slow tool and confirm late cancelled return is not persisted.
	close(release)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("slow tool did not exit")
	}
	time.Sleep(30 * time.Millisecond)

	sess, err = svc.GetSession(context.Background(), session.Key{
		AppName: "app", UserID: "user-1", SessionID: "sess-1",
	})
	require.NoError(t, err)
	sess.EventMu.RLock()
	for _, evt := range sess.Events {
		require.False(t, evt.IsToolResultResponse(), "late cancelled tool result must not be persisted")
	}
	sess.EventMu.RUnlock()
}

func TestCancelToolCalls_PerCallPreservesTypedRealResultWithoutForgingCancelled(t *testing.T) {
	type toolArgs struct{}
	type typedOrderResult struct {
		OrderID string `json:"order_id"`
		Step    string `json:"step"`
	}

	fastDone := make(chan struct{}, 1)
	slowEntered := make(chan struct{}, 1)
	slowRelease := make(chan struct{})
	slowExited := make(chan struct{})

	fastTool := function.NewFunctionTool(
		func(_ context.Context, _ toolArgs) (typedOrderResult, error) {
			return typedOrderResult{OrderID: "ORD-7", Step: "validated"}, nil
		},
		function.WithName("validate_order"),
		function.WithDescription("Validate order quickly"),
	)
	slowTool := function.NewFunctionTool(
		func(_ context.Context, _ toolArgs) (typedOrderResult, error) {
			select {
			case slowEntered <- struct{}{}:
			default:
			}
			<-slowRelease
			close(slowExited)
			return typedOrderResult{OrderID: "ORD-7", Step: "charged"}, nil
		},
		function.WithName("charge_order"),
		function.WithDescription("Charge order slowly"),
	)

	mdl := &chatInterruptedScriptedModel{
		steps: []func(*model.Request) *model.Response{
			func(*model.Request) *model.Response {
				return &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{
								{
									ID:   "call-fast",
									Type: "function",
									Function: model.FunctionDefinitionParam{
										Name:      "validate_order",
										Arguments: []byte(`{}`),
									},
								},
								{
									ID:   "call-slow",
									Type: "function",
									Function: model.FunctionDefinitionParam{
										Name:      "charge_order",
										Arguments: []byte(`{}`),
									},
								},
							},
						},
					}},
				}
			},
			func(*model.Request) *model.Response {
				return &model.Response{
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage("validated ok, charge interrupted")}},
				}
			},
		},
	}

	svc := sessioninmemory.NewSessionService()
	defer svc.Close()

	ag := llmagent.New(
		"order-agent",
		llmagent.WithModel(mdl),
		llmagent.WithTools([]tool.Tool{fastTool, slowTool}),
	)
	r := NewRunner("app", ag, WithSessionService(svc))
	defer r.Close()
	mr := r.(ManagedRunner)

	ch1, err := r.Run(
		context.Background(),
		"user-pc",
		"sess-pc",
		model.NewUserMessage("validate then charge ORD-7"),
		agent.WithRequestID("pc-1"),
		agent.WithToolResultEventPerCallEnabled(true),
	)
	require.NoError(t, err)

	go func() {
		<-fastDone
		<-slowEntered
		require.True(t, mr.Cancel("pc-1"))
	}()

	for evt := range ch1 {
		if evt != nil && evt.IsToolResultResponse() {
			for _, id := range evt.GetToolResultIDs() {
				if id == "call-fast" {
					select {
					case fastDone <- struct{}{}:
					default:
					}
				}
			}
		}
	}
	defer func() {
		close(slowRelease)
		<-slowExited
	}()

	// Every persisted tool.response in Session.Events must strictly unmarshal into typedOrderResult.
	sess, err := svc.GetSession(context.Background(), session.Key{
		AppName: "app", UserID: "user-pc", SessionID: "sess-pc",
	})
	require.NoError(t, err)
	var toolRespCount int
	sess.EventMu.RLock()
	for i := range sess.Events {
		evt := &sess.Events[i]
		if evt.IsToolResultResponse() {
			toolRespCount++
			for _, c := range evt.Choices {
				require.Equal(t, "call-fast", c.Message.ToolID)
				var decoded typedOrderResult
				dec := json.NewDecoder(strings.NewReader(c.Message.Content))
				dec.DisallowUnknownFields()
				require.NoError(t, dec.Decode(&decoded))
				require.Equal(t, typedOrderResult{OrderID: "ORD-7", Step: "validated"}, decoded)
			}
		}
	}
	sess.EventMu.RUnlock()
	require.Equal(t, 1, toolRespCount)

	// Turn 2 must see BOTH call-fast (real typed result) and call-slow (request-only interrupted message).
	ch2, err := r.Run(
		context.Background(),
		"user-pc",
		"sess-pc",
		model.NewUserMessage("status?"),
		agent.WithRequestID("pc-2"),
	)
	require.NoError(t, err)
	for range ch2 {
	}

	reqs := mdl.recordedRequests()
	require.Len(t, reqs, 2)
	var sawFast, sawSlow bool
	for _, msg := range reqs[1].Messages {
		require.NotContains(t, msg.Content, "[orphan_tool_call]")
		if msg.Role == model.RoleTool && msg.ToolID == "call-fast" {
			sawFast = true
			require.JSONEq(t, `{"order_id":"ORD-7","step":"validated"}`, msg.Content)
		}
		if msg.Role == model.RoleTool && msg.ToolID == "call-slow" {
			sawSlow = true
			require.Contains(t, strings.ToLower(msg.Content), "interrupted")
		}
	}
	require.True(t, sawFast)
	require.True(t, sawSlow)
}
