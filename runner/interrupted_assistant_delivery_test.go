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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

type pacedTextStreamAgent struct {
	mockAgent
	input        chan *event.Event
	invocationID string
}

func (a *pacedTextStreamAgent) Run(
	_ context.Context,
	inv *agent.Invocation,
) (<-chan *event.Event, error) {
	a.invocationID = inv.InvocationID
	return a.input, nil
}

func sendPartialTextDelta(
	t *testing.T,
	ctx context.Context,
	ch chan<- *event.Event,
	invocationID string,
	author string,
	content string,
) {
	t.Helper()
	evt := event.NewResponseEvent(invocationID, author, &model.Response{
		ID:        "reply",
		Object:    model.ObjectTypeChatCompletionChunk,
		IsPartial: true,
		Choices: []model.Choice{{
			Index: 0,
			Delta: model.Message{
				Role:    model.RoleAssistant,
				Content: content,
			},
		}},
	})
	select {
	case ch <- evt:
	case <-ctx.Done():
		t.Fatal("runner did not accept partial delta before context done")
	}
}

func TestRunner_CancelPersistsOnlyDeliveredAssistantText(t *testing.T) {
	tests := []struct {
		name           string
		inputBuffer    int
		sentChunks     []string
		receiveBefore  int
		drainExpected  []string
		wantSavedEvent bool
		wantSavedText  string
	}{
		{
			name:           "unbuffered cancel while second send is blocked",
			inputBuffer:    0,
			sentChunks:     []string{"alpha", " beta"},
			receiveBefore:  1,
			drainExpected:  nil,
			wantSavedEvent: true,
			wantSavedText:  "alpha",
		},
		{
			name:           "unbuffered cancel while first send is blocked",
			inputBuffer:    0,
			sentChunks:     []string{"alpha"},
			receiveBefore:  0,
			drainExpected:  nil,
			wantSavedEvent: false,
		},
		{
			name:           "unbuffered both sends delivered before cancel",
			inputBuffer:    0,
			sentChunks:     []string{"alpha", " beta"},
			receiveBefore:  2,
			drainExpected:  nil,
			wantSavedEvent: true,
			wantSavedText:  "alpha beta",
		},
		{
			name:           "buffered output full on second chunk when cancelled",
			inputBuffer:    1,
			sentChunks:     []string{"alpha", " beta"},
			receiveBefore:  0,
			drainExpected:  []string{"alpha"},
			wantSavedEvent: true,
			wantSavedText:  "alpha",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()

			svc := sessioninmemory.NewSessionService()
			ag := &pacedTextStreamAgent{
				mockAgent: mockAgent{name: "writer"},
				input:     make(chan *event.Event, tt.inputBuffer),
			}
			r := NewRunner(
				"app",
				ag,
				WithSessionService(svc),
				WithPersistInterruptedAssistant(true),
			)
			defer func() {
				require.NoError(t, r.Close())
			}()

			out, err := r.Run(
				ctx,
				"user",
				"sess",
				model.NewUserMessage("start"),
				agent.WithRequestID("req"),
			)
			require.NoError(t, err)
			require.Equal(t, tt.inputBuffer, cap(out))

			received := 0
			for i, chunk := range tt.sentChunks {
				sendPartialTextDelta(t, ctx, ag.input, ag.invocationID, "writer", chunk)
				if received < tt.receiveBefore {
					got, ok := <-out
					require.True(t, ok)
					require.Equal(t, chunk, got.Choices[0].Delta.Content)
					received++
					continue
				}
				// Wait for the buffered slot to fill before sending the chunk that blocks.
				if tt.inputBuffer > 0 && i < len(tt.sentChunks)-1 {
					require.Eventually(t, func() bool {
						return len(out) == tt.inputBuffer
					}, 2*time.Second, time.Millisecond)
				}
			}

			mr, ok := r.(ManagedRunner)
			require.True(t, ok)
			// Wait until the runner reaches the blocked emit before cancelling.
			require.Eventually(t, func() bool {
				status, running := mr.RunStatus("req")
				return running && status.EventCount == len(tt.sentChunks)
			}, 2*time.Second, time.Millisecond)
			require.True(t, mr.Cancel("req"))
			require.Eventually(t, func() bool {
				_, running := mr.RunStatus("req")
				return !running
			}, 4*time.Second, time.Millisecond)

			var drained []string
			for evt := range out {
				if evt != nil && evt.Response != nil && evt.IsPartial && len(evt.Choices) > 0 {
					drained = append(drained, evt.Choices[0].Delta.Content)
				}
			}
			require.Equal(t, tt.drainExpected, drained)

			sess, err := svc.GetSession(
				ctx,
				session.Key{AppName: "app", UserID: "user", SessionID: "sess"},
			)
			require.NoError(t, err)
			require.NotNil(t, sess)
			if !tt.wantSavedEvent {
				require.Len(t, sess.Events, 1)
				require.True(t, sess.Events[0].IsUserMessage())
				return
			}
			require.Len(t, sess.Events, 2)
			require.Equal(t, tt.wantSavedText, sess.Events[1].Choices[0].Message.Content)
		})
	}
}

func TestRunner_CancelBlockedSendRunsEventPluginOnceOnDeliveredText(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	p := &testPlugin{
		name: "append-bang-once",
		reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(
				_ context.Context,
				_ *agent.Invocation,
				e *event.Event,
			) (*event.Event, error) {
				if e == nil || e.Response == nil {
					return e, nil
				}
				for i := range e.Response.Choices {
					if e.IsPartial {
						e.Response.Choices[i].Delta.Content += "!"
						continue
					}
					e.Response.Choices[i].Message.Content += "!"
				}
				return e, nil
			})
		},
	}

	svc := sessioninmemory.NewSessionService()
	ag := &pacedTextStreamAgent{
		mockAgent: mockAgent{name: "writer"},
		input:     make(chan *event.Event),
	}
	r := NewRunner(
		"app",
		ag,
		WithSessionService(svc),
		WithPlugins(p),
		WithPersistInterruptedAssistant(true),
	)
	defer func() {
		require.NoError(t, r.Close())
	}()

	out, err := r.Run(
		ctx,
		"user",
		"sess-plugin",
		model.NewUserMessage("start"),
		agent.WithRequestID("req-plugin"),
	)
	require.NoError(t, err)

	sendPartialTextDelta(t, ctx, ag.input, ag.invocationID, "writer", "alpha")
	first, ok := <-out
	require.True(t, ok)
	require.Equal(t, "alpha!", first.Choices[0].Delta.Content)

	sendPartialTextDelta(t, ctx, ag.input, ag.invocationID, "writer", " beta")

	mr, ok := r.(ManagedRunner)
	require.True(t, ok)
	require.Eventually(t, func() bool {
		status, running := mr.RunStatus("req-plugin")
		return running && status.EventCount == 2
	}, 2*time.Second, time.Millisecond)
	require.True(t, mr.Cancel("req-plugin"))
	require.Eventually(t, func() bool {
		_, running := mr.RunStatus("req-plugin")
		return !running
	}, 4*time.Second, time.Millisecond)

	_, open := <-out
	require.False(t, open)

	sess, err := svc.GetSession(
		ctx,
		session.Key{AppName: "app", UserID: "user", SessionID: "sess-plugin"},
	)
	require.NoError(t, err)
	require.Len(t, sess.Events, 2)
	require.Equal(t, "alpha!", sess.Events[1].Choices[0].Message.Content)
}

func TestRunner_CancelPersistsDeliveredAssistantDeltaWithStateDelta(t *testing.T) {
	tests := []struct {
		name       string
		runOpts    []agent.RunOption
		sendSecond bool
	}{
		{
			name:       "forwarded partial with state delta and blocked next chunk",
			sendSecond: true,
		},
		{
			name:    "StreamModeUpdates partial with state delta",
			runOpts: []agent.RunOption{agent.WithStreamMode(agent.StreamModeUpdates)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()

			p := &testPlugin{
				name: "attach-state-delta",
				reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(
						_ context.Context,
						_ *agent.Invocation,
						e *event.Event,
					) (*event.Event, error) {
						if e != nil && e.Response != nil && e.IsPartial {
							e.StateDelta = map[string][]byte{"step": []byte("1")}
						}
						return e, nil
					})
				},
			}

			svc := sessioninmemory.NewSessionService()
			ag := &pacedTextStreamAgent{
				mockAgent: mockAgent{name: "writer"},
				input:     make(chan *event.Event),
			}
			r := NewRunner(
				"app",
				ag,
				WithSessionService(svc),
				WithPlugins(p),
				WithPersistInterruptedAssistant(true),
			)
			defer func() {
				require.NoError(t, r.Close())
			}()

			opts := append([]agent.RunOption{agent.WithRequestID("req-state")}, tt.runOpts...)
			out, err := r.Run(ctx, "user", "sess-state", model.NewUserMessage("start"), opts...)
			require.NoError(t, err)

			sendPartialTextDelta(t, ctx, ag.input, ag.invocationID, "writer", "alpha")
			wantEvents := 1
			if tt.sendSecond {
				first, ok := <-out
				require.True(t, ok)
				require.Equal(t, "alpha", first.Choices[0].Delta.Content)
				first.IsPartial = false
				first.Choices = []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("mutated by caller"),
				}}
				sendPartialTextDelta(t, ctx, ag.input, ag.invocationID, "writer", " beta")
				wantEvents = 2
			}

			mr, ok := r.(ManagedRunner)
			require.True(t, ok)
			require.Eventually(t, func() bool {
				status, running := mr.RunStatus("req-state")
				return running && status.EventCount == wantEvents
			}, 2*time.Second, time.Millisecond)
			require.True(t, mr.Cancel("req-state"))
			require.Eventually(t, func() bool {
				_, running := mr.RunStatus("req-state")
				return !running
			}, 4*time.Second, time.Millisecond)

			for range out {
			}

			sess, err := svc.GetSession(
				ctx,
				session.Key{AppName: "app", UserID: "user", SessionID: "sess-state"},
			)
			require.NoError(t, err)
			require.Equal(t, []byte("1"), sess.State["step"])
			require.Len(t, sess.Events, 2)
			require.Equal(t, "alpha", sess.Events[1].Choices[0].Message.Content)
		})
	}
}

func TestRunner_CancelSkipsInterruptedDeltaPromotedToPersistedReply(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	p := &testPlugin{
		name: "promote-partial-to-complete",
		reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(
				_ context.Context,
				_ *agent.Invocation,
				e *event.Event,
			) (*event.Event, error) {
				if e == nil || e.Response == nil || !e.IsPartial {
					return e, nil
				}
				promoted := e.Clone()
				promoted.ID = "promoted-reply"
				promoted.Object = model.ObjectTypeChatCompletion
				promoted.Done = true
				promoted.IsPartial = false
				promoted.Choices = []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("alpha complete"),
				}}
				return promoted, nil
			})
		},
	}

	svc := sessioninmemory.NewSessionService()
	ag := &pacedTextStreamAgent{
		mockAgent: mockAgent{name: "writer"},
		input:     make(chan *event.Event),
	}
	r := NewRunner(
		"app",
		ag,
		WithSessionService(svc),
		WithPlugins(p),
		WithPersistInterruptedAssistant(true),
	)
	defer func() {
		require.NoError(t, r.Close())
	}()

	out, err := r.Run(
		ctx,
		"user",
		"sess-promoted",
		model.NewUserMessage("start"),
		agent.WithRequestID("req-promoted"),
	)
	require.NoError(t, err)

	sendPartialTextDelta(t, ctx, ag.input, ag.invocationID, "writer", "alpha")
	got, ok := <-out
	require.True(t, ok)
	require.False(t, got.IsPartial)
	require.Equal(t, "alpha complete", got.Choices[0].Message.Content)

	mr, ok := r.(ManagedRunner)
	require.True(t, ok)
	require.True(t, mr.Cancel("req-promoted"))
	require.Eventually(t, func() bool {
		_, running := mr.RunStatus("req-promoted")
		return !running
	}, 4*time.Second, time.Millisecond)

	for range out {
	}

	sess, err := svc.GetSession(
		ctx,
		session.Key{AppName: "app", UserID: "user", SessionID: "sess-promoted"},
	)
	require.NoError(t, err)
	require.Len(t, sess.Events, 2)
	require.Equal(t, "alpha complete", sess.Events[1].Choices[0].Message.Content)
}
