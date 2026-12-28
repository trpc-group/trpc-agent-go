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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestRunner_InterruptDeadlineTrackerHandoffEndToEnd(t *testing.T) {
	const iterations = 40
	for i := 0; i < iterations; i++ {
		var toolCalls atomic.Int32
		var pluginCalls atomic.Int32
		work := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]string, error) {
				toolCalls.Add(1)
				// Finish right around the 40ms Run deadline to exercise
				// Runner tracker close/Clear vs tool result emission.
				time.Sleep(40 * time.Millisecond)
				return map[string]string{"result": "saved"}, nil
			},
			function.WithName("work"),
			function.WithDescription("deadline handoff test tool"),
		)
		mdl := &steerValidationScriptedModel{
			name: "deadline-e2e-model",
			onRequest: func(n int32, _ *model.Request) *model.Response {
				if n == 1 {
					return &model.Response{
						ID:   "resp-call",
						Done: false,
						Choices: []model.Choice{{
							Index: 0,
							Message: model.Message{
								Role: model.RoleAssistant,
								ToolCalls: []model.ToolCall{{
									ID:   "call-deadline-1",
									Type: "function",
									Function: model.FunctionDefinitionParam{
										Name:      "work",
										Arguments: []byte(`{}`),
									},
								}},
							},
						}},
					}
				}
				return &model.Response{
					ID:   "resp-final",
					Done: true,
					Choices: []model.Choice{{
						Index:   0,
						Message: model.NewAssistantMessage("done"),
					}},
				}
			},
		}
		ag := llmagent.New(
			"assistant",
			llmagent.WithModel(mdl),
			llmagent.WithTools([]tool.Tool{work}),
			llmagent.WithInterruptOnUserMessage(true),
		)
		sessSvc := inmemory.NewSessionService()
		r := NewRunner(
			"app-deadline-e2e",
			ag,
			WithSessionService(sessSvc),
			WithPlugins(&steerValidationEventPlugin{
				name: "count-tool-result",
				fn: func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
					if evt != nil && evt.IsToolResultResponse() {
						pluginCalls.Add(1)
					}
					return evt, nil
				},
			}),
		)

		sid := fmt.Sprintf("sess-deadline-%d", i)
		runCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		ch, err := r.Run(runCtx, "u1", sid, model.NewUserMessage("go"))
		require.NoError(t, err)
		drainSteerValidationEvents(t, ch)
		cancel()

		// Wait briefly for detached deadline fallback persistence to finish.
		require.Eventually(t, func() bool {
			sess, getErr := sessSvc.GetSession(context.Background(), session.Key{
				AppName:   "app-deadline-e2e",
				UserID:    "u1",
				SessionID: sid,
			})
			if getErr != nil || sess == nil {
				return false
			}
			for _, e := range sess.Events {
				if e.IsToolResultResponse() && len(e.Choices) > 0 && e.Choices[0].Message.ToolID == "call-deadline-1" {
					return true
				}
			}
			return false
		}, 2*time.Second, 5*time.Millisecond, "iteration %d lost completed tool result", i)

		require.EqualValues(t, 1, toolCalls.Load(), "iteration %d tool calls", i)
		require.EqualValues(t, 1, pluginCalls.Load(), "iteration %d plugin calls", i)
		require.NoError(t, r.Close())
		require.NoError(t, sessSvc.Close())
	}
}

func TestRunner_InterruptFallbackPrePluginFreezeProbeAndIDCollision(t *testing.T) {
	cases := []struct {
		name      string
		pluginFn  func(*event.Event)
		hookFn    session.AppendEventHook
		wantErr   string
		wantCount int
	}{
		{
			name: "plugin-inplace-corrupts-tool-id",
			pluginFn: func(e *event.Event) {
				e.Choices[0].Message.ToolID = "wrong-call-id"
			},
			wantErr:   "corrupted tool results",
			wantCount: 1, // only Q1 stored
		},
		{
			name: "plugin-collides-with-q1-id",
			pluginFn: func(e *event.Event) {
				e.ID = "q1-existing-id"
			},
			wantErr:   "collides with existing session event",
			wantCount: 1,
		},
		{
			name: "hook-skips-fallback-append",
			hookFn: func(c *session.AppendEventContext, next func() error) error {
				if c.Event != nil && c.Event.IsToolResultResponse() {
					return nil
				}
				return next()
			},
			wantErr:   "skipped by session hook",
			wantCount: 1,
		},
		{
			name: "hook-mutates-fallback-tool-id-before-final",
			hookFn: func(c *session.AppendEventContext, next func() error) error {
				if c.Event != nil && c.Event.IsToolResultResponse() {
					c.Event.Choices[0].Message.ToolID = "hook-wrong-id"
				}
				return next()
			},
			wantErr:   "corrupted tool results",
			wantCount: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sessOpts []inmemory.ServiceOpt
			if tc.hookFn != nil {
				sessOpts = append(sessOpts, inmemory.WithAppendEventHook(tc.hookFn))
			}
			sessSvc := inmemory.NewSessionService(sessOpts...)
			defer sessSvc.Close()

			ag := llmagent.New(
				"assistant",
				llmagent.WithModel(&steerValidationScriptedModel{name: "fb-model"}),
				llmagent.WithInterruptOnUserMessage(true),
			)
			var runnerOpts []Option
			runnerOpts = append(runnerOpts, WithSessionService(sessSvc))
			if tc.pluginFn != nil {
				runnerOpts = append(runnerOpts, WithPlugins(&steerValidationEventPlugin{
					name: "fb-plugin",
					fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e != nil && e.IsToolResultResponse() {
							tc.pluginFn(e)
						}
						return e, nil
					},
				}))
			}
			r := NewRunner("app-fb", ag, runnerOpts...).(*runner)
			defer r.Close()

			ctx := context.Background()
			key := session.Key{AppName: "app-fb", UserID: "u1", SessionID: "s-" + tc.name}
			sess, err := sessSvc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			q1 := event.NewResponseEvent("inv-1", authorUser, &model.Response{
				Choices: []model.Choice{{Message: model.NewUserMessage("Q1")}},
			})
			q1.ID = "q1-existing-id"
			require.NoError(t, sessSvc.AppendEvent(ctx, sess, q1))

			inv := agent.NewInvocation(
				agent.WithInvocationID("inv-1"),
				agent.WithInvocationSession(sess),
				agent.WithInvocationAgent(ag),
				agent.WithInvocationPlugins(r.pluginManager),
			)
			steer.Attach(inv, steer.NewQueue())
			steer.EnableInterrupt(inv)

			raw := event.NewResponseEvent("inv-1", "assistant", &model.Response{
				Choices: []model.Choice{{
					Index: 0,
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-fb-1",
						ToolName: "work",
						Content:  `{"ok":true}`,
					},
				}},
			})
			deduper := &eventPersistenceDeduper{}
			err = r.persistActiveFallbackEvent(ctx, inv, sess, raw, deduper)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.wantErr)
			require.False(t, deduper.isPersisted(raw.ID), "failed fallback must not mark deduper persisted")

			gotSess, err := sessSvc.GetSession(ctx, key)
			require.NoError(t, err)
			require.Len(t, gotSess.Events, tc.wantCount)
		})
	}
}

func TestRunner_InterruptDraftPreAppendIDCollisionAndToolCallGuard(t *testing.T) {
	for _, mode := range []string{"collide-q1-id", "inject-tool-calls"} {
		t.Run(mode, func(t *testing.T) {
			var q1ID atomic.Value
			q1ID.Store("")

			releaseFirst := make(chan struct{})
			firstStarted := make(chan struct{})
			var modelCalls atomic.Int32
			mdl := &interruptTestModel{
				generate: func(ctx context.Context, call int) model.Seq[*model.Response] {
					modelCalls.Add(1)
					return func(yield func(*model.Response) bool) {
						if call == 1 {
							if !yield(&model.Response{
								ID:        "resp-1",
								IsPartial: true,
								Choices: []model.Choice{{
									Index: 0,
									Delta: model.Message{Role: model.RoleAssistant, Content: "partial draft"},
								}},
							}) {
								return
							}
							close(firstStarted)
							select {
							case <-ctx.Done():
							case <-releaseFirst:
							}
							return
						}
						yield(&model.Response{
							ID:   "resp-2",
							Done: true,
							Choices: []model.Choice{{
								Index:   0,
								Message: model.NewAssistantMessage("after-q2"),
							}},
						})
					}
				},
			}
			ag := llmagent.New(
				"assistant",
				llmagent.WithModel(interruptIterModel{mdl}),
				llmagent.WithInterruptOnUserMessage(true),
			)
			sessSvc := inmemory.NewSessionService()
			defer sessSvc.Close()

			r := NewRunner(
				"app-draft",
				ag,
				WithSessionService(sessSvc),
				WithPlugins(&steerValidationEventPlugin{
					name: "corrupt-draft",
					fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e == nil {
							return e, nil
						}
						if e.Author == authorUser && q1ID.Load().(string) == "" {
							q1ID.Store(e.ID)
							return e, nil
						}
						if _, ok := e.Extensions[interruptedAssistantExtensionKey]; ok {
							switch mode {
							case "collide-q1-id":
								e.ID = q1ID.Load().(string)
							case "inject-tool-calls":
								e.Choices[0].Message.ToolCalls = newFakeToolCalls("work")
							}
						}
						return e, nil
					},
				}),
			)
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reqID := "req-draft-" + mode
			ch, err := r.Run(
				ctx,
				"u1",
				"s-"+mode,
				model.NewUserMessage("Q1"),
				agent.WithRequestID(reqID),
				agent.WithPersistInterruptedAssistant(true),
			)
			require.NoError(t, err)
			<-firstStarted
			require.NoError(t, EnqueueUserMessage(r, reqID, model.NewUserMessage("Q2")))
			close(releaseFirst)

			evts := drainSteerValidationEvents(t, ch)
			require.EqualValues(t, 1, modelCalls.Load(), "corrupted interrupted draft must block M2")
			hasErr := false
			for _, e := range evts {
				if e.Error != nil {
					hasErr = true
				}
			}
			require.True(t, hasErr)

			sess, err := sessSvc.GetSession(ctx, session.Key{
				AppName:   "app-draft",
				UserID:    "u1",
				SessionID: "s-" + mode,
			})
			require.NoError(t, err)
			q1 := q1ID.Load().(string)
			q1Count := 0
			for _, e := range sess.Events {
				if e.ID == q1 {
					q1Count++
				}
				require.False(t, e.IsToolCallResponse(), "injected draft tool call must not enter session")
			}
			require.Equal(t, 1, q1Count, "colliding draft must not create duplicate Q1 ID")
		})
	}
}

type blockingReadbackSessionService struct {
	*inmemory.SessionService
	appends      atomic.Int32
	onAfterStore func(sess *session.Session, evt *event.Event)
}

func (s *blockingReadbackSessionService) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	evt *event.Event,
	opts ...session.Option,
) error {
	s.appends.Add(1)
	err := s.SessionService.AppendEvent(ctx, sess, evt, opts...)
	if err == nil && s.onAfterStore != nil {
		s.onAfterStore(sess, evt)
	}
	return err
}

func TestRunner_InterruptDeduperSettledAfterReadbackAndInterleaving(t *testing.T) {
	t.Run("sequential redelivery handles confirmed success, fallback success, and terminal readback failure", func(t *testing.T) {
		for _, mode := range []string{"normal-then-fallback", "fallback-twice", "bad-readback-then-fallback"} {
			t.Run(mode, func(t *testing.T) {
				baseSvc := inmemory.NewSessionService()
				defer baseSvc.Close()
				svc := &blockingReadbackSessionService{
					SessionService: baseSvc,
					onAfterStore: func(sess *session.Session, evt *event.Event) {
						if mode == "bad-readback-then-fallback" && evt.IsToolResultResponse() {
							sess.EventMu.Lock()
							if n := len(sess.Events); n > 0 {
								sess.Events[n-1].Choices[0].Message.ToolID = "corrupted-in-storage"
							}
							sess.EventMu.Unlock()
						}
					},
				}
				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(&steerValidationScriptedModel{name: "dedup-model"}),
					llmagent.WithInterruptOnUserMessage(true),
				)
				r := NewRunner("app-dedup", ag, WithSessionService(svc)).(*runner)
				defer r.Close()

				ctx := context.Background()
				key := session.Key{AppName: "app-dedup", UserID: "u1", SessionID: "s-" + mode}
				sess, err := svc.CreateSession(ctx, key, nil)
				require.NoError(t, err)
				q1 := event.NewResponseEvent("inv-1", authorUser, &model.Response{
					Choices: []model.Choice{{Message: model.NewUserMessage("Q1")}},
				})
				require.NoError(t, svc.AppendEvent(ctx, sess, q1))
				svc.appends.Store(0)

				inv := agent.NewInvocation(
					agent.WithInvocationID("inv-1"),
					agent.WithInvocationSession(sess),
					agent.WithInvocationAgent(ag),
					agent.WithInvocationPlugins(r.pluginManager),
				)
				steer.Attach(inv, steer.NewQueue())
				steer.EnableInterrupt(inv)
				deduper := &eventPersistenceDeduper{}

				evt := event.NewResponseEvent("inv-1", "assistant", &model.Response{
					Choices: []model.Choice{{
						Index: 0,
						Message: model.Message{
							Role:     model.RoleTool,
							ToolID:   "call-dedup-1",
							ToolName: "work",
							Content:  `{"ok":true}`,
						},
					}},
				})
				rawCopy := cloneEventPreservingID(evt)

				if mode == "fallback-twice" {
					require.NoError(t, r.persistActiveFallbackEvent(ctx, inv, sess, rawCopy, deduper))
					require.True(t, deduper.isPersisted(evt.ID))
					require.NoError(t, r.persistActiveFallbackEvent(ctx, inv, sess, cloneEventPreservingID(evt), deduper))
					require.EqualValues(t, 1, svc.appends.Load())
					return
				}

				sr := &steerEventReceipt{
					invocation:       inv,
					id:               evt.ID,
					needsPersistence: true,
					needsHistory:     true,
				}
				snapshotEventExpectations(sr, evt)
				loop := &eventLoopContext{
					invocation:            inv,
					sess:                  sess,
					sharedPersistedEvents: deduper,
				}
				applied, ok := r.applyPluginsForLoopEvent(ctx, loop, evt, sr, false, false, false)
				require.True(t, ok)

				persisted, _, forward, _ := r.persistAgentEventForLoop(ctx, loop, sess, applied, sr, true)
				if mode == "normal-then-fallback" {
					require.True(t, persisted)
					require.True(t, forward)
					require.True(t, deduper.isPersisted(evt.ID))
					require.NoError(t, r.persistActiveFallbackEvent(ctx, inv, sess, rawCopy, deduper))
					require.EqualValues(t, 1, svc.appends.Load())
				} else {
					require.False(t, persisted)
					require.False(t, forward)
					require.False(t, deduper.isPersisted(evt.ID), "bad readback must NOT mark deduper persisted")
					err2 := r.persistActiveFallbackEvent(ctx, inv, sess, rawCopy, deduper)
					require.Error(t, err2, "repeat delivery after failed readback must stay terminal error")
					require.EqualValues(t, 1, svc.appends.Load(), "must not issue a second storage write")
				}
			})
		}
	})

	t.Run("concurrent fallback waits while append returned but readback is in flight", func(t *testing.T) {
		for _, corruptStorage := range []bool{false, true} {
			name := "readback-succeeds"
			if corruptStorage {
				name = "readback-fails"
			}
			t.Run(name, func(t *testing.T) {
				baseSvc := inmemory.NewSessionService()
				defer baseSvc.Close()

				appendReturned := make(chan struct{})
				releaseReadback := make(chan struct{})
				var lockOnce sync.Once

				svc := &blockingReadbackSessionService{
					SessionService: baseSvc,
					onAfterStore: func(sess *session.Session, evt *event.Event) {
						if !evt.IsToolResultResponse() {
							return
						}
						lockOnce.Do(func() {
							// Hold sess.EventMu across AppendEvent return so
							// verifyStoredHistory blocks until we release it.
							sess.EventMu.Lock()
							if corruptStorage && len(sess.Events) > 0 {
								sess.Events[len(sess.Events)-1].Choices[0].Message.ToolID = "corrupted-concurrent"
							}
							close(appendReturned)
							go func() {
								<-releaseReadback
								sess.EventMu.Unlock()
							}()
						})
					},
				}

				ag := llmagent.New(
					"assistant",
					llmagent.WithModel(&steerValidationScriptedModel{name: "interleave-model"}),
					llmagent.WithInterruptOnUserMessage(true),
				)
				r := NewRunner("app-interleave", ag, WithSessionService(svc)).(*runner)
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				key := session.Key{AppName: "app-interleave", UserID: "u1", SessionID: "s-" + name}
				sess, err := svc.CreateSession(ctx, key, nil)
				require.NoError(t, err)
				q1 := event.NewResponseEvent("inv-1", authorUser, &model.Response{
					Choices: []model.Choice{{Message: model.NewUserMessage("Q1")}},
				})
				require.NoError(t, svc.AppendEvent(ctx, sess, q1))
				svc.appends.Store(0)

				inv := agent.NewInvocation(
					agent.WithInvocationID("inv-1"),
					agent.WithInvocationSession(sess),
					agent.WithInvocationAgent(ag),
					agent.WithInvocationPlugins(r.pluginManager),
				)
				steer.Attach(inv, steer.NewQueue())
				steer.EnableInterrupt(inv)
				deduper := &eventPersistenceDeduper{}

				evt := event.NewResponseEvent("inv-1", "assistant", &model.Response{
					Choices: []model.Choice{{
						Index: 0,
						Message: model.Message{
							Role:     model.RoleTool,
							ToolID:   "call-conc-1",
							ToolName: "work",
							Content:  `{"ok":true}`,
						},
					}},
				})
				rawCopy := cloneEventPreservingID(evt)

				sr := &steerEventReceipt{
					invocation:       inv,
					id:               evt.ID,
					needsPersistence: true,
					needsHistory:     true,
				}
				snapshotEventExpectations(sr, evt)
				loop := &eventLoopContext{
					invocation:            inv,
					sess:                  sess,
					sharedPersistedEvents: deduper,
				}
				applied, ok := r.applyPluginsForLoopEvent(ctx, loop, evt, sr, false, false, false)
				require.True(t, ok)

				primaryDone := make(chan bool, 1)
				go func() {
					persisted, _, _, _ := r.persistAgentEventForLoop(ctx, loop, sess, applied, sr, true)
					primaryDone <- persisted
				}()

				<-appendReturned
				// AppendEvent has returned, but readback is still blocked:
				// deduper must NOT report persisted yet, and concurrent fallback
				// must block waiting for readback rather than returning early.
				require.False(t, deduper.isPersisted(evt.ID))

				fallbackDone := make(chan error, 1)
				go func() {
					fallbackDone <- r.persistActiveFallbackEvent(
						appender.WithDedupeKey(ctx, rawCopy.ID, evt.ID),
						inv,
						sess,
						rawCopy,
						deduper,
					)
				}()

				select {
				case err := <-fallbackDone:
					t.Fatalf("fallback returned prematurely while readback was still in flight: %v", err)
				case <-time.After(60 * time.Millisecond):
				}

				close(releaseReadback)
				primaryPersisted := <-primaryDone
				fallbackErr := <-fallbackDone

				if corruptStorage {
					require.False(t, primaryPersisted)
					require.Error(t, fallbackErr)
					require.False(t, deduper.isPersisted(evt.ID))
				} else {
					require.True(t, primaryPersisted)
					require.NoError(t, fallbackErr)
					require.True(t, deduper.isPersisted(evt.ID))
				}
				require.EqualValues(t, 1, svc.appends.Load(), "storage must be written exactly once")
			})
		}
	})
}

func TestRunner_InterruptModelInterruptedEmptyOriginalFieldGuard(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*event.Event)
		wantErr bool
	}{
		{
			name: "forge-empty-response-id",
			mutate: func(e *event.Event) {
				e.Response.ID = "forged-resp-id"
			},
			wantErr: true,
		},
		{
			name: "forge-empty-parent-invocation-id",
			mutate: func(e *event.Event) {
				e.ParentInvocationID = "forged-parent-inv"
			},
			wantErr: true,
		},
		{
			name: "rewrite-public-event-id-keeps-empty-correlation-fields",
			mutate: func(e *event.Event) {
				e.ID = "renamed-public-marker-id"
			},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := event.New(
				"inv-marker",
				"assistant",
				event.WithObject(model.ObjectTypeModelInterrupted),
			)
			orig.RequestID = "req-1"
			orig.Response = &model.Response{
				ID:     "", // empty before first frame
				Object: model.ObjectTypeModelInterrupted,
			}
			orig.ParentInvocationID = ""

			sr := &steerEventReceipt{id: orig.ID}
			snapshotEventExpectations(sr, orig)

			candidate := cloneEventPreservingID(orig)
			tc.mutate(candidate)
			err := sr.validateAfterPlugins(candidate)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, "renamed-public-marker-id", candidate.ID)
			}
		})
	}
}

func TestRunner_InterruptQueuedUserMessageThreePointConsistency(t *testing.T) {
	cases := []struct {
		name         string
		pluginFn     func(q1ID string, e *event.Event)
		hookFn       func(q1ID string, c *session.AppendEventContext, next func() error) error
		wantModels   int32
		wantQ2Text   string
		wantClientQ2 bool
	}{
		{
			name: "plugin-mutates-consumed-to-pending",
			pluginFn: func(_ string, e *event.Event) {
				e.Extensions[steer.ExtensionKeyQueuedUserMessage] = json.RawMessage(`{"status":"pending"}`)
			},
			wantModels:   1,
			wantClientQ2: false,
		},
		{
			name: "plugin-mutates-consumed-to-invalid-json",
			pluginFn: func(_ string, e *event.Event) {
				e.Extensions[steer.ExtensionKeyQueuedUserMessage] = json.RawMessage(`{invalid`)
			},
			wantModels:   1,
			wantClientQ2: false,
		},
		{
			name: "plugin-deletes-extension-restores-consumed",
			pluginFn: func(_ string, e *event.Event) {
				delete(e.Extensions, steer.ExtensionKeyQueuedUserMessage)
				e.Extensions["custom.trace"] = json.RawMessage(`"kept"`)
			},
			wantModels:   2,
			wantQ2Text:   "Q2",
			wantClientQ2: true,
		},
		{
			name: "hook-inplace-consumed-to-pending",
			hookFn: func(_ string, c *session.AppendEventContext, next func() error) error {
				c.Event.Extensions[steer.ExtensionKeyQueuedUserMessage] = json.RawMessage(`{"status":"pending"}`)
				return next()
			},
			wantModels:   1,
			wantClientQ2: false,
		},
		{
			name: "hook-copy-consumed-to-pending",
			hookFn: func(_ string, c *session.AppendEventContext, next func() error) error {
				cloned := cloneEventPreservingID(c.Event)
				cloned.Extensions[steer.ExtensionKeyQueuedUserMessage] = json.RawMessage(`{"status":"pending"}`)
				c.Event = cloned
				return next()
			},
			wantModels:   1,
			wantClientQ2: false,
		},
		{
			name: "hook-drops-extension",
			hookFn: func(_ string, c *session.AppendEventContext, next func() error) error {
				delete(c.Event.Extensions, steer.ExtensionKeyQueuedUserMessage)
				return next()
			},
			wantModels:   1,
			wantClientQ2: false,
		},
		{
			name: "hook-early-id-collision-with-q1",
			hookFn: func(q1ID string, c *session.AppendEventContext, next func() error) error {
				c.Event.ID = q1ID
				return next()
			},
			wantModels:   1,
			wantClientQ2: false,
		},
		{
			name: "hook-late-id-mutation-after-next",
			hookFn: func(q1ID string, c *session.AppendEventContext, next func() error) error {
				if err := next(); err != nil {
					return err
				}
				c.Event.ID = q1ID
				return nil
			},
			wantModels:   1,
			wantClientQ2: false,
		},
		{
			name: "hook-legal-content-redaction-safe-q2",
			hookFn: func(_ string, c *session.AppendEventContext, next func() error) error {
				c.Event.Choices[0].Message.Content = "safe-Q2"
				c.Event.Extensions["custom.biz"] = json.RawMessage(`"ok"`)
				return next()
			},
			wantModels:   2,
			wantQ2Text:   "safe-Q2",
			wantClientQ2: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var q1ID atomic.Value
			q1ID.Store("")
			var m2SawQ2 atomic.Value
			m2SawQ2.Store("")

			firstStarted := make(chan struct{})
			releaseFirst := make(chan struct{})
			var modelCalls atomic.Int32
			mdl := &interruptTestModel{
				generate: func(ctx context.Context, call int) model.Seq[*model.Response] {
					modelCalls.Add(1)
					return func(yield func(*model.Response) bool) {
						if call == 1 {
							if !yield(&model.Response{
								ID:        "resp-1",
								IsPartial: true,
								Choices: []model.Choice{{
									Index: 0,
									Delta: model.Message{Role: model.RoleAssistant, Content: "working"},
								}},
							}) {
								return
							}
							close(firstStarted)
							select {
							case <-ctx.Done():
							case <-releaseFirst:
							}
							return
						}
						yield(&model.Response{
							ID:   "resp-2",
							Done: true,
							Choices: []model.Choice{{
								Index:   0,
								Message: model.NewAssistantMessage("done-2"),
							}},
						})
					}
				},
			}
			ag := llmagent.New(
				"assistant",
				llmagent.WithModel(interruptIterModel{mdl}),
				llmagent.WithInterruptOnUserMessage(true),
			)

			var sessOpts []inmemory.ServiceOpt
			if tc.hookFn != nil {
				sessOpts = append(sessOpts, inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if c.Event != nil && len(c.Event.Extensions[steer.ExtensionKeyQueuedUserMessage]) > 0 {
						return tc.hookFn(q1ID.Load().(string), c, next)
					}
					return next()
				}))
			}
			sessSvc := inmemory.NewSessionService(sessOpts...)
			defer sessSvc.Close()

			r := NewRunner(
				"app-q2-check",
				ag,
				WithSessionService(sessSvc),
				WithPlugins(&steerValidationEventPlugin{
					name: "q2-plugin",
					fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e == nil {
							return e, nil
						}
						if e.Author == authorUser && len(e.Extensions[steer.ExtensionKeyQueuedUserMessage]) == 0 && q1ID.Load().(string) == "" {
							q1ID.Store(e.ID)
							return e, nil
						}
						if tc.pluginFn != nil && len(e.Extensions[steer.ExtensionKeyQueuedUserMessage]) > 0 {
							tc.pluginFn(q1ID.Load().(string), e)
						}
						return e, nil
					},
				}),
			)
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reqID := "req-q2-" + tc.name
			ch, err := r.Run(ctx, "u1", "s-"+tc.name, model.NewUserMessage("Q1"), agent.WithRequestID(reqID))
			require.NoError(t, err)
			<-firstStarted
			require.NoError(t, EnqueueUserMessage(r, reqID, model.NewUserMessage("Q2")))
			close(releaseFirst)

			evts := drainSteerValidationEvents(t, ch)
			require.Equal(t, tc.wantModels, modelCalls.Load())

			q1 := q1ID.Load().(string)
			var clientQ2 *event.Event
			for _, e := range evts {
				if e != nil && len(e.Extensions[steer.ExtensionKeyQueuedUserMessage]) > 0 {
					clientQ2 = e
				}
			}
			if tc.wantClientQ2 {
				require.NotNil(t, clientQ2)
				require.NotEqual(t, q1, clientQ2.ID)
				require.True(t, hasConsumedQueuedUserStatus(clientQ2))
				reqs := mdl.snapshot()
				require.Len(t, reqs, 2)
				lastMsg := reqs[1][len(reqs[1])-1]
				m2SawQ2.Store(lastMsg.Content)
				require.Equal(t, tc.wantQ2Text, m2SawQ2.Load())
			} else {
				require.Nil(t, clientQ2, "corrupted Q2 must never be emitted to client")
			}

			// Verify no duplicate Q1 ID entered built-in session storage.
			sess, err := sessSvc.GetSession(ctx, session.Key{
				AppName:   "app-q2-check",
				UserID:    "u1",
				SessionID: "s-" + tc.name,
			})
			require.NoError(t, err)
			q1Count := 0
			for _, e := range sess.Events {
				if e.ID == q1 {
					q1Count++
				}
			}
			require.Equal(t, 1, q1Count)
		})
	}
}
