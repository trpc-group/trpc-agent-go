//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestEmitFunctionResponseEventAndWait_SingleOwnerDeadlineAndNotice(t *testing.T) {
	makeEvt := func(invID, id string) *event.Event {
		evt := event.NewResponseEvent(invID, "agent", &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewToolMessage("call-1", "work", "raw")}},
		})
		evt.ID = id
		return evt
	}

	t.Run("emit_deadline_persists_via_retained_appender_after_clear", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-emit-dl"))
		var persistedID string
		var calls atomic.Int32
		appender.Attach(inv, func(callCtx context.Context, e *event.Event) error {
			require.NoError(t, callCtx.Err(), "fallback append ctx must be live")
			calls.Add(1)
			persistedID = e.ID
			return nil
		})
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		ctx = appender.Retain(ctx, inv)
		appender.Clear(inv)

		ch := make(chan *event.Event, 1)
		evt := makeEvt("inv-emit-dl", "evt-retained")
		got, err := emitFunctionResponseEventAndWait(ctx, inv, ch, evt)
		require.Nil(t, got)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 1, calls.Load())
		require.Equal(t, "evt-retained", persistedID)
		require.Empty(t, ch, "failed EmitEvent must not enqueue event")
	})

	t.Run("emit_deadline_slow_plugin_gets_fresh_append_budget", func(t *testing.T) {
		var pluginCalls, appendCalls atomic.Int32
		pm, err := plugin.NewManager(&hookPlugin{
			name: "slow-redact",
			reg: func(r *plugin.Registry) {
				r.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					pluginCalls.Add(1)
					time.Sleep(1100 * time.Millisecond)
					e.Choices[0].Message.Content = "masked"
					return e, nil
				})
			},
		})
		require.NoError(t, err)

		svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			if err := c.Context.Err(); err != nil {
				return err
			}
			if c.Event != nil && c.Event.IsToolResultResponse() {
				appendCalls.Add(1)
			}
			return next()
		}))
		defer svc.Close()
		sess, err := svc.CreateSession(context.Background(), session.Key{AppName: "app", UserID: "u", SessionID: "s"}, nil)
		require.NoError(t, err)
		userEvt := event.NewResponseEvent("inv-slow-plug", "user", &model.Response{
			Choices: []model.Choice{{Message: model.NewUserMessage("go")}},
		})
		require.NoError(t, svc.AppendEvent(context.Background(), sess, userEvt))

		inv := agent.NewInvocation(
			agent.WithInvocationID("inv-slow-plug"),
			agent.WithInvocationPlugins(pm),
			agent.WithInvocationSession(sess),
			agent.WithInvocationSessionService(svc),
		)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		evt := makeEvt("inv-slow-plug", "evt-slow-plug")
		agent.InjectIntoEvent(inv, evt)
		require.NoError(t, persistFunctionResponseAfterDeadline(ctx, inv, evt))
		require.EqualValues(t, 1, pluginCalls.Load())
		require.EqualValues(t, 1, appendCalls.Load())
		stored, err := svc.GetSession(context.Background(), session.Key{AppName: "app", UserID: "u", SessionID: "s"})
		require.NoError(t, err)
		require.Len(t, stored.Events, 2)
		require.Equal(t, "masked", stored.Events[1].Choices[0].Message.Content)
	})

	t.Run("emit_cancel_does_not_trigger_fallback", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-cancel"))
		var calls atomic.Int32
		appender.Attach(inv, func(context.Context, *event.Event) error {
			calls.Add(1)
			return nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ch := make(chan *event.Event, 1)
		got, err := emitFunctionResponseEventAndWait(ctx, inv, ch, makeEvt("inv-cancel", "evt-cancel"))
		require.Nil(t, got)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, calls.Load())
	})

	t.Run("notice_wait_deadline_uses_ctx_done_without_running_fallback", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-notice-dl"))
		var fallbackCalls atomic.Int32
		appender.Attach(inv, func(context.Context, *event.Event) error {
			fallbackCalls.Add(1)
			return nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		ch := make(chan *event.Event, 1)
		evt := makeEvt("inv-notice-dl", "evt-notice-dl")
		got, err := emitFunctionResponseEventAndWait(ctx, inv, ch, evt)
		require.Nil(t, got)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Zero(t, fallbackCalls.Load(), "EmitEvent succeeded so consumer owns persistence")
		require.Len(t, ch, 1)
	})

	t.Run("legacy_notice_wait_timeout_matches_deadline_presence", func(t *testing.T) {
		require.Equal(t, funcRespCompletionTimeout, legacyNoticeWaitTimeout(context.Background()))
		dlCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.Equal(t, agent.WaitNoticeWithoutTimeout, legacyNoticeWaitTimeout(dlCtx))
	})

	t.Run("notice_wait_uses_pre_emit_event_id", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-orig-id"))
		appender.Attach(inv, func(context.Context, *event.Event) error { return nil })
		ch := make(chan *event.Event, 1)
		evt := makeEvt("inv-orig-id", "original-id")
		done := make(chan error, 1)
		go func() {
			_, err := emitFunctionResponseEventAndWait(context.Background(), inv, ch, evt)
			done <- err
		}()
		got := <-ch
		// Consumer mutates got.ID concurrently before notifying the original key.
		orig := got.ID
		got.ID = "rewritten-id"
		require.NoError(t, inv.NotifyCompletion(context.Background(), agent.GetAppendEventNoticeKey(orig)))
		require.NoError(t, <-done)
	})
}

func TestPersistParallelPerCallResultAfterDeadline_Helpers(t *testing.T) {
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	ctxDL, cancelDL := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDL()

	makeResult := func(id string) toolResult {
		e := event.NewResponseEvent("inv", "agent", &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewToolMessage(id, "work", "ok")}},
		})
		e.ID = id
		return toolResult{index: 0, event: e}
	}

	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(ctxDL, context.DeadlineExceeded, toolResult{}))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(ctxDL, context.DeadlineExceeded, toolResult{unstarted: true, event: makeResult("u").event}))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(ctxCancel, context.Canceled, makeResult("c")))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(ctxDL, errors.New("other"), makeResult("o")))
	require.True(t, shouldPersistParallelPerCallResultAfterDeadline(ctxDL, context.DeadlineExceeded, makeResult("dl")))

	// Exercise AfterToolMessages hook error path.
	pmErr, err := plugin.NewManager(&hookPlugin{
		name: "after-tool-err",
		reg: func(r *plugin.Registry) {
			r.AfterToolMessages(func(context.Context, *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
				return nil, errors.New("hook failed")
			})
		},
	})
	require.NoError(t, err)
	invErr := agent.NewInvocation(agent.WithInvocationID("inv-hook-err"), agent.WithInvocationPlugins(pmErr))
	var hookErrAppends atomic.Int32
	appender.Attach(invErr, func(context.Context, *event.Event) error {
		hookErrAppends.Add(1)
		return nil
	})
	p := NewFunctionCallResponseProcessor(true, nil)
	p.persistParallelPerCallResultAfterDeadline(ctxDL, invErr, &model.Request{}, &model.Response{}, makeResult("e1"))
	require.Zero(t, hookErrAppends.Load())

	// Exercise retained-appender success path and persist error logging path.
	invOK := agent.NewInvocation(agent.WithInvocationID("inv-par-ok"))
	var okCalls atomic.Int32
	appender.Attach(invOK, func(callCtx context.Context, _ *event.Event) error {
		require.NoError(t, callCtx.Err())
		if okCalls.Add(1) == 2 {
			return errors.New("storage error")
		}
		return nil
	})
	retained := appender.Retain(ctxDL, invOK)
	appender.Clear(invOK)
	p.persistParallelPerCallResultAfterDeadline(retained, invOK, &model.Request{}, &model.Response{}, makeResult("e2"))
	p.persistParallelPerCallResultAfterDeadline(retained, invOK, &model.Request{}, &model.Response{}, makeResult("e3"))
	require.EqualValues(t, 2, okCalls.Load())

	// Exercise panic recovery in both persistFunctionResponseAfterDeadline
	// (storage panic) and persistParallelPerCallResultAfterDeadline (hook panic).
	invPanicStore := agent.NewInvocation(agent.WithInvocationID("inv-panic-store"))
	appender.Attach(invPanicStore, func(context.Context, *event.Event) error {
		panic("storage panic")
	})
	require.NotPanics(t, func() {
		err := persistFunctionResponseAfterDeadline(ctxDL, invPanicStore, makeResult("p1").event)
		require.ErrorContains(t, err, "storage panic")
	})

	pmPanic, err := plugin.NewManager(&hookPlugin{
		name: "after-tool-panic",
		reg: func(r *plugin.Registry) {
			r.AfterToolMessages(func(context.Context, *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
				panic("after-tool panic")
			})
		},
	})
	require.NoError(t, err)
	invPanicHook := agent.NewInvocation(agent.WithInvocationID("inv-panic-hook"), agent.WithInvocationPlugins(pmPanic))
	require.NotPanics(t, func() {
		p.persistParallelPerCallResultAfterDeadline(ctxDL, invPanicHook, &model.Request{}, &model.Response{}, makeResult("p2"))
	})

	// Exercise isPersistableToolResultEvent and Flow fallback WithDedupeKey
	// propagation when provider omitted ToolCall.ID (ToolID == "").
	require.False(t, isPersistableToolResultEvent(nil))
	require.False(t, isPersistableToolResultEvent(&event.Event{}))
	require.False(t, isPersistableToolResultEvent(&event.Event{
		Response: &model.Response{
			Object:    model.ObjectTypeToolResponse,
			IsPartial: true,
			Choices:   []model.Choice{{Message: model.Message{Role: model.RoleTool, Content: "chunk"}}},
		},
	}))
	require.False(t, isPersistableToolResultEvent(&event.Event{
		Response: &model.Response{
			Object:  model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("hi")}},
		},
	}))
	require.False(t, isPersistableToolResultEvent(&event.Event{
		Response: &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("not-tool-role")}},
		},
	}))
	emptyIDToolEvt := event.NewResponseEvent("inv-empty-tid", "worker", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.Message{Role: model.RoleTool, ToolName: "work", Content: "answer"},
		}},
	})
	emptyIDToolEvt.ID = "orig-empty-tid"
	require.True(t, isPersistableToolResultEvent(emptyIDToolEvt))

	invEmptyTID := agent.NewInvocation(agent.WithInvocationID("inv-empty-tid"))
	var capturedKey string
	appender.Attach(invEmptyTID, func(callCtx context.Context, _ *event.Event) error {
		capturedKey = appender.DedupeKey(callCtx)
		return nil
	})
	require.NoError(t, persistFunctionResponseAfterDeadline(ctxDL, invEmptyTID, emptyIDToolEvt))
	require.Equal(t, "orig-empty-tid", capturedKey)
}
