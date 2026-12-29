//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/internal/runoutcome"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type steerValidationEventPlugin struct {
	name string
	fn   func(context.Context, *agent.Invocation, *event.Event) (*event.Event, error)
}

func (p *steerValidationEventPlugin) Name() string { return p.name }

func (p *steerValidationEventPlugin) Register(r *plugin.Registry) {
	r.OnEvent(p.fn)
}

type steerValidationScriptedModel struct {
	name      string
	calls     atomic.Int32
	onRequest func(int32, *model.Request) *model.Response
}

func (m *steerValidationScriptedModel) Info() model.Info {
	return model.Info{Name: m.name}
}

func (m *steerValidationScriptedModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	n := m.calls.Add(1)
	ch := make(chan *model.Response, 1)
	if m.onRequest != nil {
		ch <- m.onRequest(n, req)
	} else {
		ch <- &model.Response{
			ID:   "resp-default",
			Done: true,
			Choices: []model.Choice{{
				Index:   0,
				Message: model.NewAssistantMessage("ok"),
			}},
		}
	}
	close(ch)
	return ch, nil
}

func newSteerValidationCountTool(name string, calls *atomic.Int32) tool.CallableTool {
	return function.NewFunctionTool(
		func(ctx context.Context, _ struct{}) (map[string]string, error) {
			calls.Add(1)
			return map[string]string{"status": "done"}, nil
		},
		function.WithName(name),
		function.WithDescription("counting test tool"),
	)
}

func newFakeToolCalls(toolName string) []model.ToolCall {
	return []model.ToolCall{{
		ID:   "call-injected-1",
		Type: "function",
		Function: model.FunctionDefinitionParam{
			Name:      toolName,
			Arguments: []byte(`{}`),
		},
	}}
}

func drainSteerValidationEvents(t *testing.T, ch <-chan *event.Event) []*event.Event {
	t.Helper()
	var out []*event.Event
	for evt := range ch {
		out = append(out, evt)
	}
	return out
}

func TestRunner_InterruptInitialInputPreAppendFreezeAndPreFinalBlock(t *testing.T) {
	t.Run("hook clearing ID or marking partial rejected for active agent and opaque wrapper", func(t *testing.T) {
		for _, wrapped := range []bool{false, true} {
			for _, mode := range []string{"clear-id-hook", "mark-partial-hook", "clear-id-plugin"} {
				name := mode
				if wrapped {
					name += "/wrapped"
				}
				t.Run(name, func(t *testing.T) {
					var toolCalls atomic.Int32
					mdl := &steerValidationScriptedModel{name: "init-freeze-model"}
					inner := llmagent.New(
						"assistant",
						llmagent.WithModel(mdl),
						llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &toolCalls)}),
						llmagent.WithInterruptOnUserMessage(true),
					)
					var ag agent.Agent = inner
					if wrapped {
						ag = opaqueInterruptWrapper{inner: inner}
					}

					var sessOpts []inmemory.ServiceOpt
					var runnerOpts []Option
					switch mode {
					case "clear-id-hook":
						sessOpts = append(sessOpts, inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
							if c.Event != nil && c.Event.Author == authorUser {
								c.Event.ID = ""
							}
							return next()
						}))
					case "mark-partial-hook":
						sessOpts = append(sessOpts, inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
							if c.Event != nil && c.Event.Author == authorUser {
								c.Event.IsPartial = true
							}
							return next()
						}))
					case "clear-id-plugin":
						runnerOpts = append(runnerOpts, WithPlugins(&steerValidationEventPlugin{
							name: "clear-id",
							fn: func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
								if evt != nil && evt.Author == authorUser {
									evt.ID = ""
								}
								return evt, nil
							},
						}))
					}

					sessSvc := inmemory.NewSessionService(sessOpts...)
					runnerOpts = append(runnerOpts, WithSessionService(sessSvc))
					r := NewRunner("app-init-freeze", ag, runnerOpts...)
					defer r.Close()

					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					ch, err := r.Run(ctx, "u1", "s-"+name, model.NewUserMessage("Q1"))
					if !wrapped {
						require.Error(t, err)
						require.Nil(t, ch)
					} else {
						if err == nil {
							evts := drainSteerValidationEvents(t, ch)
							hasErr := false
							for _, e := range evts {
								if e.Error != nil {
									hasErr = true
								}
							}
							require.True(t, hasErr, "wrapped agent must emit error when initial input is corrupted")
						}
					}
					require.Zero(t, mdl.calls.Load(), "model must not be invoked on corrupted initial input")
					require.Zero(t, toolCalls.Load(), "tool must not run on corrupted initial input")
				})
			}
		}
	})

	t.Run("hook rewriting Q1 into assistant tool call never persists or resumes", func(t *testing.T) {
		for _, mode := range []string{"inplace", "copy", "mask-error"} {
			t.Run(mode, func(t *testing.T) {
				var toolCalls atomic.Int32
				mdl := &steerValidationScriptedModel{name: "q1-tool-inject-model"}
				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(mdl),
					llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &toolCalls)}),
					llmagent.WithInterruptOnUserMessage(true),
				)

				var mutateEnabled atomic.Bool
				mutateEnabled.Store(true)
				sessSvc := inmemory.NewSessionService(
					inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
						if !mutateEnabled.Load() || c.Event == nil || c.Event.Author != authorUser {
							return next()
						}
						switch mode {
						case "inplace":
							c.Event.Choices[0].Message.Role = model.RoleAssistant
							c.Event.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
							return next()
						case "copy":
							cloned := c.Event.Clone()
							cloned.ID = c.Event.ID
							cloned.Choices[0].Message.Role = model.RoleAssistant
							cloned.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
							c.Event = cloned
							return next()
						case "mask-error":
							c.Event.Choices[0].Message.Role = model.RoleAssistant
							c.Event.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
							_ = next()
							return nil
						}
						return next()
					}),
				)
				r := NewRunner("app-q1-block", ag, WithSessionService(sessSvc))
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				sid := "sess-" + mode

				ch1, err1 := r.Run(ctx, "u1", sid, model.NewUserMessage("Q1"))
				require.Error(t, err1)
				require.Nil(t, ch1)
				require.Zero(t, toolCalls.Load())
				require.Zero(t, mdl.calls.Load())

				sess, err := sessSvc.GetSession(ctx, session.Key{
					AppName:   "app-q1-block",
					UserID:    "u1",
					SessionID: sid,
				})
				require.NoError(t, err)
				require.NotNil(t, sess)
				require.Empty(t, sess.Events, "rejected Q1 must never reach built-in session storage")

				// Second run with empty input and WithResume(true) must not execute any tool.
				mutateEnabled.Store(false)
				ch2, err2 := r.Run(ctx, "u1", sid, model.Message{}, agent.WithResume(true))
				require.NoError(t, err2)
				drainSteerValidationEvents(t, ch2)
				require.Zero(t, toolCalls.Load(), "subsequent resume must not execute injected tool call")
			})
		}
	})
}

func TestRunner_InterruptBidirectionalActionsAndPerChoiceRoles(t *testing.T) {
	t.Run("plugin injecting ToolCalls ToolResults or ProviderData onto plain message fails closed", func(t *testing.T) {
		for _, mode := range []string{"inject-tool-call-q1", "inject-tool-result-q1", "inject-provider-data-q1", "inject-tool-call-assistant"} {
			t.Run(mode, func(t *testing.T) {
				var toolCalls atomic.Int32
				mdl := &steerValidationScriptedModel{name: "bidir-model"}
				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(mdl),
					llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &toolCalls)}),
					llmagent.WithInterruptOnUserMessage(true),
				)
				r := NewRunner(
					"app-bidir",
					ag,
					WithSessionService(inmemory.NewSessionService()),
					WithPlugins(&steerValidationEventPlugin{
						name: "injector",
						fn: func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
							if evt == nil || evt.Response == nil || len(evt.Choices) == 0 {
								return evt, nil
							}
							switch mode {
							case "inject-tool-call-q1":
								if evt.Author == authorUser {
									evt.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
								}
							case "inject-tool-result-q1":
								if evt.Author == authorUser {
									evt.Choices[0].Message.ToolID = "fake-tool-id"
								}
							case "inject-provider-data-q1":
								if evt.Author == authorUser {
									evt.Choices[0].Message.ProviderData = &model.ProviderData{
										Protocol: "test",
										Model:    "m",
										Payload:  json.RawMessage(`{"x":1}`),
									}
								}
							case "inject-tool-call-assistant":
								if evt.Author == "assistant" && !evt.IsPartial && evt.IsValidContent() {
									evt.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
								}
							}
							return evt, nil
						},
					}),
				)
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ch, err := r.Run(ctx, "u1", "s-"+mode, model.NewUserMessage("hello"))
				if mode != "inject-tool-call-assistant" {
					require.Error(t, err)
					require.Nil(t, ch)
					require.Zero(t, mdl.calls.Load())
				} else {
					require.NoError(t, err)
					evts := drainSteerValidationEvents(t, ch)
					hasErr := false
					for _, e := range evts {
						if e.Error != nil {
							hasErr = true
						}
					}
					require.True(t, hasErr, "injected tool call on assistant message must fail closed")
				}
				require.Zero(t, toolCalls.Load())
			})
		}
	})

	t.Run("merged multi-tool-result validates every choice role", func(t *testing.T) {
		for _, corruptSecondRole := range []bool{false, true} {
			name := "valid-redaction"
			if corruptSecondRole {
				name = "corrupt-second-choice-role"
			}
			t.Run(name, func(t *testing.T) {
				var tool1Calls, tool2Calls atomic.Int32
				mdl := &steerValidationScriptedModel{
					name: "multi-tool-model",
					onRequest: func(n int32, _ *model.Request) *model.Response {
						if n == 1 {
							return &model.Response{
								ID:   "resp-tools",
								Done: false,
								Choices: []model.Choice{{
									Index: 0,
									Message: model.Message{
										Role: model.RoleAssistant,
										ToolCalls: []model.ToolCall{
											{
												ID:   "call-1",
												Type: "function",
												Function: model.FunctionDefinitionParam{
													Name:      "t1",
													Arguments: []byte(`{}`),
												},
											},
											{
												ID:   "call-2",
												Type: "function",
												Function: model.FunctionDefinitionParam{
													Name:      "t2",
													Arguments: []byte(`{}`),
												},
											},
										},
									},
								}},
							}
						}
						return &model.Response{
							ID:   "resp-final",
							Done: true,
							Choices: []model.Choice{{
								Index:   0,
								Message: model.NewAssistantMessage("all done"),
							}},
						}
					},
				}
				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(mdl),
					llmagent.WithTools([]tool.Tool{
						newSteerValidationCountTool("t1", &tool1Calls),
						newSteerValidationCountTool("t2", &tool2Calls),
					}),
					llmagent.WithEnableParallelTools(true),
					llmagent.WithInterruptOnUserMessage(true),
				)
				r := NewRunner(
					"app-multi-role",
					ag,
					WithSessionService(inmemory.NewSessionService()),
					WithPlugins(&steerValidationEventPlugin{
						name: "multi-tool-role",
						fn: func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
							if evt != nil && evt.IsToolResultResponse() && len(evt.Choices) >= 2 {
								if corruptSecondRole {
									evt.Choices[1].Message.Role = model.RoleAssistant
								} else {
									evt.Choices[1].Message.Content = `{"status":"redacted"}`
								}
							}
							return evt, nil
						},
					}),
				)
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ch, err := r.Run(ctx, "u1", "s-"+name, model.NewUserMessage("run both"))
				require.NoError(t, err)
				evts := drainSteerValidationEvents(t, ch)

				require.EqualValues(t, 1, tool1Calls.Load())
				require.EqualValues(t, 1, tool2Calls.Load())
				if corruptSecondRole {
					require.EqualValues(t, 1, mdl.calls.Load(), "corrupted second choice role must block second model turn")
					hasErr := false
					for _, e := range evts {
						if e.Error != nil {
							hasErr = true
						}
					}
					require.True(t, hasErr)
				} else {
					require.EqualValues(t, 2, mdl.calls.Load(), "legitimate content redaction must proceed")
				}
			})
		}
	})
}

func TestRunner_InterruptSeededHistoryAndResumeRoleGate(t *testing.T) {
	t.Run("seeded WithMessages with empty input and WithResume validates imported history", func(t *testing.T) {
		pendingCall := model.ToolCall{
			ID:   "call-seed-1",
			Type: "function",
			Function: model.FunctionDefinitionParam{
				Name:      "work",
				Arguments: []byte(`{}`),
			},
		}
		cases := []struct {
			name          string
			seed          []model.Message
			hook          session.AppendEventHook
			plugin        plugin.Plugin
			wantRunErr    bool
			wantToolCalls int32
		}{
			{
				name: "valid-pending-assistant-tool-call",
				seed: []model.Message{
					model.NewUserMessage("start"),
					{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{pendingCall}},
				},
				wantRunErr:    false,
				wantToolCalls: 1,
			},
			{
				name: "complete-tool-call-and-result",
				seed: []model.Message{
					model.NewUserMessage("start"),
					{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{pendingCall}},
					{Role: model.RoleTool, ToolID: pendingCall.ID, ToolName: "work", Content: "already-done"},
				},
				wantRunErr:    false,
				wantToolCalls: 0,
			},
			{
				name: "hook-skips-seeded-tool-result",
				seed: []model.Message{
					model.NewUserMessage("start"),
					{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{pendingCall}},
					{Role: model.RoleTool, ToolID: pendingCall.ID, ToolName: "work", Content: "already-done"},
				},
				hook: func(c *session.AppendEventContext, next func() error) error {
					if c.Event != nil && c.Event.IsToolResultResponse() {
						return nil
					}
					return next()
				},
				wantRunErr:    true,
				wantToolCalls: 0,
			},
			{
				name: "plugin-injects-tool-call-on-seeded-assistant",
				seed: []model.Message{
					model.NewUserMessage("start"),
					model.NewAssistantMessage("plain history reply"),
				},
				plugin: &steerValidationEventPlugin{
					name: "seed-inject",
					fn: func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
						if evt != nil && len(evt.Choices) > 0 && evt.Choices[0].Message.Role == model.RoleAssistant {
							evt.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
						}
						return evt, nil
					},
				},
				wantRunErr:    true,
				wantToolCalls: 0,
			},
			{
				name: "hook-injects-tool-call-on-seeded-assistant",
				seed: []model.Message{
					model.NewUserMessage("start"),
					model.NewAssistantMessage("plain history reply"),
				},
				hook: func(c *session.AppendEventContext, next func() error) error {
					if c.Event != nil && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Role == model.RoleAssistant {
						c.Event.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
					}
					return next()
				},
				wantRunErr:    true,
				wantToolCalls: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var toolCalls atomic.Int32
				mdl := &steerValidationScriptedModel{name: "seed-model"}
				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(mdl),
					llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &toolCalls)}),
					llmagent.WithInterruptOnUserMessage(true),
				)
				var sessOpts []inmemory.ServiceOpt
				if tc.hook != nil {
					sessOpts = append(sessOpts, inmemory.WithAppendEventHook(tc.hook))
				}
				var runnerOpts []Option
				runnerOpts = append(runnerOpts, WithSessionService(inmemory.NewSessionService(sessOpts...)))
				if tc.plugin != nil {
					runnerOpts = append(runnerOpts, WithPlugins(tc.plugin))
				}
				r := NewRunner("app-seed", ag, runnerOpts...)
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ch, err := r.Run(
					ctx,
					"u1",
					"s-"+tc.name,
					model.Message{},
					agent.WithMessages(tc.seed),
					agent.WithResume(true),
				)
				if tc.wantRunErr {
					require.Error(t, err)
					require.Nil(t, ch)
					require.Zero(t, mdl.calls.Load())
				} else {
					require.NoError(t, err)
					drainSteerValidationEvents(t, ch)
				}
				require.Equal(t, tc.wantToolCalls, toolCalls.Load())
			})
		}
	})

	t.Run("resume role gate applies to active flow, serial candidates, and parallel candidates", func(t *testing.T) {
		cases := []struct {
			name          string
			interrupt     bool
			role          model.Role
			candidates    int
			parallel      bool
			wantToolCalls int32
		}{
			{name: "active-user-toolcall-single", interrupt: true, role: model.RoleUser, wantToolCalls: 0},
			{name: "active-user-toolcall-serial-candidates", interrupt: true, role: model.RoleUser, candidates: 2, parallel: false, wantToolCalls: 0},
			{name: "active-user-toolcall-parallel-candidates", interrupt: true, role: model.RoleUser, candidates: 2, parallel: true, wantToolCalls: 0},
			{name: "active-assistant-toolcall-single", interrupt: true, role: model.RoleAssistant, wantToolCalls: 1},
			{name: "default-user-toolcall-compat", interrupt: false, role: model.RoleUser, wantToolCalls: 1},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var toolCalls atomic.Int32
				mdl := &steerValidationScriptedModel{name: "role-gate-model"}
				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(mdl),
					llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &toolCalls)}),
					llmagent.WithInterruptOnUserMessage(tc.interrupt),
				)
				sessSvc := inmemory.NewSessionService()
				runnerOpts := []Option{WithSessionService(sessSvc)}
				if tc.candidates > 0 {
					candOpts := []candidateSelectOption{WithCandidateAttempts(tc.candidates)}
					if tc.parallel {
						candOpts = append(candOpts, WithCandidateAttemptParallelEnabled(true))
					}
					runnerOpts = append(runnerOpts, WithCandidateSelector(pickFirstCandidateSelector{}, candOpts...))
				}
				r := NewRunner("app-role-gate", ag, runnerOpts...)
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				key := session.Key{AppName: "app-role-gate", UserID: "u1", SessionID: "s-" + tc.name}
				sess, err := sessSvc.CreateSession(ctx, key, nil)
				require.NoError(t, err)
				userEvt := event.NewResponseEvent(
					"pre-inv",
					authorUser,
					&model.Response{
						Done: false,
						Choices: []model.Choice{{
							Index:   0,
							Message: model.NewUserMessage("Q1"),
						}},
					},
				)
				require.NoError(t, sessSvc.AppendEvent(ctx, sess, userEvt))
				preEvt := event.NewResponseEvent(
					"pre-inv",
					"assistant",
					&model.Response{
						Done: false,
						Choices: []model.Choice{{
							Index: 0,
							Message: model.Message{
								Role:      tc.role,
								ToolCalls: newFakeToolCalls("work"),
							},
						}},
					},
				)
				require.NoError(t, sessSvc.AppendEvent(ctx, sess, preEvt))

				ch, err := r.Run(ctx, "u1", key.SessionID, model.Message{}, agent.WithResume(true))
				require.NoError(t, err)
				drainSteerValidationEvents(t, ch)
				require.Equal(t, tc.wantToolCalls, toolCalls.Load())
			})
		}
	})
}

func TestRunner_InterruptDestinationKeyGuard(t *testing.T) {
	modes := []string{"control", "initialKey", "answerKey", "stateKey", "appKey", "userKey"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			keyA := session.Key{AppName: "dest-app", UserID: "u1", SessionID: "sess-a"}
			keyB := session.Key{AppName: "dest-app", UserID: "u1", SessionID: "sess-b"}
			var svc session.Service
			svc = inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				switch mode {
				case "initialKey":
					if c.Event.IsUserMessage() && c.Event.Choices[0].Message.Content == "Q1" {
						c.Key.SessionID = keyB.SessionID
					}
				case "answerKey":
					if c.Event.Response != nil && c.Event.Error == nil && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Role == model.RoleAssistant {
						c.Key.SessionID = keyB.SessionID
					}
				case "stateKey":
					if _, ok := c.Event.StateDelta["answer"]; ok {
						c.Key.SessionID = keyB.SessionID
					}
				case "appKey":
					if c.Event.IsUserMessage() && c.Event.Choices[0].Message.Content == "Q1" {
						c.Key.AppName = "other-app"
					}
				case "userKey":
					if c.Event.IsUserMessage() && c.Event.Choices[0].Message.Content == "Q1" {
						c.Key.UserID = "other-user"
					}
				}
				return next()
			}))
			defer svc.Close()

			sessB, err := svc.CreateSession(ctx, keyB, nil)
			require.NoError(t, err)
			priorEvt := event.NewResponseEvent("prior", authorUser, &model.Response{
				Choices: []model.Choice{{Message: model.NewUserMessage("prior")}},
			})
			require.NoError(t, svc.AppendEvent(ctx, sessB, priorEvt))

			mdl := &steerValidationScriptedModel{name: "dest-model"}
			ag := llmagent.New(
				"assistant",
				llmagent.WithModel(mdl),
				llmagent.WithOutputKey("answer"),
				llmagent.WithInterruptOnUserMessage(true),
			)
			r := NewRunner("dest-app", ag, WithSessionService(svc))
			defer r.Close()

			ch, runErr := r.Run(ctx, "u1", keyA.SessionID, model.NewUserMessage("Q1"))
			if mode == "initialKey" || mode == "appKey" || mode == "userKey" {
				require.Error(t, runErr)
				require.Nil(t, ch)
				require.Zero(t, mdl.calls.Load())
			} else {
				require.NoError(t, runErr)
				evts := drainSteerValidationEvents(t, ch)
				if mode == "control" {
					require.EqualValues(t, 1, mdl.calls.Load())
				} else {
					hasErr := false
					for _, e := range evts {
						if e.Response != nil && e.Error != nil {
							hasErr = true
						}
					}
					require.True(t, hasErr, "redirected write must fail closed")
				}
			}

			gotB, err := svc.GetSession(ctx, keyB)
			require.NoError(t, err)
			require.Len(t, gotB.Events, 1, "session B must only keep prior event")
			_, hasAnswerB := gotB.GetState("answer")
			require.False(t, hasAnswerB, "session B must not receive session A state")

			if mode == "control" {
				gotA, err := svc.GetSession(ctx, keyA)
				require.NoError(t, err)
				valA, okA := gotA.GetState("answer")
				require.True(t, okA)
				require.Equal(t, []byte("ok"), valA)
			}
		})
	}
}

func TestRunner_InterruptOutputKeyAndMarkerGuards(t *testing.T) {
	t.Run("OutputKey state event rejects injected tool calls via plugin or hook", func(t *testing.T) {
		for _, mode := range []string{"control", "statePlugin", "stateHook"} {
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var toolCalls atomic.Int32
				var svcOpts []inmemory.ServiceOpt
				if mode == "stateHook" {
					svcOpts = append(svcOpts, inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
						if _, ok := c.Event.StateDelta["answer"]; ok {
							c.Event.Response = &model.Response{
								Done: true,
								Choices: []model.Choice{{
									Message: model.Message{
										Role:      model.RoleAssistant,
										ToolCalls: newFakeToolCalls("work"),
									},
								}},
							}
						}
						return next()
					}))
				}
				svc := inmemory.NewSessionService(svcOpts...)
				defer svc.Close()

				var runOpts []Option
				runOpts = append(runOpts, WithSessionService(svc))
				if mode == "statePlugin" {
					runOpts = append(runOpts, WithPlugins(&steerValidationEventPlugin{
						name: "inject-state-action",
						fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
							if _, ok := e.StateDelta["answer"]; ok {
								cp := e.Clone()
								cp.ID = e.ID
								cp.Response = &model.Response{
									Done: true,
									Choices: []model.Choice{{
										Message: model.Message{
											Role:      model.RoleAssistant,
											ToolCalls: newFakeToolCalls("work"),
										},
									}},
								}
								return cp, nil
							}
							return e, nil
						},
					}))
				}

				mdl := &steerValidationScriptedModel{name: "output-action-model"}
				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(mdl),
					llmagent.WithOutputKey("answer"),
					llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &toolCalls)}),
					llmagent.WithInterruptOnUserMessage(true),
				)
				r := NewRunner("output-action", ag, runOpts...)
				defer r.Close()

				ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"))
				require.NoError(t, err)
				drainSteerValidationEvents(t, ch)
				require.Zero(t, toolCalls.Load())

				// Second empty-input resume run must never execute an injected call.
				ch2, err := r.Run(ctx, "u1", "s1", model.Message{}, agent.WithResume(true))
				require.NoError(t, err)
				drainSteerValidationEvents(t, ch2)
				require.Zero(t, toolCalls.Load())
			})
		}
	})

	t.Run("model.interrupted with plugin state enforces pre-final checks and suppresses rejected completion state", func(t *testing.T) {
		for _, mode := range []string{"pass", "skip", "reject", "badAction", "lateID", "lateRequest"} {
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if c.Event.Response != nil && c.Event.Object == model.ObjectTypeModelInterrupted {
						switch mode {
						case "skip":
							return nil
						case "reject":
							return errors.New("hook rejected marker")
						case "badAction":
							c.Event.Response.Choices = []model.Choice{{
								Message: model.Message{
									Role:      model.RoleAssistant,
									ToolCalls: newFakeToolCalls("work"),
								},
							}}
							return next()
						case "lateID":
							if err := next(); err != nil {
								return err
							}
							c.Event.ID = "mutated-marker-id"
							return nil
						case "lateRequest":
							if err := next(); err != nil {
								return err
							}
							c.Event.RequestID = "wrong-req"
							return nil
						}
					}
					return next()
				}))
				defer svc.Close()

				p := &steerValidationEventPlugin{
					name: "marker-state",
					fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e.Response != nil && e.Object == model.ObjectTypeModelInterrupted {
							cp := e.Clone()
							cp.ID = "renamed-marker"
							if cp.StateDelta == nil {
								cp.StateDelta = map[string][]byte{}
							}
							cp.StateDelta["marker"] = []byte("yes")
							return cp, nil
						}
						return e, nil
					},
				}

				started := make(chan struct{})
				m := &interruptTestModel{generate: func(mCtx context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							close(started)
							<-mCtx.Done()
							return
						}
						yield(interruptFinal("second", "ok"))
					}
				}}
				ag := llmagent.New("assistant", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true))
				r := NewRunner("marker-guard", ag, WithSessionService(svc), WithPlugins(p))
				defer r.Close()

				ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				<-started
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
				evts := drainSteerValidationEvents(t, ch)

				sess, err := svc.GetSession(ctx, session.Key{AppName: "marker-guard", UserID: "u1", SessionID: "s1"})
				require.NoError(t, err)
				_, hasMarkerState := sess.GetState("marker")

				var completion *event.Event
				markerCount := 0
				for _, e := range evts {
					if e.IsRunnerCompletion() {
						completion = e
					}
					if e.Response != nil && e.Object == model.ObjectTypeModelInterrupted {
						markerCount++
						require.Equal(t, "renamed-marker", e.ID)
						require.Equal(t, "req", e.RequestID)
					}
				}
				require.NotNil(t, completion)
				if mode == "pass" {
					require.Equal(t, 1, markerCount)
					require.True(t, hasMarkerState)
					require.Len(t, m.snapshot(), 2)
				} else {
					require.Zero(t, markerCount, "rejected or mutated marker must not be published")
					require.Len(t, m.snapshot(), 1, "must not start M2 after marker failure")
					if mode == "skip" || mode == "reject" || mode == "badAction" {
						require.False(t, hasMarkerState, "unconfirmed marker state must not leak into completion persistence")
						_, leaked := completion.StateDelta["marker"]
						require.False(t, leaked, "unconfirmed marker state must not leak into runner.completion")
					}
				}
			})
		}
	})
}

func TestRunner_InterruptQueuedMessagePayloadValidation(t *testing.T) {
	for _, mode := range []string{"validText", "validPart", "deltaAll", "roleInDelta", "contentInDelta", "nilImage", "lateDelta"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if c.Event.IsUserMessage() && c.Event.ID != "" && hasConsumedQueuedUserStatus(c.Event) {
					switch mode {
					case "validText":
						c.Event.Choices[0].Message.Content = "safe-Q2"
					case "validPart":
						txt := "safe-part-Q2"
						c.Event.Choices[0].Message.Content = ""
						c.Event.Choices[0].Message.ContentParts = []model.ContentPart{{Type: model.ContentTypeText, Text: &txt}}
					case "deltaAll":
						c.Event.Choices[0].Delta = c.Event.Choices[0].Message
						c.Event.Choices[0].Message = model.Message{}
					case "roleInDelta":
						c.Event.Choices[0].Delta.Role = c.Event.Choices[0].Message.Role
						c.Event.Choices[0].Message.Role = ""
					case "contentInDelta":
						c.Event.Choices[0].Delta.Content = c.Event.Choices[0].Message.Content
						c.Event.Choices[0].Message.Content = ""
					case "nilImage":
						c.Event.Choices[0].Message.Content = ""
						c.Event.Choices[0].Message.ContentParts = []model.ContentPart{{Type: model.ContentTypeImage, Image: nil}}
					case "lateDelta":
						if err := next(); err != nil {
							return err
						}
						c.Event.Choices[0].Delta = c.Event.Choices[0].Message
						c.Event.Choices[0].Message = model.Message{}
						return nil
					}
				}
				return next()
			}))
			defer svc.Close()

			started := make(chan struct{})
			m := &interruptTestModel{generate: func(mCtx context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						close(started)
						<-mCtx.Done()
						return
					}
					yield(interruptFinal("second", "ok"))
				}
			}}
			ag := llmagent.New("assistant", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true))
			r := NewRunner("q2-shape", ag, WithSessionService(svc))
			defer r.Close()

			ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			<-started
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			evts := drainSteerValidationEvents(t, ch)

			consumedCount := 0
			for _, e := range evts {
				if hasConsumedQueuedUserStatus(e) {
					consumedCount++
				}
			}
			reqs := m.snapshot()
			if mode == "validText" || mode == "validPart" {
				require.Equal(t, 1, consumedCount)
				require.Len(t, reqs, 2)
			} else {
				require.Zero(t, consumedCount, "invalid queued message must not emit consumed")
				require.Len(t, reqs, 1, "invalid queued message must not start M2")
			}
		})
	}
}

type resumeOnlyNativeSteerModel struct {
	providerActionSteerModel
}

func (m *resumeOnlyNativeSteerModel) GenerateContentIter(
	_ context.Context,
	_ *model.Request,
) (model.Seq[*model.Response], error) {
	return func(yield func(*model.Response) bool) {
		yield(interruptFinal("resume-done", "ok"))
	}, nil
}

func (m *resumeOnlyNativeSteerModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	seq, err := m.GenerateContentIter(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan *model.Response, 1)
	seq(func(r *model.Response) bool {
		ch <- r
		return true
	})
	close(ch)
	return ch, nil
}

func TestRunner_InterruptMixedNativeResumeRoleGate(t *testing.T) {
	nativeAssistant := &model.ProviderData{
		Protocol: "test.native.v1",
		Model:    "native-steer-test",
		Payload:  json.RawMessage(`{"action":"search"}`),
	}
	nativeToolResult := &model.ProviderData{
		Protocol: "test.native.v1",
		Model:    "native-steer-test",
		Payload:  json.RawMessage(`{"result":"partial"}`),
	}
	cases := []struct {
		name            string
		choices         []model.Choice
		appendNativeRes bool
		wantWork        int32
		wantNative      int32
	}{
		{
			name: "user_toolcall_plus_other_choice_native_direct",
			choices: []model.Choice{
				{Index: 0, Message: model.Message{Role: model.RoleUser, ToolCalls: newFakeToolCalls("work")}},
				{Index: 1, Message: model.Message{Role: model.RoleAssistant, ProviderData: nativeAssistant}},
			},
			wantWork: 0,
		},
		{
			name: "user_toolcall_plus_other_choice_native_suffix",
			choices: []model.Choice{
				{Index: 0, Message: model.Message{Role: model.RoleUser, ToolCalls: newFakeToolCalls("work")}},
				{Index: 1, Message: model.Message{Role: model.RoleAssistant, ProviderData: nativeAssistant}},
			},
			appendNativeRes: true,
			wantWork:        0,
		},
		{
			name: "user_toolcall_plus_delta_native",
			choices: []model.Choice{{
				Index:   0,
				Message: model.Message{Role: model.RoleUser, ToolCalls: newFakeToolCalls("work")},
				Delta:   model.Message{Role: model.RoleAssistant, ProviderData: nativeAssistant},
			}},
			wantWork: 0,
		},
		{
			name: "tool_role_with_native_and_toolcalls",
			choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role:         model.RoleTool,
					ToolID:       "prev-id",
					ToolCalls:    newFakeToolCalls("work"),
					ProviderData: nativeAssistant,
				},
			}},
			wantWork: 0,
		},
		{
			name: "valid_assistant_mixed_direct",
			choices: []model.Choice{
				{Index: 0, Message: model.Message{Role: model.RoleAssistant, ToolCalls: newFakeToolCalls("work"), ProviderData: nativeAssistant}},
			},
			wantWork:   1,
			wantNative: 1,
		},
		{
			name: "valid_assistant_mixed_suffix",
			choices: []model.Choice{
				{Index: 0, Message: model.Message{Role: model.RoleAssistant, ToolCalls: newFakeToolCalls("work"), ProviderData: nativeAssistant}},
			},
			appendNativeRes: true,
			wantWork:        1,
			wantNative:      1,
		},
		{
			name: "pure_native_action_suffix",
			choices: []model.Choice{
				{Index: 0, Message: model.Message{Role: model.RoleAssistant, ProviderData: nativeAssistant}},
			},
			appendNativeRes: true,
			wantWork:        0,
			wantNative:      1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var workCalls atomic.Int32
			mdl := &resumeOnlyNativeSteerModel{}
			ag := llmagent.New(
				"assistant",
				llmagent.WithModel(mdl),
				llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &workCalls)}),
				llmagent.WithInterruptOnUserMessage(true),
			)
			svc := inmemory.NewSessionService()
			defer svc.Close()
			r := NewRunner("mixed-resume", ag, WithSessionService(svc))
			defer r.Close()

			key := session.Key{AppName: "mixed-resume", UserID: "u1", SessionID: "s-" + tc.name}
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			require.NoError(t, svc.AppendEvent(ctx, sess, event.NewResponseEvent("pre", authorUser, &model.Response{
				Choices: []model.Choice{{Message: model.NewUserMessage("Q1")}},
			})))
			require.NoError(t, svc.AppendEvent(ctx, sess, event.NewResponseEvent("pre", "assistant", &model.Response{
				Done:    false,
				Choices: tc.choices,
			})))
			if tc.appendNativeRes {
				require.NoError(t, svc.AppendEvent(ctx, sess, event.NewResponseEvent("pre", "assistant", &model.Response{
					Done: false,
					Choices: []model.Choice{{
						Message: model.Message{
							Role:         model.RoleTool,
							ToolID:       "partial-native-1",
							Content:      "partial",
							ProviderData: nativeToolResult,
						},
					}},
				})))
			}

			ch, err := r.Run(ctx, "u1", key.SessionID, model.Message{}, agent.WithResume(true))
			require.NoError(t, err)
			drainSteerValidationEvents(t, ch)
			require.Equal(t, tc.wantWork, workCalls.Load())
			if tc.wantNative > 0 {
				require.Equal(t, tc.wantNative, mdl.actionCalls.Load())
			}
		})
	}
}

type graphCompletionStubAgent struct{}

func (a graphCompletionStubAgent) Info() agent.Info         { return agent.Info{Name: "graph-stub"} }
func (a graphCompletionStubAgent) Tools() []tool.Tool       { return nil }
func (a graphCompletionStubAgent) SubAgents() []agent.Agent { return nil }
func (a graphCompletionStubAgent) FindSubAgent(string) agent.Agent {
	return nil
}
func (a graphCompletionStubAgent) InterruptOnUserMessageEnabled() bool { return true }
func (a graphCompletionStubAgent) Run(_ context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 1)
	evt := graph.NewGraphCompletionEvent(
		graph.WithCompletionEventInvocationID(inv.InvocationID),
		graph.WithCompletionEventFinalState(graph.State{
			graph.StateKeyLastResponse: "graph final text",
			"review":                   "graph-state",
		}),
	)
	ch <- evt
	close(ch)
	return ch, nil
}

func TestRunner_InterruptGraphCompletionStorageProjectionNotFalselyRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var hookErr atomic.Value
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		err := next()
		if err != nil {
			hookErr.Store(err)
		}
		return err
	}))
	defer svc.Close()

	r := NewRunner("graph-iso", graphCompletionStubAgent{}, WithSessionService(svc))
	defer r.Close()
	ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"))
	require.NoError(t, err)
	evts := drainSteerValidationEvents(t, ch)
	require.Nil(t, hookErr.Load(), "active mode must not falsely reject Runner's cleared-Choices graph storage copy")
	var gotText string
	for _, e := range evts {
		if e.IsRunnerCompletion() && len(e.Choices) > 0 {
			gotText = e.Choices[0].Message.Content
		}
	}
	require.Equal(t, "graph final text", gotText)
	sess, err := svc.GetSession(ctx, session.Key{AppName: "graph-iso", UserID: "u1", SessionID: "s1"})
	require.NoError(t, err)
	val, ok := sess.GetState("review")
	require.True(t, ok)
	require.Equal(t, []byte(`"graph-state"`), val)
}

func TestRunner_InterruptBatchInitialHistoryVerificationAndCleanup(t *testing.T) {
	for _, mode := range []string{"plain", "seedOnly", "rewriteEmpty", "rewriteExisting", "valid", "inactive"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var appendedCount atomic.Int32
			tamperPrefix := mode != "valid"
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if err := next(); err != nil {
					return err
				}
				n := appendedCount.Add(1)
				// On the second append, corrupt the previously stored first
				// event in place to verify batch-exit re-verification catches
				// prefix corruption before starting the agent.
				if tamperPrefix && n == 2 && c.Session != nil {
					c.Session.EventMu.Lock()
					if len(c.Session.Events) >= 2 {
						c.Session.Events[len(c.Session.Events)-2].ID = "corrupted-earlier-id"
					}
					c.Session.EventMu.Unlock()
				}
				return nil
			}))
			defer svc.Close()

			mdl := &steerValidationScriptedModel{name: "batch-init-model"}
			ag := llmagent.New(
				"assistant",
				llmagent.WithModel(mdl),
				llmagent.WithInterruptOnUserMessage(mode != "inactive"),
			)
			r := NewRunner("batch-init", ag, WithSessionService(svc))
			defer r.Close()

			key := session.Key{AppName: "batch-init", UserID: "u1", SessionID: "s-" + mode}
			if mode == "rewriteExisting" {
				sess, err := svc.CreateSession(ctx, key, nil)
				require.NoError(t, err)
				require.NoError(t, svc.AppendEvent(ctx, sess, event.NewResponseEvent("pre", authorUser, &model.Response{
					Choices: []model.Choice{{Message: model.NewUserMessage("prior")}},
				})))
				appendedCount.Store(0)
			}

			var runOpts []agent.RunOption
			runOpts = append(runOpts, agent.WithRequestID("req-batch"))
			input := model.NewUserMessage("Q1")
			switch mode {
			case "plain", "valid", "inactive":
				runOpts = append(runOpts, agent.WithMessages([]model.Message{
					model.NewUserMessage("seed-u1"),
				}))
			case "seedOnly":
				input = model.Message{}
				runOpts = append(runOpts, agent.WithMessages([]model.Message{
					model.NewUserMessage("seed-u1"),
					model.NewAssistantMessage("seed-a1"),
				}))
			case "rewriteEmpty", "rewriteExisting":
				runOpts = append(runOpts, agent.WithUserMessageRewriter(func(_ context.Context, _ *agent.UserMessageRewriteArgs) ([]model.Message, error) {
					return []model.Message{
						model.NewUserMessage("Q1a"),
						model.NewUserMessage("Q1b"),
					}, nil
				}))
			}

			ch, err := r.Run(ctx, "u1", key.SessionID, input, runOpts...)
			if mode == "valid" || mode == "inactive" {
				require.NoError(t, err)
				drainSteerValidationEvents(t, ch)
				require.EqualValues(t, 1, mdl.calls.Load())
				return
			}
			require.Error(t, err)
			require.Nil(t, ch)
			require.Zero(t, mdl.calls.Load(), "corrupted prefix must prevent model invocation")

			// Verify requestID was cleaned up on failure and can be reused immediately.
			tamperPrefix = false
			ch2, err2 := r.Run(ctx, "u1", "s-fresh-"+mode, model.NewUserMessage("Q-reuse"), agent.WithRequestID("req-batch"))
			require.NoError(t, err2)
			drainSteerValidationEvents(t, ch2)
			require.EqualValues(t, 1, mdl.calls.Load())
		})
	}
}

func TestRunner_InterruptPluginErrorOnProviderErrorFailsClosed(t *testing.T) {
	const rawSecret = "SENSITIVE_PROVIDER_RAW_TOKEN"
	for _, withContent := range []bool{false, true} {
		for _, mode := range []string{"mask", "error", "panic"} {
			t.Run(fmt.Sprintf("content=%t/%s", withContent, mode), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				svc := inmemory.NewSessionService()
				defer svc.Close()

				code := "quota_exceeded"
				m := &interruptTestModel{generate: func(_ context.Context, _ int) model.Seq[*model.Response] {
					return func(y func(*model.Response) bool) {
						rsp := &model.Response{
							ID:     "err-resp",
							Object: model.ObjectTypeChatCompletion,
							Done:   true,
							Error: &model.ResponseError{
								Type:    model.ErrorTypeAPIError,
								Message: "provider error " + rawSecret,
								Code:    &code,
							},
						}
						if withContent {
							rsp.Choices = []model.Choice{{Message: model.NewAssistantMessage(rawSecret)}}
						}
						y(rsp)
					}
				}}
				p := &testPlugin{name: "redactor", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e.Response != nil && e.Error != nil && e.Error.Type == model.ErrorTypeAPIError {
							switch mode {
							case "error":
								return nil, errors.New("redaction failed")
							case "panic":
								panic("redaction panic")
							default:
								e.Error.Message = "masked"
								if len(e.Choices) > 0 {
									e.Choices[0].Message.Content = "masked"
								}
							}
						}
						return e, nil
					})
				}}
				ag := llmagent.New(
					"a",
					llmagent.WithModel(interruptIterModel{m}),
					llmagent.WithInterruptOnUserMessage(true),
				)
				r := NewRunner("app-err-redact", ag, WithPlugins(p), WithSessionService(svc))
				defer r.Close()

				ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"))
				require.NoError(t, err)
				out := interruptRead(t, ctx, ch, nil)

				sess, err := svc.GetSession(ctx, session.Key{AppName: "app-err-redact", UserID: "u1", SessionID: "s1"})
				require.NoError(t, err)

				var observed []string
				for _, e := range out {
					if e.Response == nil {
						continue
					}
					if e.Error != nil {
						observed = append(observed, e.Error.Type+":"+e.Error.Message)
					}
					for _, c := range e.Choices {
						observed = append(observed, c.Message.Content)
					}
				}
				for i := range sess.Events {
					e := &sess.Events[i]
					if e.Response == nil {
						continue
					}
					if e.Error != nil {
						observed = append(observed, e.Error.Type+":"+e.Error.Message)
					}
					for _, c := range e.Choices {
						observed = append(observed, c.Message.Content)
					}
				}
				joined := strings.Join(observed, "|")
				require.NotContains(t, joined, rawSecret)
				if mode == "mask" {
					require.Contains(t, joined, model.ErrorTypeAPIError+":masked")
				} else {
					require.Contains(t, joined, model.ErrorTypeFlowError+":")
				}
			})
		}
	}
}

func TestRunner_InterruptPreemptionDuringAfterModelPreservesProviderError(t *testing.T) {
	for _, kind := range []string{"iter", "channel"} {
		for _, mode := range []string{"normal", "providerError", "callbackError", "callbackReplace"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				started := make(chan struct{})
				code := "quota_exceeded"
				param := "billing"
				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(y func(*model.Response) bool) {
						if n == 1 {
							if mode == "normal" {
								y(interruptFinal("first", "hello"))
							} else {
								y(&model.Response{
									ID:     "err-1",
									Object: model.ObjectTypeChatCompletion,
									Done:   true,
									Error: &model.ResponseError{
										Type:    model.ErrorTypeAPIError,
										Message: "upstream quota exceeded",
										Code:    &code,
										Param:   &param,
									},
								})
							}
							return
						}
						y(interruptFinal("second", "ok"))
					}
				}}
				var provider model.Model = m
				if kind == "iter" {
					provider = interruptIterModel{m}
				}

				cb := model.NewCallbacks()
				cb.RegisterAfterModel(func(c context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
					if args.Response.ID == "second" {
						return nil, nil
					}
					if mode == "callbackReplace" {
						return &model.AfterModelResult{
							CustomResponse: interruptFinal("replaced", "fallback-ok"),
						}, nil
					}
					close(started)
					<-c.Done()
					if mode == "callbackError" {
						return nil, errors.New("callback policy rejected")
					}
					return nil, c.Err()
				})

				ag := llmagent.New(
					"a",
					llmagent.WithModel(provider),
					llmagent.WithInterruptOnUserMessage(true),
					llmagent.WithModelCallbacks(cb),
				)
				r := NewRunner("app-after-err", ag)
				defer r.Close()

				ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"), agent.WithRequestID("req-after"))
				require.NoError(t, err)
				if mode != "callbackReplace" {
					select {
					case <-started:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					require.NoError(t, EnqueueUserMessage(r, "req-after", model.NewUserMessage("Q2")))
				}

				out := interruptRead(t, ctx, ch, nil)
				switch mode {
				case "normal":
					require.Len(t, m.snapshot(), 2)
					require.Equal(t, 1, interruptCount(out, model.ObjectTypeModelInterrupted))
				case "providerError":
					require.Len(t, m.snapshot(), 1)
					require.Zero(t, interruptCount(out, model.ObjectTypeModelInterrupted))
					var found *model.ResponseError
					for _, e := range out {
						if e.Response != nil && e.Error != nil && e.Error.Type == model.ErrorTypeAPIError {
							found = e.Error
						}
					}
					require.NotNil(t, found)
					require.Equal(t, "upstream quota exceeded", found.Message)
					require.NotNil(t, found.Code)
					require.Equal(t, "quota_exceeded", *found.Code)
					require.NotNil(t, found.Param)
					require.Equal(t, "billing", *found.Param)
				case "callbackError":
					require.Len(t, m.snapshot(), 1)
					require.Zero(t, interruptCount(out, model.ObjectTypeModelInterrupted))
					var gotMsg string
					for _, e := range out {
						if e.Response != nil && e.Error != nil {
							gotMsg += e.Error.Message
						}
					}
					require.Contains(t, gotMsg, "callback policy rejected")
				case "callbackReplace":
					require.Len(t, m.snapshot(), 1)
					require.Zero(t, interruptCount(out, model.ObjectTypeModelInterrupted))
					var gotText string
					for _, e := range out {
						if e.Response != nil && len(e.Choices) > 0 {
							gotText += e.Choices[0].Message.Content
						}
					}
					require.Contains(t, gotText, "fallback-ok")
				}
			})
		}
	}
}

func TestRunner_InterruptInFlightRedactionHandsOffSnapshotToB1Fallback(t *testing.T) {
	for _, mode := range []string{"early", "late", "reject"} {
		t.Run(mode, func(t *testing.T) {
			outer, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()

			var toolCalls, pluginCalls, hookCalls atomic.Int32
			var expiredInPlugin atomic.Bool
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(
				func(c *session.AppendEventContext, next func() error) error {
					if c.Event != nil && c.Event.IsToolResultResponse() {
						hookCalls.Add(1)
					}
					return next()
				},
			))
			defer svc.Close()

			afterAgentDone := make(chan struct{})
			cb := agent.NewCallbacks()
			cb.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
				close(afterAgentDone)
				return nil, nil
			})

			m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
				return func(y func(*model.Response) bool) {
					if n == 1 {
						rsp := interruptFinal("tools", "")
						rsp.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
						y(rsp)
						return
					}
					y(interruptFinal("done", "ok"))
				}
			}}
			p := &testPlugin{name: "redactor", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(c context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if !e.IsToolResultResponse() {
						return e, nil
					}
					pluginCalls.Add(1)
					if mode != "early" {
						select {
						case <-c.Done():
						case <-outer.Done():
							return nil, outer.Err()
						}
						time.Sleep(35 * time.Millisecond)
						expiredInPlugin.Store(errors.Is(c.Err(), context.DeadlineExceeded))
					}
					if mode == "reject" {
						return nil, errors.New("redaction failed")
					}
					e.Choices[0].Message.Content = "masked"
					return e, nil
				})
			}}

			ag := llmagent.New(
				"a",
				llmagent.WithModel(interruptIterModel{m}),
				llmagent.WithInterruptOnUserMessage(true),
				llmagent.WithAgentCallbacks(cb),
				llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &toolCalls)}),
			)
			r := NewRunner("app-inflight-b1", ag, WithPlugins(p), WithSessionService(svc))
			defer r.Close()

			runCtx, runCancel := context.WithTimeout(outer, 160*time.Millisecond)
			defer runCancel()
			ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			interruptRead(t, outer, ch, nil)
			select {
			case <-afterAgentDone:
			case <-outer.Done():
				t.Fatal("AfterAgent timeout")
			}

			sess, err := svc.GetSession(outer, session.Key{AppName: "app-inflight-b1", UserID: "u1", SessionID: "s1"})
			require.NoError(t, err)
			var stored []string
			for _, e := range sess.Events {
				if e.IsToolResultResponse() {
					stored = append(stored, e.Choices[0].Message.Content)
				}
			}
			require.Equal(t, mode != "early", expiredInPlugin.Load())
			require.EqualValues(t, 1, toolCalls.Load())
			require.EqualValues(t, 1, pluginCalls.Load())
			if mode == "reject" {
				require.Zero(t, hookCalls.Load())
				require.Empty(t, stored)
				require.Len(t, m.snapshot(), 1)
			} else {
				require.EqualValues(t, 1, hookCalls.Load())
				require.Equal(t, []string{"masked"}, stored)
				if mode == "late" {
					require.Len(t, m.snapshot(), 1)
				} else {
					require.Len(t, m.snapshot(), 2)
				}
			}
		})
	}
}

func TestRunner_DefaultModePreservesToolCallExtraFieldsTypes(t *testing.T) {
	for _, active := range []bool{false, true} {
		active := active
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			var extra map[string]any
			require.NoError(t, json.Unmarshal([]byte(`{"score":0.5}`), &extra))
			extra["bytes"] = []byte("opaque")
			extra["tags"] = []string{"a", "b"}
			extra["emptyTags"] = []string{}
			extra["nilTags"] = []string(nil)

			m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
				return func(y func(*model.Response) bool) {
					if n == 1 {
						msg := model.NewAssistantMessage("")
						msg.ToolCalls = []model.ToolCall{{
							ID:          "tc-1",
							Type:        "function",
							Function:    model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
							ExtraFields: extra,
						}}
						y(&model.Response{ID: "call-1", Done: true, Choices: []model.Choice{{Message: msg}}})
						return
					}
					y(interruptFinal("done", "ok"))
				}
			}}

			var pluginChecked, clientChecked bool
			var workCalls atomic.Int32
			p := &testPlugin{name: "extra-observer", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.IsToolCallResponse() {
						f := e.Choices[0].Message.ToolCalls[0].ExtraFields
						score, ok := f["score"].(float64)
						require.True(t, ok, "OnEvent score type=%T", f["score"])
						require.Equal(t, 0.5, score)
						raw, ok := f["bytes"].([]byte)
						require.True(t, ok, "OnEvent bytes type=%T", f["bytes"])
						require.Equal(t, []byte("opaque"), raw)
						tags, ok := f["tags"].([]string)
						require.True(t, ok, "OnEvent tags type=%T", f["tags"])
						require.Equal(t, []string{"a", "b"}, tags)
						emptyTags, ok := f["emptyTags"].([]string)
						require.True(t, ok, "OnEvent emptyTags type=%T", f["emptyTags"])
						require.NotNil(t, emptyTags)
						require.Empty(t, emptyTags)
						nilTags, ok := f["nilTags"].([]string)
						require.True(t, ok, "OnEvent nilTags type=%T", f["nilTags"])
						require.Nil(t, nilTags)
						if active {
							// Active mode clones emitted responses so in-place OnEvent
							// redaction must not mutate the model's original ExtraFields.
							raw[0] = 'X'
							tags[0] = "z"
						}
						pluginChecked = true
					}
					return e, nil
				})
			}}

			ag := llmagent.New(
				"a",
				llmagent.WithModel(m),
				llmagent.WithTools([]tool.Tool{newSteerValidationCountTool("work", &workCalls)}),
				llmagent.WithInterruptOnUserMessage(active),
			)
			r := NewRunner("app-extra", ag, WithPlugins(p))
			defer r.Close()

			ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			for _, e := range interruptRead(t, ctx, ch, nil) {
				if e.IsToolCallResponse() {
					f := e.Choices[0].Message.ToolCalls[0].ExtraFields
					score, ok := f["score"].(float64)
					require.True(t, ok, "client score type=%T", f["score"])
					require.Equal(t, 0.5, score)
					raw, ok := f["bytes"].([]byte)
					require.True(t, ok, "client bytes type=%T", f["bytes"])
					tags, ok := f["tags"].([]string)
					require.True(t, ok, "client tags type=%T", f["tags"])
					if active {
						require.Equal(t, []byte("Xpaque"), raw)
						require.Equal(t, []string{"z", "b"}, tags)
					} else {
						require.Equal(t, []byte("opaque"), raw)
						require.Equal(t, []string{"a", "b"}, tags)
					}
					emptyTags, ok := f["emptyTags"].([]string)
					require.True(t, ok, "client emptyTags type=%T", f["emptyTags"])
					require.NotNil(t, emptyTags)
					require.Empty(t, emptyTags)
					nilTags, ok := f["nilTags"].([]string)
					require.True(t, ok, "client nilTags type=%T", f["nilTags"])
					require.Nil(t, nilTags)
					clientChecked = true
				}
			}
			require.True(t, pluginChecked)
			require.True(t, clientChecked)
			require.EqualValues(t, 1, workCalls.Load())
			require.Equal(t, []byte("opaque"), extra["bytes"].([]byte))
			require.Equal(t, []string{"a", "b"}, extra["tags"].([]string))
		})
	}
}

type directErrSteerValidationModel struct {
	*steerValidationScriptedModel
	directErr error
}

func (m *directErrSteerValidationModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	if m.directErr != nil {
		m.calls.Add(1)
		return nil, m.directErr
	}
	return m.steerValidationScriptedModel.GenerateContent(ctx, req)
}

func TestRunner_InterruptPluginRejectingFinalErrorReportsFailedOutcome(t *testing.T) {
	const rawSecret = "RAW_FINAL_ERR_SECRET"
	const pluginErrText = "redactor unavailable"

	for _, mode := range []string{
		"directPass",
		"directReject",
		"rejectAPIOnly",
		"rejectAllErrors",
		"rejectAnswerAndErrors",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			svc := inmemory.NewSessionService()
			defer svc.Close()

			scripted := &steerValidationScriptedModel{
				name: "outcome-model",
				onRequest: func(_ int32, _ *model.Request) *model.Response {
					if mode == "rejectAnswerAndErrors" {
						return interruptFinal("r1", rawSecret)
					}
					return &model.Response{
						ID:     "r1",
						Done:   true,
						Object: model.ObjectTypeChatCompletion,
						Error: &model.ResponseError{
							Type:    model.ErrorTypeAPIError,
							Message: rawSecret,
						},
					}
				},
			}
			mdl := &directErrSteerValidationModel{steerValidationScriptedModel: scripted}
			if mode == "directPass" || mode == "directReject" {
				mdl.directErr = errors.New("provider " + rawSecret)
			}

			var completionPluginErrors int
			p := &testPlugin{name: "redact", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.Response == nil {
						return e, nil
					}
					if e.IsRunnerCompletion() {
						if e.Error != nil {
							completionPluginErrors++
						}
						return e, nil
					}
					if mode == "directPass" {
						return e, nil
					}
					reject := (e.Error != nil && (mode != "rejectAPIOnly" || e.Error.Type == model.ErrorTypeAPIError)) ||
						(mode == "rejectAnswerAndErrors" && e.Response.ID == "r1")
					if reject {
						return nil, errors.New(pluginErrText)
					}
					return e, nil
				})
			}}

			ag := llmagent.New(
				"a",
				llmagent.WithModel(mdl),
				llmagent.WithInterruptOnUserMessage(true),
			)
			r := NewRunner(
				"app-plugin-outcome",
				ag,
				WithPlugins(p),
				WithExecutionTraceEnabled(true),
				WithSessionService(svc),
			)
			defer r.Close()

			ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			out := interruptRead(t, ctx, ch, nil)

			var errorsSeen []string
			var emittedText []string
			var traceStatus string
			var completions int
			for _, e := range out {
				if e.Response == nil {
					continue
				}
				if e.Error != nil {
					errorsSeen = append(errorsSeen, e.Error.Type+"/"+e.Error.Message)
				}
				for _, c := range e.Choices {
					if c.Message.Content != "" {
						emittedText = append(emittedText, c.Message.Content)
					}
				}
				if e.IsRunnerCompletion() {
					completions++
					if e.ExecutionTrace != nil {
						traceStatus = string(e.ExecutionTrace.Status)
					}
				}
			}

			sess, err := svc.GetSession(ctx, session.Key{AppName: "app-plugin-outcome", UserID: "u1", SessionID: "s1"})
			require.NoError(t, err)
			var stored []string
			for _, e := range sess.Events {
				if e.Response == nil {
					continue
				}
				if e.Error != nil {
					stored = append(stored, e.Error.Type+"/"+e.Error.Message)
				}
				for _, c := range e.Choices {
					if c.Message.Content != "" {
						stored = append(stored, c.Message.Content)
					}
				}
			}

			require.Equal(t, 1, completions)
			require.EqualValues(t, 1, scripted.calls.Load())
			require.Len(t, errorsSeen, 1, "caller must receive exactly one failure signal: %v", errorsSeen)
			require.Equal(t, "failed", traceStatus)
			require.Zero(t, completionPluginErrors, "generic failure must not be fed back through the failing OnEvent plugin")

			combined := strings.Join(append(emittedText, append(errorsSeen, stored...)...), "|")
			if mode != "directPass" {
				require.NotContains(t, combined, rawSecret)
			}
			if mode == "directReject" || mode == "rejectAllErrors" || mode == "rejectAnswerAndErrors" {
				require.NotContains(t, combined, pluginErrText)
				require.Equal(t, []string{model.ErrorTypeFlowError + "/event processing failed"}, errorsSeen)
			}
		})
	}
}

func TestRunner_InterruptPluginCancelVsFailureAttribution(t *testing.T) {
	for _, mode := range []string{
		"managed",
		"explicit",
		"timeout",
		"wrapped",
		"local",
		"independent",
		"joined",
		"errorEventOnCancel",
	} {
		t.Run(mode, func(t *testing.T) {
			parent, stop := context.WithTimeout(context.Background(), 4*time.Second)
			defer stop()
			ctx, cancel := context.WithCancelCause(parent)
			defer cancel(nil)

			entered := make(chan struct{})
			mdl := &steerValidationScriptedModel{
				name: "stop-attr",
				onRequest: func(_ int32, _ *model.Request) *model.Response {
					if mode == "errorEventOnCancel" {
						return &model.Response{
							ID:     "answer",
							Done:   true,
							Object: model.ObjectTypeChatCompletion,
							Error: &model.ResponseError{
								Type:    model.ErrorTypeAPIError,
								Message: "RAW_ERR_ON_CANCEL",
							},
						}
					}
					return interruptFinal("answer", "ok")
				},
			}
			p := &testPlugin{name: "observer", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(c context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.Response == nil || e.IsRunnerCompletion() {
						return e, nil
					}
					if e.Response.ID != "answer" && e.Error == nil {
						return e, nil
					}
					if e.Response.ID == "answer" {
						close(entered)
						if mode == "local" {
							return nil, context.Canceled
						}
						<-c.Done()
						switch mode {
						case "independent":
							return nil, errors.New("independent plugin error")
						case "joined":
							return nil, errors.Join(c.Err(), errors.New("independent joined error"))
						case "wrapped":
							return nil, fmt.Errorf("layer2: %w", fmt.Errorf("layer1: %w", c.Err()))
						default:
							return nil, c.Err()
						}
					}
					// Reject any follow-up FlowError when testing failure attribution.
					return nil, errors.New("reject follow-up")
				})
			}}

			ag := llmagent.New(
				"a",
				llmagent.WithModel(mdl),
				llmagent.WithInterruptOnUserMessage(true),
			)
			r := NewRunner("app-stop-attr", ag, WithPlugins(p), WithExecutionTraceEnabled(true))
			defer r.Close()

			opts := []agent.RunOption{agent.WithRequestID("req-stop")}
			if mode == "timeout" {
				opts = append(opts, agent.WithMaxRunDuration(150*time.Millisecond))
			}
			ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("hi"), opts...)
			require.NoError(t, err)
			select {
			case <-entered:
			case <-parent.Done():
				t.Fatal("plugin never observed answer event")
			}

			switch mode {
			case "managed", "wrapped", "independent", "joined", "errorEventOnCancel":
				require.True(t, r.(ManagedRunner).Cancel("req-stop"))
			case "explicit":
				cancel(runoutcome.ErrExplicitCancel)
			}

			var signals []string
			var final *event.Event
			for e := range ch {
				if e.IsRunnerCompletion() {
					require.Nil(t, final)
					final = e
				}
				if e.Response != nil && e.Error != nil {
					signals = append(signals, e.Error.Type+"/"+e.Error.Message)
				}
			}
			require.NotNil(t, final)
			require.NotNil(t, final.ExecutionTrace)

			switch mode {
			case "managed", "explicit", "timeout", "wrapped":
				require.Empty(t, signals)
				require.Equal(t, "incomplete", string(final.ExecutionTrace.Status))
				if mode == "explicit" {
					require.NotNil(t, final.RunOutcome)
					require.Equal(t, event.RunOutcomeStatusCancelled, final.RunOutcome.Status)
				}
				if mode == "timeout" {
					require.NotNil(t, final.RunOutcome)
					require.Equal(t, event.RunOutcomeStatusTimedOut, final.RunOutcome.Status)
				}
			default:
				require.Equal(t, []string{model.ErrorTypeFlowError + "/event processing failed"}, signals)
				require.Equal(t, "failed", string(final.ExecutionTrace.Status))
			}
		})
	}
}
