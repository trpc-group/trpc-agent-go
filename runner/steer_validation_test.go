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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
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
