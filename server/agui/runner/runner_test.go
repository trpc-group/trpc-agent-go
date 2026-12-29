//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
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
	"sync"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	agentevent "trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	toolcallidplugin "trpc.group/trpc-go/trpc-agent-go/plugin/toolcallid"
	baserunner "trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/aggregator"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/internal/multimodal"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/internal/source"
	aguitool "trpc.group/trpc-go/trpc-agent-go/server/agui/internal/tool"
	aguitrack "trpc.group/trpc-go/trpc-agent-go/server/agui/internal/track"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/translator"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestNew(t *testing.T) {
	r := New(nil)
	assert.NotNil(t, r)
	runner, ok := r.(*runner)
	assert.True(t, ok)

	assert.NotNil(t, runner.runAgentInputHook)
	assert.NotNil(t, runner.stateResolver)
	trans, err := runner.translatorFactory(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	assert.NoError(t, err)
	assert.NotNil(t, trans)
	expected, err := translator.New(context.Background(), "", "")
	assert.NoError(t, err)
	assert.IsType(t, expected, trans)
	assert.NotNil(t, runner.runOptionResolver)
	assert.False(t, runner.toolResultInputTranslationEnabled)
	assert.False(t, runner.toolCallDeltaStreamingEnabled)
	assert.False(t, runner.streamingToolResultActivityEnabled)
	assert.False(t, runner.eventSourceMetadataEnabled)
	userID, err := runner.userIDResolver(context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	assert.NoError(t, err)
	assert.Equal(t, "user", userID)
}

func TestWithRunHookAppends(t *testing.T) {
	var called int
	hook := func(context.Context, *Run) error {
		called++
		return nil
	}
	opts := NewOptions(WithRunHook(hook), WithRunHook(nil), WithRunHook(hook))
	require.Len(t, opts.RunHooks, 2)
	require.NoError(t, opts.RunHooks[0](context.Background(), nil))
	require.NoError(t, opts.RunHooks[1](context.Background(), nil))
	assert.Equal(t, 2, called)
}

func TestRunFromContextUnavailableWithoutRun(t *testing.T) {
	run, ok := RunFromContext(context.Background())
	assert.False(t, ok)
	assert.Nil(t, run)
}

func TestRunContextHelpersHandleNilInputs(t *testing.T) {
	ctx := newRunContext(nil, nil)
	require.NotNil(t, ctx)
	run, ok := RunFromContext(ctx)
	assert.False(t, ok)
	assert.Nil(t, run)
	run, ok = RunFromContext(nil)
	assert.False(t, ok)
	assert.Nil(t, run)
}

func TestRunInputReturnsNilWhenUnavailable(t *testing.T) {
	var run *Run
	assert.Nil(t, run.Input())
	run = newRun(nil, nil, nil)
	assert.Nil(t, run.Input())
}

func TestRunEmitWaitsForReplyAfterEventEnqueued(t *testing.T) {
	emit := make(chan hookEvent, 1)
	done := make(chan struct{})
	run := newRun(&adapter.RunAgentInput{}, emit, done)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- run.Emit(ctx, aguievents.NewCustomEvent("background.report"))
	}()
	var req hookEvent
	select {
	case req = <-emit:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for hook event")
	}
	cancel()
	select {
	case err := <-errCh:
		require.FailNowf(t, "emit returned before event reply", "%v", err)
	case <-time.After(20 * time.Millisecond):
	}
	req.reply <- nil
	require.NoError(t, <-errCh)
}

func TestRunEmitRejectsInvalidStates(t *testing.T) {
	custom := aguievents.NewCustomEvent("background.report")
	var run *Run
	assert.ErrorIs(t, run.Emit(context.Background(), custom), errRunClosed)
	done := make(chan struct{})
	close(done)
	run = newRun(&adapter.RunAgentInput{}, make(chan hookEvent, 1), done)
	assert.ErrorIs(t, run.Emit(context.Background(), custom), errRunClosed)
	run = newRun(&adapter.RunAgentInput{}, make(chan hookEvent, 1), make(chan struct{}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, run.Emit(ctx, custom), context.Canceled)
	assert.ErrorIs(t, run.Emit(context.Background(), nil), errInvalidRunEvent)
}

func TestRunEmitRejectsInvalidEventsBeforeEnqueue(t *testing.T) {
	emit := make(chan hookEvent, 1)
	run := newRun(&adapter.RunAgentInput{}, emit, make(chan struct{}))
	err := run.Emit(context.Background(), aguievents.NewCustomEvent(""))
	assert.ErrorIs(t, err, errInvalidRunEvent)
	assertNoHookEvent(t, emit)
	err = run.Emit(context.Background(), aguievents.NewCustomEvent("background.report",
		aguievents.WithValue(func() {})))
	assert.ErrorIs(t, err, errInvalidRunEvent)
	assertNoHookEvent(t, emit)
}

func TestRunEmitReturnsRunClosedAfterEventEnqueued(t *testing.T) {
	emit := make(chan hookEvent, 1)
	done := make(chan struct{})
	run := newRun(&adapter.RunAgentInput{}, emit, done)
	errCh := make(chan error, 1)
	go func() {
		errCh <- run.Emit(context.Background(), aguievents.NewCustomEvent("background.report"))
	}()
	select {
	case <-emit:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for hook event")
	}
	close(done)
	require.ErrorIs(t, <-errCh, errRunClosed)
}

func TestStartRunHooksSkipsNilHooks(t *testing.T) {
	r := &runner{runHooks: []RunHook{nil}}
	hookDone, remaining := r.startRunHooks(context.Background(), newRun(&adapter.RunAgentInput{}, nil, nil))
	assert.Nil(t, hookDone)
	assert.Equal(t, 0, remaining)
}

func TestRunRunHookRecoversPanic(t *testing.T) {
	err := runRunHook(context.Background(), func(context.Context, *Run) error {
		panic("boom")
	}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "panic: boom")
}

func TestHandleHookEventWithoutReplyWritesEvent(t *testing.T) {
	r := &runner{}
	events := make(chan aguievents.Event, 1)
	input := &runInput{threadID: "thread", runID: "run"}
	ok := r.handleHookEvent(context.Background(), events, input, hookEvent{
		event: aguievents.NewCustomEvent("background.report"),
	})
	require.True(t, ok)
	assert.IsType(t, (*aguievents.CustomEvent)(nil), <-events)
}

func TestHandleHookEventReportsClosedRunWhenWriteFails(t *testing.T) {
	r := &runner{}
	events := make(chan aguievents.Event)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reply := make(chan error, 1)
	input := &runInput{threadID: "thread", runID: "run"}
	ok := r.handleHookEvent(ctx, events, input, hookEvent{
		event: aguievents.NewCustomEvent("background.report"),
		reply: reply,
	})
	require.False(t, ok)
	require.ErrorIs(t, <-reply, errRunClosed)
}

func TestRunFromContextAvailableToHookAndUnderlyingRunner(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)
	hookSeen := make(chan runContextObservation, 1)
	runnerSeen := make(chan runContextObservation, 1)
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			run, ok := RunFromContext(ctx)
			runnerSeen <- runContextObservation{fromContext: run, ok: ok}
			return agentEvents, nil
		},
	}
	r := New(underlying, WithRunHook(func(ctx context.Context, run *Run) error {
		fromContext, ok := RunFromContext(ctx)
		hookSeen <- runContextObservation{argument: run, fromContext: fromContext, ok: ok}
		return nil
	}))
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	collectEvents(t, eventsCh)
	hookObservation := waitForRunContextObservation(t, hookSeen)
	runnerObservation := waitForRunContextObservation(t, runnerSeen)
	require.True(t, hookObservation.ok)
	require.True(t, runnerObservation.ok)
	require.NotNil(t, hookObservation.argument)
	require.Same(t, hookObservation.argument, hookObservation.fromContext)
	require.Same(t, hookObservation.argument, runnerObservation.fromContext)
}

func TestRunHookEmitsBeforeDelayedRunFinished(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)
	allowHook := make(chan struct{})
	hookStarted := make(chan struct{})
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(underlying, WithRunHook(func(ctx context.Context, run *Run) error {
		close(hookStarted)
		<-allowHook
		return run.Emit(ctx, aguievents.NewCustomEvent("background.report", aguievents.WithValue("ready")))
	}))
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	select {
	case <-hookStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for hook start")
	}
	select {
	case evt := <-eventsCh:
		require.FailNowf(t, "unexpected event before hook emits", "%T", evt)
	case <-time.After(50 * time.Millisecond):
	}
	close(allowHook)
	custom, ok := waitForNextEvent(t, eventsCh).(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, "background.report", custom.Name)
	assert.Equal(t, "ready", custom.Value)
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), waitForNextEvent(t, eventsCh))
	waitForChannelClose(t, eventsCh)
}

func TestRunHookFailureCancelsBlockedRunnerStartup(t *testing.T) {
	runnerStarted := make(chan struct{})
	runnerCanceled := make(chan struct{})
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			close(runnerStarted)
			<-ctx.Done()
			close(runnerCanceled)
			return nil, ctx.Err()
		},
	}
	r := New(underlying, WithRunHook(func(ctx context.Context, run *Run) error {
		return errors.New("hook failed")
	}))
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	select {
	case <-runnerStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for runner start")
	}
	events := collectEvents(t, eventsCh)
	select {
	case <-runnerCanceled:
	default:
		require.FailNow(t, "runner was not canceled before run cleanup waited")
	}
	require.True(t, hasRunErrorEvent(events))
}

func TestRunTerminalEventWaitsForAgentStreamCloseBeforeReleasingSession(t *testing.T) {
	releaseAgentClose := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseAgentClose)
		})
	}
	t.Cleanup(release)
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event, 1)
			agentEvents <- &agentevent.Event{
				Response: &model.Response{
					Object: model.ObjectTypeRunnerCompletion,
					Done:   true,
				},
			}
			go func() {
				<-releaseAgentClose
				close(agentEvents)
			}()
			return agentEvents, nil
		},
	}
	r := New(underlying)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), waitForNextEvent(t, eventsCh))
	assertNoAGUIEvent(t, eventsCh, 20*time.Millisecond)
	events2, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run-2",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi again"}},
	})
	require.Nil(t, events2)
	require.ErrorIs(t, err, ErrRunAlreadyExists)
	release()
	waitForChannelClose(t, eventsCh)
}

func TestRunCancellationWaitsForHookBeforeReleasingSession(t *testing.T) {
	releaseHook := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseHook)
		})
	}
	t.Cleanup(release)
	hookStarted := make(chan struct{})
	hookCanceled := make(chan struct{})
	runnerCanceled := make(chan struct{})
	var hookStartOnce sync.Once
	var hookCancelOnce sync.Once
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event)
			go func() {
				<-ctx.Done()
				close(runnerCanceled)
				close(agentEvents)
			}()
			return agentEvents, nil
		},
	}
	r := New(underlying, WithRunHook(func(ctx context.Context, run *Run) error {
		hookStartOnce.Do(func() {
			close(hookStarted)
		})
		<-ctx.Done()
		hookCancelOnce.Do(func() {
			close(hookCanceled)
		})
		<-releaseHook
		return nil
	})).(*runner)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	waitForHookStart(t, hookStarted)
	require.NoError(t, r.Cancel(context.Background(), input))
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), waitForNextEvent(t, eventsCh))
	select {
	case <-runnerCanceled:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for runner cancellation")
	}
	select {
	case <-hookCanceled:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for hook cancellation")
	}
	time.Sleep(20 * time.Millisecond)
	events2, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run-2",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi again"}},
	})
	require.Nil(t, events2)
	require.ErrorIs(t, err, ErrRunAlreadyExists)
	release()
	waitForChannelClose(t, eventsCh)
}

func TestRunHookEmitsBeforeDelayedRunnerError(t *testing.T) {
	allowHook := make(chan struct{})
	hookStarted := make(chan struct{})
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return nil, errors.New("runner failed")
		},
	}
	r := New(underlying, WithRunHook(func(ctx context.Context, run *Run) error {
		close(hookStarted)
		<-allowHook
		return run.Emit(ctx, aguievents.NewCustomEvent("background.report", aguievents.WithValue("ready")))
	}))
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	waitForHookStart(t, hookStarted)
	assertNoAGUIEvent(t, eventsCh, 50*time.Millisecond)
	close(allowHook)
	custom, ok := waitForNextEvent(t, eventsCh).(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, "background.report", custom.Name)
	runErr, ok := waitForNextEvent(t, eventsCh).(*aguievents.RunErrorEvent)
	require.True(t, ok)
	assert.Contains(t, runErr.Message, "runner failed")
	waitForChannelClose(t, eventsCh)
}

func TestRunHookEmitsBeforeAfterTranslateTerminalReplacement(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- agentevent.New("inv", "assistant")
	close(agentEvents)
	allowHook := make(chan struct{})
	hookStarted := make(chan struct{})
	fakeTrans := &fakeTranslator{events: [][]aguievents.Event{{aguievents.NewCustomEvent("agent.status")}}}
	callbacks := translator.NewCallbacks().
		RegisterAfterTranslate(func(ctx context.Context, evt aguievents.Event) (aguievents.Event, error) {
			custom, ok := evt.(*aguievents.CustomEvent)
			if ok && custom.Name == "agent.status" {
				return aguievents.NewRunFinishedEvent("thread", "run"), nil
			}
			return nil, nil
		})
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithTranslatorFactory(func(context.Context, *adapter.RunAgentInput, ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		}),
		WithTranslateCallbacks(callbacks),
		WithRunHook(func(ctx context.Context, run *Run) error {
			close(hookStarted)
			<-allowHook
			return run.Emit(ctx, aguievents.NewCustomEvent("background.report"))
		}),
	)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	waitForHookStart(t, hookStarted)
	assertNoAGUIEvent(t, eventsCh, 50*time.Millisecond)
	close(allowHook)
	custom, ok := waitForNextEvent(t, eventsCh).(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, "background.report", custom.Name)
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), waitForNextEvent(t, eventsCh))
	waitForChannelClose(t, eventsCh)
}

func TestRunHookEventTrackedButNotSessionEvents(t *testing.T) {
	ctx := context.Background()
	sessionService := inmemory.NewSessionService()
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithAppName("app"),
		WithSessionService(sessionService),
		WithRunHook(func(ctx context.Context, run *Run) error {
			input := run.Input()
			return run.Emit(ctx, aguievents.NewCustomEvent("background.report",
				aguievents.WithValue(map[string]any{"threadId": input.ThreadID})))
		}),
	)
	eventsCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{ID: "user-1", Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	var streamed bool
	for _, evt := range evts {
		custom, ok := evt.(*aguievents.CustomEvent)
		if ok && custom.Name == "background.report" {
			streamed = true
		}
	}
	assert.True(t, streamed)
	sess, err := sessionService.GetSession(ctx, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "thread",
	})
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Empty(t, sess.Events)
	trackEvents, err := sess.GetTrackEvents(aguitrack.TrackAGUI)
	require.NoError(t, err)
	var tracked bool
	for _, evt := range trackEvents.Events {
		var payload map[string]any
		require.NoError(t, json.Unmarshal(evt.Payload, &payload))
		if payload["type"] == string(aguievents.EventTypeCustom) && payload["name"] == "background.report" {
			tracked = true
		}
	}
	assert.True(t, tracked)
}

func TestRunHookEventBypassesAfterTranslateCallback(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)
	var hookEventPassedThroughCallback bool
	callbacks := translator.NewCallbacks().
		RegisterAfterTranslate(func(ctx context.Context, evt aguievents.Event) (aguievents.Event, error) {
			custom, ok := evt.(*aguievents.CustomEvent)
			if ok && custom.Name == "background.report" {
				hookEventPassedThroughCallback = true
				return aguievents.NewCustomEvent("rewritten"), nil
			}
			return nil, nil
		})
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithTranslateCallbacks(callbacks),
		WithRunHook(func(ctx context.Context, run *Run) error {
			return run.Emit(ctx, aguievents.NewCustomEvent("background.report"))
		}),
	)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	var foundHookEvent bool
	for _, evt := range evts {
		custom, ok := evt.(*aguievents.CustomEvent)
		if ok && custom.Name == "background.report" {
			foundHookEvent = true
		}
	}
	assert.True(t, foundHookEvent)
	assert.False(t, hookEventPassedThroughCallback)
}

func TestRunEmitRejectsAfterTranslateCallbackReentrancy(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- agentevent.New("inv", "assistant")
	close(agentEvents)
	emitErrs := make(chan error, 1)
	fakeTrans := &fakeTranslator{events: [][]aguievents.Event{{aguievents.NewCustomEvent("agent.status")}}}
	callbacks := translator.NewCallbacks().
		RegisterAfterTranslate(func(ctx context.Context, evt aguievents.Event) (aguievents.Event, error) {
			custom, ok := evt.(*aguievents.CustomEvent)
			if !ok || custom.Name != "agent.status" {
				return evt, nil
			}
			run, ok := RunFromContext(ctx)
			if !ok {
				emitErrs <- errors.New("run missing from context")
				return evt, nil
			}
			emitErrs <- run.Emit(ctx, aguievents.NewCustomEvent("callback.report"))
			return evt, nil
		})
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithTranslatorFactory(func(context.Context, *adapter.RunAgentInput, ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		}),
		WithTranslateCallbacks(callbacks),
	)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	select {
	case emitErr := <-emitErrs:
		require.ErrorIs(t, emitErr, errRunEmitReentrant)
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for reentrant emit error")
	}
	assert.True(t, hasCustomEventNamed(evts, "agent.status"))
	assert.False(t, hasCustomEventNamed(evts, "callback.report"))
}

func TestRunAfterTranslateFailureCancelsAgentStream(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- agentevent.New("inv", "assistant")
	runnerCanceled := make(chan struct{})
	var cancelOnce sync.Once
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			go func() {
				<-ctx.Done()
				cancelOnce.Do(func() {
					close(runnerCanceled)
				})
				close(agentEvents)
			}()
			return agentEvents, nil
		},
	}
	fakeTrans := &fakeTranslator{events: [][]aguievents.Event{{aguievents.NewCustomEvent("agent.status")}}}
	callbacks := translator.NewCallbacks().
		RegisterAfterTranslate(func(ctx context.Context, evt aguievents.Event) (aguievents.Event, error) {
			custom, ok := evt.(*aguievents.CustomEvent)
			if ok && custom.Name == "agent.status" {
				return nil, errors.New("after translate failed")
			}
			return nil, nil
		})
	r := New(
		underlying,
		WithTranslatorFactory(func(context.Context, *adapter.RunAgentInput, ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		}),
		WithTranslateCallbacks(callbacks),
	)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	runErr, ok := waitForNextEvent(t, eventsCh).(*aguievents.RunErrorEvent)
	require.True(t, ok)
	assert.Contains(t, runErr.Message, "after translate failed")
	select {
	case <-runnerCanceled:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for runner cancellation")
	}
	waitForChannelClose(t, eventsCh)
}

func TestRunHookRejectsFrameworkOwnedEvents(t *testing.T) {
	errCh := make(chan error, 1)
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(underlying, WithRunHook(func(ctx context.Context, run *Run) error {
		errCh <- run.Emit(ctx, aguievents.NewRunFinishedEvent("thread", "run"))
		return nil
	}))
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	select {
	case hookErr := <-errCh:
		assert.ErrorIs(t, hookErr, errInvalidRunEvent)
	default:
		require.FailNow(t, "hook did not report emit error")
	}
	var finished int
	for _, evt := range evts {
		if _, ok := evt.(*aguievents.RunFinishedEvent); ok {
			finished++
		}
	}
	assert.Equal(t, 1, finished)
}

func TestRunHookErrorEmitsRunError(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(underlying, WithRunHook(func(context.Context, *Run) error {
		return errors.New("hook failed")
	}))
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	runErr, ok := evts[1].(*aguievents.RunErrorEvent)
	require.True(t, ok)
	assert.Contains(t, runErr.Message, "hook failed")
	assert.False(t, hasRunFinishedEvent(evts))
}

func TestRunHookFailureRetainsSessionUntilAgentStreamCloses(t *testing.T) {
	releaseAgentClose := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseAgentClose)
		})
	}
	t.Cleanup(release)
	runnerCanceled := make(chan struct{})
	var cancelOnce sync.Once
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event)
			go func() {
				<-ctx.Done()
				cancelOnce.Do(func() {
					close(runnerCanceled)
				})
				<-releaseAgentClose
				close(agentEvents)
			}()
			return agentEvents, nil
		},
	}
	r := New(underlying, WithRunHook(func(context.Context, *Run) error {
		return errors.New("hook failed")
	}))
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, eventsCh))
	runErr, ok := waitForNextEvent(t, eventsCh).(*aguievents.RunErrorEvent)
	require.True(t, ok)
	assert.Contains(t, runErr.Message, "hook failed")
	select {
	case <-runnerCanceled:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for runner cancellation")
	}
	events2, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run-2",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi again"}},
	})
	require.Nil(t, events2)
	require.ErrorIs(t, err, ErrRunAlreadyExists)
	release()
	waitForChannelClose(t, eventsCh)
}

func TestRunEventSourceMetadataEnabledAttachesRawEvent(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 3)
	agentEvents <- &agentevent.Event{
		ID:                 "evt-tool-call",
		Author:             "member-a",
		InvocationID:       "inv-1",
		ParentInvocationID: "parent-1",
		Branch:             "root.member-a",
		Response: &model.Response{
			ID:     "msg-tool-call",
			Object: model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID:   "call-1",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "search",
							Arguments: []byte(`{"q":"agent"}`),
						},
					}},
				},
			}},
		},
	}
	agentEvents <- &agentevent.Event{
		ID:                 "evt-tool-result",
		Author:             "member-a",
		InvocationID:       "inv-1",
		ParentInvocationID: "parent-1",
		Branch:             "root.member-a",
		Response: &model.Response{
			Object: model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleTool,
					ToolID:  "call-1",
					Content: "done",
				},
			}},
		},
	}
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)

	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	rr, ok := New(
		underlying,
		WithEventSourceMetadataEnabled(true),
	).(*runner)
	require.True(t, ok)

	eventsCh, err := rr.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)

	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 6)

	want := map[string]any{
		"eventId":            "evt-tool-call",
		"author":             "member-a",
		"invocationId":       "inv-1",
		"parentInvocationId": "parent-1",
		"branch":             "root.member-a",
	}
	for _, idx := range []int{1, 2, 3} {
		payload, marshalErr := json.Marshal(evts[idx].GetBaseEvent().RawEvent)
		require.NoError(t, marshalErr)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(payload, &decoded))
		assert.Equal(t, want, decoded)
	}

	payload, err := json.Marshal(evts[1])
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(payload, &decoded))
	assert.Equal(t, want, decoded["rawEvent"])

	resultPayload, err := json.Marshal(evts[4].GetBaseEvent().RawEvent)
	require.NoError(t, err)
	var resultDecoded map[string]any
	require.NoError(t, json.Unmarshal(resultPayload, &resultDecoded))
	assert.Equal(t, "evt-tool-result", resultDecoded["eventId"])
	assert.Equal(t, "member-a", resultDecoded["author"])
}

func TestRunEmitsGraphNodeStartActivityWhenEnabled(t *testing.T) {
	meta := graph.NodeExecutionMetadata{
		NodeID:   "node-1",
		NodeType: graph.NodeTypeFunction,
		Phase:    graph.ExecutionPhaseStart,
		Attempt:  1,
	}
	raw, err := json.Marshal(meta)
	require.NoError(t, err)

	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		ID: "node-start-1",
		StateDelta: map[string][]byte{
			graph.MetadataKeyNode: raw,
		},
	}
	close(agentEvents)

	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}

	r := New(underlying, WithGraphNodeLifecycleActivityEnabled(true))
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)

	evts := collectEvents(t, eventsCh)
	var found bool
	for _, evt := range evts {
		if delta, ok := evt.(*aguievents.ActivityDeltaEvent); ok {
			assert.Equal(t, "graph.node.lifecycle", delta.ActivityType)
			found = true
		}
	}
	assert.True(t, found)
}

func TestRunEmitsCanonicalAgentNodeLifecycleWhenEmitterMetadataPresent(t *testing.T) {
	startTime := time.Unix(1710000000, 0)
	endTime := startTime.Add(2 * time.Second)

	agentEvents := make(chan *agentevent.Event, 4)
	agentEvents <- graph.NewNodeStartEvent(
		graph.WithNodeEventInvocationID("inv-1"),
		graph.WithNodeEventNodeID("agent-node-1"),
		graph.WithNodeEventNodeType(graph.NodeTypeAgent),
		graph.WithNodeEventEmitter(graph.NodeEventEmitterAgentHelper),
		graph.WithNodeEventStartTime(startTime),
	)
	agentEvents <- graph.NewNodeStartEvent(
		graph.WithNodeEventInvocationID("inv-1"),
		graph.WithNodeEventNodeID("agent-node-1"),
		graph.WithNodeEventNodeType(graph.NodeTypeAgent),
		graph.WithNodeEventEmitter(graph.NodeEventEmitterExecutor),
		graph.WithNodeEventAttempt(1),
		graph.WithNodeEventStartTime(startTime),
	)
	agentEvents <- graph.NewNodeCompleteEvent(
		graph.WithNodeEventInvocationID("inv-1"),
		graph.WithNodeEventNodeID("agent-node-1"),
		graph.WithNodeEventNodeType(graph.NodeTypeAgent),
		graph.WithNodeEventEmitter(graph.NodeEventEmitterAgentHelper),
		graph.WithNodeEventStartTime(startTime),
		graph.WithNodeEventEndTime(endTime),
	)
	agentEvents <- graph.NewNodeCompleteEvent(
		graph.WithNodeEventInvocationID("inv-1"),
		graph.WithNodeEventNodeID("agent-node-1"),
		graph.WithNodeEventNodeType(graph.NodeTypeAgent),
		graph.WithNodeEventEmitter(graph.NodeEventEmitterExecutor),
		graph.WithNodeEventStepNumber(1),
		graph.WithNodeEventStartTime(startTime),
		graph.WithNodeEventEndTime(endTime),
	)
	close(agentEvents)

	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}

	r := New(underlying, WithGraphNodeLifecycleActivityEnabled(true))
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)

	evts := collectEvents(t, eventsCh)
	var phases []string
	for _, evt := range evts {
		delta, ok := evt.(*aguievents.ActivityDeltaEvent)
		if !ok || delta.ActivityType != "graph.node.lifecycle" || len(delta.Patch) == 0 {
			continue
		}
		raw, err := json.Marshal(delta.Patch[0].Value)
		require.NoError(t, err)
		var patchValue map[string]any
		require.NoError(t, json.Unmarshal(raw, &patchValue))
		phase, _ := patchValue["phase"].(string)
		phases = append(phases, phase)
	}

	require.Equal(t, []string{"start", "complete"}, phases)
}

func TestRunEmitsGraphNodeInterruptActivityWhenEnabled(t *testing.T) {
	meta := graph.PregelStepMetadata{
		StepNumber:     3,
		NodeID:         "confirm",
		InterruptValue: "ask",
	}
	raw, err := json.Marshal(meta)
	require.NoError(t, err)

	agentEvents := make(chan *agentevent.Event, 1)
	agentEvents <- &agentevent.Event{
		ID: "pregel-interrupt-1",
		StateDelta: map[string][]byte{
			graph.MetadataKeyPregel: raw,
		},
	}
	close(agentEvents)

	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}

	r := New(underlying, WithGraphNodeInterruptActivityEnabled(true))
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)

	evts := collectEvents(t, eventsCh)
	var found bool
	for _, evt := range evts {
		if delta, ok := evt.(*aguievents.ActivityDeltaEvent); ok {
			assert.Equal(t, "graph.node.interrupt", delta.ActivityType)
			found = true
		}
	}
	assert.True(t, found)
}

func TestRunEmitsGraphNodeInterruptResumeAckWhenResuming(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event)
			close(agentEvents)
			return agentEvents, nil
		},
	}

	r := New(
		underlying,
		WithGraphNodeInterruptActivityEnabled(true),
		WithRunOptionResolver(func(ctx context.Context, input *adapter.RunAgentInput) ([]agent.RunOption, error) {
			runtimeState := map[string]any{
				graph.CfgKeyLineageID:    "demo-lineage",
				graph.CfgKeyCheckpointID: "ckpt-uuid-xxx",
				graph.StateKeyCommand: &graph.Command{
					ResumeMap: map[string]any{
						"confirm": true,
					},
				},
			}
			return []agent.RunOption{agent.WithRuntimeState(runtimeState)}, nil
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}

	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)

	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])

	delta, ok := evts[1].(*aguievents.ActivityDeltaEvent)
	require.True(t, ok)
	assert.Equal(t, "graph.node.interrupt", delta.ActivityType)
	require.Len(t, delta.Patch, 2)
	assert.Equal(t, "add", delta.Patch[0].Op)
	assert.Equal(t, "/interrupt", delta.Patch[0].Path)
	assert.Equal(t, json.RawMessage("null"), delta.Patch[0].Value)
	assert.Equal(t, "add", delta.Patch[1].Op)
	assert.Equal(t, "/resume", delta.Patch[1].Path)
	assert.Equal(t, map[string]any{
		"checkpointId": "ckpt-uuid-xxx",
		"lineageId":    "demo-lineage",
		"resumeMap": map[string]any{
			"confirm": true,
		},
	}, delta.Patch[1].Value)
}

func TestRunEmitsGraphNodeInterruptResumeAckWhenResumingViaStateKeyResumeMap(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event)
			close(agentEvents)
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithGraphNodeInterruptActivityEnabled(true),
		WithRunOptionResolver(func(ctx context.Context, input *adapter.RunAgentInput) ([]agent.RunOption, error) {
			runtimeState := map[string]any{
				graph.CfgKeyLineageID:    "demo-lineage",
				graph.CfgKeyCheckpointID: "ckpt-uuid-xxx",
				graph.StateKeyResumeMap: map[string]any{
					"confirm": true,
				},
			}
			return []agent.RunOption{agent.WithRuntimeState(runtimeState)}, nil
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	delta, ok := evts[1].(*aguievents.ActivityDeltaEvent)
	require.True(t, ok)
	assert.Equal(t, "graph.node.interrupt", delta.ActivityType)
	require.Len(t, delta.Patch, 2)
	assert.Equal(t, "add", delta.Patch[0].Op)
	assert.Equal(t, "/interrupt", delta.Patch[0].Path)
	assert.Equal(t, json.RawMessage("null"), delta.Patch[0].Value)
	assert.Equal(t, "add", delta.Patch[1].Op)
	assert.Equal(t, "/resume", delta.Patch[1].Path)
	assert.Equal(t, map[string]any{
		"checkpointId": "ckpt-uuid-xxx",
		"lineageId":    "demo-lineage",
		"resumeMap": map[string]any{
			"confirm": true,
		},
	}, delta.Patch[1].Value)
}

func TestRunEmitsGraphNodeInterruptResumeAckWhenResumingViaResumeChannel(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event)
			close(agentEvents)
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithGraphNodeInterruptActivityEnabled(true),
		WithRunOptionResolver(func(ctx context.Context, input *adapter.RunAgentInput) ([]agent.RunOption, error) {
			runtimeState := map[string]any{
				graph.CfgKeyLineageID:    "demo-lineage",
				graph.CfgKeyCheckpointID: "ckpt-uuid-xxx",
				graph.ResumeChannel:      "approved",
			}
			return []agent.RunOption{agent.WithRuntimeState(runtimeState)}, nil
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	delta, ok := evts[1].(*aguievents.ActivityDeltaEvent)
	require.True(t, ok)
	assert.Equal(t, "graph.node.interrupt", delta.ActivityType)
	require.Len(t, delta.Patch, 2)
	assert.Equal(t, "add", delta.Patch[0].Op)
	assert.Equal(t, "/interrupt", delta.Patch[0].Path)
	assert.Equal(t, json.RawMessage("null"), delta.Patch[0].Value)
	assert.Equal(t, "add", delta.Patch[1].Op)
	assert.Equal(t, "/resume", delta.Patch[1].Path)
	assert.Equal(t, map[string]any{
		"checkpointId": "ckpt-uuid-xxx",
		"lineageId":    "demo-lineage",
		"resume":       "approved",
	}, delta.Patch[1].Value)
}

func TestRunEmitsGraphNodeInterruptResumeAckWhenResumingViaResumeChannelNull(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event)
			close(agentEvents)
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithGraphNodeInterruptActivityEnabled(true),
		WithRunOptionResolver(func(ctx context.Context, input *adapter.RunAgentInput) ([]agent.RunOption, error) {
			runtimeState := map[string]any{
				graph.CfgKeyLineageID:    "demo-lineage",
				graph.CfgKeyCheckpointID: "ckpt-uuid-xxx",
				graph.ResumeChannel:      nil,
			}
			return []agent.RunOption{agent.WithRuntimeState(runtimeState)}, nil
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	delta, ok := evts[1].(*aguievents.ActivityDeltaEvent)
	require.True(t, ok)
	assert.Equal(t, "graph.node.interrupt", delta.ActivityType)
	require.Len(t, delta.Patch, 2)
	assert.Equal(t, "add", delta.Patch[0].Op)
	assert.Equal(t, "/interrupt", delta.Patch[0].Path)
	assert.Equal(t, json.RawMessage("null"), delta.Patch[0].Value)
	assert.Equal(t, "add", delta.Patch[1].Op)
	assert.Equal(t, "/resume", delta.Patch[1].Path)
	assert.Equal(t, map[string]any{
		"checkpointId": "ckpt-uuid-xxx",
		"lineageId":    "demo-lineage",
		"resume":       nil,
	}, delta.Patch[1].Value)
}

func TestRunDoesNotEmitGraphNodeInterruptResumeAckWhenCommandBindsEmptyResumeMap(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			agentEvents := make(chan *agentevent.Event)
			close(agentEvents)
			return agentEvents, nil
		},
	}
	r := New(
		underlying,
		WithGraphNodeInterruptActivityEnabled(true),
		WithRunOptionResolver(func(ctx context.Context, input *adapter.RunAgentInput) ([]agent.RunOption, error) {
			runtimeState := map[string]any{
				graph.StateKeyCommand: &graph.Command{
					ResumeMap: map[string]any{},
				},
				graph.StateKeyResumeMap: map[string]any{
					"confirm": true,
				},
			}
			return []agent.RunOption{agent.WithRuntimeState(runtimeState)}, nil
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 1)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
}

func TestRunValidatesInput(t *testing.T) {
	r := &runner{runOptionResolver: defaultRunOptionResolver}
	ch, err := r.Run(context.Background(), nil)
	assert.Nil(t, ch)
	assert.Error(t, err)

	r.runner = &fakeRunner{}
	ch, err = r.Run(context.Background(), nil)
	assert.Nil(t, ch)
	assert.Error(t, err)
}

func TestRunIgnoresRequestCancelButRespectsBackendTimeout(t *testing.T) {
	ctxCh := make(chan context.Context, 1)
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ctxCh <- ctx
			ch := make(chan *agentevent.Event)
			go func() {
				<-ctx.Done()
				close(ch)
			}()
			return ch, nil
		},
	}
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
		timeout:           200 * time.Millisecond,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	eventsCh, err := r.Run(reqCtx, input)
	require.NoError(t, err)

	select {
	case evt := <-eventsCh:
		assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evt)
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for run started event")
	}

	var runCtx context.Context
	select {
	case runCtx = <-ctxCh:
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for underlying runner context")
	}

	cancel()

	assert.Eventually(t, func() bool {
		return errors.Is(runCtx.Err(), context.DeadlineExceeded)
	}, time.Second, 5*time.Millisecond)

	evts := collectEvents(t, eventsCh)
	assert.False(t, hasRunFinishedEvent(evts))
	assert.True(t, hasRunErrorEvent(evts))
}

func TestWriteEventAfterConsumerDone(t *testing.T) {
	t.Run("active run does not block", func(t *testing.T) {
		consumerDone := make(chan struct{})
		close(consumerDone)
		input := &runInput{
			threadID:     "thread",
			runID:        "run",
			consumerDone: consumerDone,
		}
		events := make(chan aguievents.Event)
		event := aguievents.NewRunFinishedEvent("thread", "run")

		written := (&runner{}).writeEvent(context.Background(), events, event, input)

		assert.True(t, written)
		assert.True(t, input.terminalEmitted)
	})

	t.Run("canceled run still stops", func(t *testing.T) {
		consumerDone := make(chan struct{})
		close(consumerDone)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		input := &runInput{
			threadID:     "thread",
			runID:        "run",
			consumerDone: consumerDone,
		}
		events := make(chan aguievents.Event)
		event := aguievents.NewRunFinishedEvent("thread", "run")

		written := (&runner{}).writeEvent(ctx, events, event, input)

		assert.False(t, written)
		assert.False(t, input.terminalEmitted)
	})

	t.Run("expired deadline still stops", func(t *testing.T) {
		consumerDone := make(chan struct{})
		close(consumerDone)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		input := &runInput{
			threadID:     "thread",
			runID:        "run",
			consumerDone: consumerDone,
		}
		events := make(chan aguievents.Event)
		event := aguievents.NewRunFinishedEvent("thread", "run")

		written := (&runner{}).writeEvent(ctx, events, event, input)

		assert.False(t, written)
		assert.False(t, input.terminalEmitted)
	})
}

func TestRunCancelsOnRequestCancelWhenEnabled(t *testing.T) {
	ctxCh := make(chan context.Context, 1)
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ctxCh <- ctx
			ch := make(chan *agentevent.Event)
			go func() {
				<-ctx.Done()
				close(ch)
			}()
			return ch, nil
		},
	}
	r := New(
		underlying,
		WithCancelOnContextDoneEnabled(true),
		WithTimeout(200*time.Millisecond),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	eventsCh, err := r.Run(reqCtx, input)
	require.NoError(t, err)

	select {
	case evt := <-eventsCh:
		assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evt)
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for run started event")
	}

	var runCtx context.Context
	select {
	case runCtx = <-ctxCh:
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for underlying runner context")
	}

	cancel()

	assert.Eventually(t, func() bool {
		return errors.Is(runCtx.Err(), context.Canceled)
	}, time.Second, 5*time.Millisecond)

	evts := collectEvents(t, eventsCh)
	assert.False(t, hasRunFinishedEvent(evts))
	assert.True(t, hasRunErrorEvent(evts))
}

func TestRunTimeoutUsesMinRequestDeadlineAndBackendTimeout(t *testing.T) {
	ctxCh := make(chan context.Context, 1)
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ctxCh <- ctx
			ch := make(chan *agentevent.Event)
			go func() {
				<-ctx.Done()
				close(ch)
			}()
			return ch, nil
		},
	}
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
		timeout:           500 * time.Millisecond,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	reqDeadline, ok := reqCtx.Deadline()
	require.True(t, ok)

	eventsCh, err := r.Run(reqCtx, input)
	require.NoError(t, err)

	select {
	case evt := <-eventsCh:
		assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evt)
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for run started event")
	}

	var runCtx context.Context
	select {
	case runCtx = <-ctxCh:
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for underlying runner context")
	}

	deadline, ok := runCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, reqDeadline, deadline, 50*time.Millisecond)

	cancel()

	wait := time.Until(deadline) + 200*time.Millisecond
	if wait < 0 {
		wait = 200 * time.Millisecond
	}
	assert.Eventually(t, func() bool {
		return errors.Is(runCtx.Err(), context.DeadlineExceeded)
	}, wait, 5*time.Millisecond)

	_ = collectEvents(t, eventsCh)
}

func TestRunNoMessages(t *testing.T) {
	underlying := &fakeRunner{}
	fakeTrans := &fakeTranslator{}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:    NewOptions().UserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
	}

	input := &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"}
	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.ErrorContains(t, err, "build input message")
	assert.ErrorContains(t, err, "no messages provided")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunUserIDResolverError(t *testing.T) {
	underlying := &fakeRunner{}
	fakeTrans := &fakeTranslator{}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver: func(context.Context, *adapter.RunAgentInput) (string, error) {
			return "", errors.New("boom")
		},
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
	}

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "resolve user ID")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunLastMessageUnsupportedRole(t *testing.T) {
	underlying := &fakeRunner{}
	fakeTrans := &fakeTranslator{}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:    NewOptions().UserIDResolver,
		runOptionResolver: defaultRunOptionResolver,
	}

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleSystem, Content: "system"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.ErrorContains(t, err, "build input message")
	assert.ErrorContains(t, err, "last message role must be user, assistant or tool")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessagePersistsWithoutInvokingRunner(t *testing.T) {
	ctx := context.Background()
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "thread"}
	sess, err := service.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	userEvent := agentevent.NewResponseEvent("seed", "user", &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{Role: model.RoleUser, Content: "hello"},
		}},
	})
	require.NoError(t, service.AppendEvent(ctx, sess, userEvent))

	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(service),
		WithFlushInterval(0),
	)
	eventsCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{
			ID:      "assistant-1",
			Role:    types.RoleAssistant,
			Content: "后台通知",
		}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), events[1])
	assert.Equal(t, 0, underlying.calls)

	stored, err := service.GetSession(ctx, key)
	require.NoError(t, err)
	require.NotNil(t, stored)
	var assistantFound bool
	for _, event := range stored.Events {
		if len(event.Choices) == 0 {
			continue
		}
		message := event.Choices[0].Message
		if message.Role == model.RoleAssistant && message.Content == "后台通知" {
			assistantFound = true
			break
		}
	}
	assert.True(t, assistantFound)

	trackEvents, err := service.GetTrackEvents(ctx, key, aguitrack.TrackAGUI)
	require.NoError(t, err)
	var trackAssistantFound bool
	for _, trackEvent := range trackEvents.Events {
		var payload map[string]any
		require.NoError(t, json.Unmarshal(trackEvent.Payload, &payload))
		if payload["type"] == string(aguievents.EventTypeTextMessageStart) &&
			payload["messageId"] == "assistant-1" && payload["role"] == "assistant" {
			trackAssistantFound = true
		}
	}
	assert.True(t, trackAssistantFound)
}

func TestInputMessagesFromRunAgentInputAcceptsAssistantText(t *testing.T) {
	got, err := inputMessagesFromRunAgentInput(&adapter.RunAgentInput{
		Messages: []types.Message{{
			ID:      "assistant-1",
			Role:    types.RoleAssistant,
			Content: "通知",
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.inputMessage)
	assert.Equal(t, model.RoleAssistant, got.inputMessage.Role)
	assert.Equal(t, "通知", got.inputMessage.Content)
	assert.Equal(t, "assistant-1", got.inputID)
	assert.Nil(t, got.userMessage)
}

func TestInputMessagesFromRunAgentInputRejectsInvalidAssistantContent(t *testing.T) {
	tests := []struct {
		name    string
		content any
		errText string
	}{
		{name: "empty string", content: "", errText: "assistant message content is empty"},
		{name: "non-string", content: []any{"通知"}, errText: "assistant message content is not a string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := inputMessagesFromRunAgentInput(&adapter.RunAgentInput{
				Messages: []types.Message{{
					Role:    types.RoleAssistant,
					Content: tt.content,
				}},
			})
			assert.ErrorContains(t, err, tt.errText)
		})
	}
}

func TestRunAssistantMessageWithoutExistingUserSessionReturnsRunError(t *testing.T) {
	service := inmemory.NewSessionService()
	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(service),
		WithFlushInterval(0),
	)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.IsType(t, (*aguievents.RunErrorEvent)(nil), events[1])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "existing user session")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessageWithoutSessionServiceReturnsRunError(t *testing.T) {
	underlying := &fakeRunner{}
	r := New(underlying, WithAppName("app"), WithFlushInterval(0))
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "session service is nil")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessageWithoutTrackServiceReturnsRunError(t *testing.T) {
	service := inmemory.NewSessionService()
	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(nonTrackSessionService{Service: service}),
		WithFlushInterval(0),
	)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "track service is not configured")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessageWithoutExistingUserMessageReturnsRunError(t *testing.T) {
	ctx := context.Background()
	service := inmemory.NewSessionService()
	_, err := service.CreateSession(ctx, session.Key{
		AppName: "app", UserID: "user", SessionID: "thread",
	}, nil)
	require.NoError(t, err)
	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(service),
		WithFlushInterval(0),
	)
	eventsCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "existing user message")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessageGetSessionErrorReturnsRunError(t *testing.T) {
	getErr := errors.New("get session failed")
	service := inmemory.NewSessionService(inmemory.WithGetSessionHook(
		func(_ *session.GetSessionContext, _ func() (*session.Session, error)) (*session.Session, error) {
			return nil, getErr
		},
	))
	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(service),
		WithFlushInterval(0),
	)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "get session failed")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessageAppendErrorReturnsRunError(t *testing.T) {
	ctx := context.Background()
	appendErr := errors.New("append session failed")
	service := inmemory.NewSessionService(inmemory.WithAppendEventHook(
		func(eventCtx *session.AppendEventContext, next func() error) error {
			if eventCtx.Event != nil && eventCtx.Event.RequestID == "run" {
				return appendErr
			}
			return next()
		},
	))
	key := session.Key{AppName: "app", UserID: "user", SessionID: "thread"}
	sess, err := service.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	userEvent := agentevent.NewResponseEvent("seed", "user", &model.Response{
		Choices: []model.Choice{{Message: model.Message{Role: model.RoleUser, Content: "hello"}}},
	})
	userEvent.RequestID = "seed"
	require.NoError(t, service.AppendEvent(ctx, sess, userEvent))

	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(service),
		WithFlushInterval(0),
	)
	eventsCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "append session event")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessageTrackErrorReturnsRunError(t *testing.T) {
	ctx := context.Background()
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "thread"}
	sess, err := service.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	userEvent := agentevent.NewResponseEvent("seed", "user", &model.Response{
		Choices: []model.Choice{{Message: model.Message{Role: model.RoleUser, Content: "hello"}}},
	})
	require.NoError(t, service.AppendEvent(ctx, sess, userEvent))

	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(service),
		WithFlushInterval(0),
	).(*runner)
	r.tracker = &errorTracker{appendErr: errors.New("append track failed")}
	eventsCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "append track failed")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunAssistantMessageFlushErrorReturnsRunError(t *testing.T) {
	ctx := context.Background()
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "thread"}
	sess, err := service.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	userEvent := agentevent.NewResponseEvent("seed", "user", &model.Response{
		Choices: []model.Choice{{Message: model.Message{Role: model.RoleUser, Content: "hello"}}},
	})
	require.NoError(t, service.AppendEvent(ctx, sess, userEvent))

	underlying := &fakeRunner{}
	r := New(underlying,
		WithAppName("app"),
		WithSessionService(service),
		WithFlushInterval(0),
	).(*runner)
	r.tracker = &errorTracker{flushErr: errors.New("flush assistant track failed")}
	eventsCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleAssistant, Content: "通知"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	require.Len(t, events, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), events[0])
	assert.Contains(t, events[1].(*aguievents.RunErrorEvent).Message, "flush assistant track events")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunToolMessageMissingToolCallID(t *testing.T) {
	underlying := &fakeRunner{}
	fakeTrans := &fakeTranslator{}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:    NewOptions().UserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleTool, Content: "ok"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.ErrorContains(t, err, "build input message")
	assert.ErrorContains(t, err, "tool message missing tool call id")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunUnderlyingRunnerError(t *testing.T) {
	underlying := &fakeRunner{}
	underlying.run = func(ctx context.Context, userID, sessionID string, message model.Message,
		_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
		return nil, errors.New("fail")
	}
	fakeTrans := &fakeTranslator{}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:    NewOptions().UserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	assert.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	assert.Len(t, evts, 2)
	_, ok := evts[1].(*aguievents.RunErrorEvent)
	assert.True(t, ok)
	assert.Equal(t, 1, underlying.calls)
}

func TestRunToolMessageRecordedInTrackAndForwarded(t *testing.T) {
	var got model.Message
	tracker := &recordingTracker{}
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			got = message
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:            "app",
		runner:             underlying,
		translatorFactory:  defaultTranslatorFactory,
		userIDResolver:     defaultUserIDResolver,
		stateResolver:      defaultStateResolver,
		runOptionResolver:  defaultRunOptionResolver,
		tracker:            tracker,
		startSpan:          defaultStartSpan,
		translateCallbacks: nil,
	}

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{
				ID:         "tool-msg-1",
				Role:       types.RoleTool,
				Content:    "result",
				Name:       "calc",
				ToolCallID: "call-1",
			},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)

	var sseFound bool
	for _, evt := range evts {
		res, ok := evt.(*aguievents.ToolCallResultEvent)
		if !ok {
			continue
		}
		assert.Equal(t, "tool-msg-1", res.MessageID)
		assert.Equal(t, "call-1", res.ToolCallID)
		assert.Equal(t, "result", res.Content)
		sseFound = true
	}
	assert.True(t, sseFound)

	assert.Equal(t, model.RoleTool, got.Role)
	assert.Equal(t, "result", got.Content)
	assert.Equal(t, "calc", got.ToolName)
	assert.Equal(t, "call-1", got.ToolID)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	var found bool
	for _, evt := range tracker.events {
		res, ok := evt.(*aguievents.ToolCallResultEvent)
		if !ok {
			continue
		}
		assert.Equal(t, "tool-msg-1", res.MessageID)
		assert.Equal(t, "call-1", res.ToolCallID)
		assert.Equal(t, "result", res.Content)
		found = true
	}
	assert.True(t, found)
}

func TestRunTailToolMessagesEmitAndPersistAsCurrentTurn(t *testing.T) {
	var gotMessage model.Message
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotMessage = message
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:           "app",
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{ID: "assistant", Role: types.RoleAssistant, Content: "calling tools"},
			{ID: "tool-msg-1", Role: types.RoleTool, Content: "result 1", Name: "search", ToolCallID: "call-1"},
			{ID: "tool-msg-2", Role: types.RoleTool, Content: "result 2", Name: "lookup", ToolCallID: "call-2"},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 3)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	result1, ok := evts[1].(*aguievents.ToolCallResultEvent)
	require.True(t, ok)
	assert.Equal(t, "tool-msg-1", result1.MessageID)
	assert.Equal(t, "call-1", result1.ToolCallID)
	assert.Equal(t, "result 1", result1.Content)
	result2, ok := evts[2].(*aguievents.ToolCallResultEvent)
	require.True(t, ok)
	assert.Equal(t, "tool-msg-2", result2.MessageID)
	assert.Equal(t, "call-2", result2.ToolCallID)
	assert.Equal(t, "result 2", result2.Content)
	assert.Equal(t, model.RoleTool, gotMessage.Role)
	assert.Equal(t, "result 2", gotMessage.Content)
	assert.Equal(t, "call-2", gotMessage.ToolID)
	require.NotNil(t, gotOptions.UserMessageRewriter)
	currentTurn, err := gotOptions.UserMessageRewriter(
		context.Background(),
		&agent.UserMessageRewriteArgs{OriginalMessage: gotMessage},
	)
	require.NoError(t, err)
	require.Len(t, currentTurn, 2)
	assert.Equal(t, "result 1", currentTurn[0].Content)
	assert.Equal(t, "call-1", currentTurn[0].ToolID)
	assert.Equal(t, "search", currentTurn[0].ToolName)
	assert.Equal(t, "result 2", currentTurn[1].Content)
	assert.Equal(t, "call-2", currentTurn[1].ToolID)
	assert.Equal(t, "lookup", currentTurn[1].ToolName)
}

func TestRunInjectsAGUIInputToolsByDefault(t *testing.T) {
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(underlying)
	input, toolName := newExternalToolRunAgentInput()

	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, eventsCh)

	require.Len(t, gotOptions.ExternalTools, 1)
	externalTool := gotOptions.ExternalTools[0]
	decl := externalTool.Declaration()
	require.NotNil(t, decl)
	assert.Equal(t, toolName, decl.Name)
	assert.False(t, gotOptions.ShouldExecuteTool(
		context.Background(),
		externalTool,
	))
}

func TestRunInjectsAGUIInputToolsWithCustomResolver(t *testing.T) {
	const customModelName = "custom-model"

	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(
		underlying,
		WithRunOptionResolver(
			func(context.Context,
				*adapter.RunAgentInput) ([]agent.RunOption, error) {
				return []agent.RunOption{
					agent.WithModelName(customModelName),
				}, nil
			},
		),
	)
	input, toolName := newExternalToolRunAgentInput()

	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, eventsCh)

	assert.Equal(t, customModelName, gotOptions.ModelName)
	require.Len(t, gotOptions.ExternalTools, 1)
	externalTool := gotOptions.ExternalTools[0]
	decl := externalTool.Declaration()
	require.NotNil(t, decl)
	assert.Equal(t, toolName, decl.Name)
	assert.False(t, gotOptions.ShouldExecuteTool(
		context.Background(),
		externalTool,
	))
}

func newExternalToolRunAgentInput() (*adapter.RunAgentInput, string) {
	const (
		threadID        = "thread"
		runID           = "run"
		userContent     = "hi"
		toolName        = "client_search"
		toolDescription = "Search a frontend-owned source."
		schemaTypeKey   = "type"
	)

	input := &adapter.RunAgentInput{
		ThreadID: threadID,
		RunID:    runID,
		Messages: []types.Message{{
			Role:    types.RoleUser,
			Content: userContent,
		}},
		Tools: []types.Tool{{
			Name:        toolName,
			Description: toolDescription,
			Parameters: map[string]any{
				schemaTypeKey: jsonSchemaTypeObject,
			},
		}},
	}
	return input, toolName
}

func TestRunToolMessageKeepsCurrentTurnWithoutRewriter(t *testing.T) {
	var gotMessage model.Message
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotMessage = message
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:           "app",
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{ID: "tool-msg-1", Role: types.RoleTool, Content: "result 1", Name: "search", ToolCallID: "call-1"},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	result, ok := evts[1].(*aguievents.ToolCallResultEvent)
	require.True(t, ok)
	assert.Equal(t, "tool-msg-1", result.MessageID)
	assert.Equal(t, "call-1", result.ToolCallID)
	assert.Equal(t, "result 1", result.Content)
	assert.Equal(t, model.RoleTool, gotMessage.Role)
	assert.Equal(t, "result 1", gotMessage.Content)
	assert.Equal(t, "call-1", gotMessage.ToolID)
	assert.Nil(t, gotOptions.UserMessageRewriter)
}

func TestRunTailToolMessagesPersistThroughBaseRunner(t *testing.T) {
	ctx := context.Background()
	sessionService := inmemory.NewSessionService()
	ag := &capturingAGUIInvocationAgent{name: "agent"}
	base := baserunner.NewRunner("app", ag, baserunner.WithSessionService(sessionService))
	defer base.Close()
	seedCh, err := base.Run(ctx, "user", "thread", model.NewUserMessage("seed"))
	require.NoError(t, err)
	for range seedCh {
	}
	ag.message = model.Message{}
	ag.hasRewriter = false
	r := &runner{
		appName:           "app",
		runner:            base,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{ID: "tool-msg-1", Role: types.RoleTool, Content: "result 1", Name: "search", ToolCallID: "call-1"},
			{ID: "tool-msg-2", Role: types.RoleTool, Content: "result 2", Name: "lookup", ToolCallID: "call-2"},
		},
	}
	eventsCh, err := r.Run(ctx, input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 4)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	assert.IsType(t, (*aguievents.ToolCallResultEvent)(nil), evts[1])
	assert.IsType(t, (*aguievents.ToolCallResultEvent)(nil), evts[2])
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), evts[3])
	assert.Equal(t, model.RoleTool, ag.message.Role)
	assert.Equal(t, "result 2", ag.message.Content)
	assert.Equal(t, "call-2", ag.message.ToolID)
	assert.True(t, ag.hasRewriter)
	sess, err := sessionService.GetSession(ctx, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "thread",
	})
	require.NoError(t, err)
	require.NotNil(t, sess)
	persistedEvents := sess.Events
	require.Len(t, persistedEvents, 3)
	seed := persistedEvents[0].Choices[0].Message
	first := persistedEvents[1].Choices[0].Message
	second := persistedEvents[2].Choices[0].Message
	assert.Equal(t, model.RoleUser, seed.Role)
	assert.Equal(t, "seed", seed.Content)
	assert.Equal(t, "user", persistedEvents[0].Author)
	assert.Equal(t, model.RoleTool, first.Role)
	assert.Equal(t, "result 1", first.Content)
	assert.Equal(t, "call-1", first.ToolID)
	assert.Equal(t, "search", first.ToolName)
	assert.Equal(t, "agent", persistedEvents[1].Author)
	assert.Equal(t, model.RoleTool, second.Role)
	assert.Equal(t, "result 2", second.Content)
	assert.Equal(t, "call-2", second.ToolID)
	assert.Equal(t, "lookup", second.ToolName)
	assert.Equal(t, "agent", persistedEvents[2].Author)
}

func TestRunFromContextAvailableInsideBaseRunnerAgent(t *testing.T) {
	ctx := context.Background()
	sessionService := inmemory.NewSessionService()
	ag := &capturingAGUIInvocationAgent{name: "agent", emitAGUICustomEvent: true}
	base := baserunner.NewRunner("app", ag, baserunner.WithSessionService(sessionService))
	defer base.Close()
	r := New(base)
	eventsCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.True(t, ag.hasAGUIRun)
	require.NotNil(t, ag.aguiRun)
	require.NoError(t, ag.aguiEmitErr)
	var found bool
	for _, evt := range evts {
		custom, ok := evt.(*aguievents.CustomEvent)
		if ok && custom.Name == "agent.status" {
			found = true
		}
	}
	assert.True(t, found)
}

func TestRunTailToolMessagesComposeUserMessageRewriter(t *testing.T) {
	var called bool
	var customRewriterCalled bool
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			called = true
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:           "app",
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: func(context.Context, *adapter.RunAgentInput) ([]agent.RunOption, error) {
			return []agent.RunOption{
				agent.WithUserMessageRewriter(func(
					context.Context,
					*agent.UserMessageRewriteArgs,
				) ([]model.Message, error) {
					customRewriterCalled = true
					return []model.Message{
						model.NewUserMessage("custom"),
						model.NewToolMessage("call-2", "lookup", "rewritten duplicate"),
					}, nil
				}),
			}, nil
		},
		startSpan: defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{ID: "tool-msg-1", Role: types.RoleTool, Content: "result 1", Name: "search", ToolCallID: "call-1"},
			{ID: "tool-msg-2", Role: types.RoleTool, Content: "result 2", Name: "lookup", ToolCallID: "call-2"},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 3)
	assert.True(t, called)
	require.NotNil(t, gotOptions.UserMessageRewriter)
	currentTurn, err := gotOptions.UserMessageRewriter(
		context.Background(),
		&agent.UserMessageRewriteArgs{OriginalMessage: model.NewToolMessage("call-2", "lookup", "ignored")},
	)
	require.NoError(t, err)
	require.Len(t, currentTurn, 3)
	assert.Equal(t, model.RoleUser, currentTurn[0].Role)
	assert.Equal(t, "custom", currentTurn[0].Content)
	assert.Equal(t, "result 1", currentTurn[1].Content)
	assert.Equal(t, "call-1", currentTurn[1].ToolID)
	assert.Equal(t, "rewritten duplicate", currentTurn[2].Content)
	assert.Equal(t, "call-2", currentTurn[2].ToolID)
	assert.True(t, customRewriterCalled)
}

func TestRunToolMessageKeepsUserMessageRewriter(t *testing.T) {
	var called bool
	var customRewriterCalled bool
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			called = true
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:           "app",
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: func(context.Context, *adapter.RunAgentInput) ([]agent.RunOption, error) {
			return []agent.RunOption{
				agent.WithUserMessageRewriter(func(
					context.Context,
					*agent.UserMessageRewriteArgs,
				) ([]model.Message, error) {
					customRewriterCalled = true
					return []model.Message{
						model.NewUserMessage("custom"),
					}, nil
				}),
			}, nil
		},
		startSpan: defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{ID: "tool-msg-1", Role: types.RoleTool, Content: "result 1", Name: "search", ToolCallID: "call-1"},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	assert.True(t, called)
	require.NotNil(t, gotOptions.UserMessageRewriter)
	currentTurn, err := gotOptions.UserMessageRewriter(
		context.Background(),
		&agent.UserMessageRewriteArgs{OriginalMessage: model.NewToolMessage("call-1", "search", "ignored")},
	)
	require.NoError(t, err)
	require.Len(t, currentTurn, 1)
	assert.Equal(t, model.RoleUser, currentTurn[0].Role)
	assert.Equal(t, "custom", currentTurn[0].Content)
	assert.True(t, customRewriterCalled)
}

func TestMergeToolResultRewriteMessagesKeepsNonToolMessagesWithToolID(t *testing.T) {
	rewritten := []model.Message{
		{Role: model.RoleUser, Content: "context", ToolID: "call-1"},
		model.NewToolMessage("call-1", "search", "rewritten duplicate"),
	}
	toolResults := []model.Message{
		model.NewToolMessage("call-1", "search", "authoritative result"),
	}
	got := mergeToolResultRewriteMessages(rewritten, toolResults)
	require.Len(t, got, 2)
	assert.Equal(t, model.RoleUser, got[0].Role)
	assert.Equal(t, "context", got[0].Content)
	assert.Equal(t, "call-1", got[0].ToolID)
	assert.Equal(t, model.RoleTool, got[1].Role)
	assert.Equal(t, "rewritten duplicate", got[1].Content)
	assert.Equal(t, "call-1", got[1].ToolID)
}

func TestRunUserMessageKeepsUserMessageRewriter(t *testing.T) {
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:           "app",
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: func(context.Context, *adapter.RunAgentInput) ([]agent.RunOption, error) {
			return []agent.RunOption{
				agent.WithUserMessageRewriter(func(
					context.Context,
					*agent.UserMessageRewriteArgs,
				) ([]model.Message, error) {
					return []model.Message{model.NewUserMessage("custom")}, nil
				}),
			}, nil
		},
		startSpan: defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{ID: "user-msg", Role: types.RoleUser, Content: "hello"},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, eventsCh)
	require.NotNil(t, gotOptions.UserMessageRewriter)
	currentTurn, err := gotOptions.UserMessageRewriter(
		context.Background(),
		&agent.UserMessageRewriteArgs{OriginalMessage: model.NewUserMessage("hello")},
	)
	require.NoError(t, err)
	require.Len(t, currentTurn, 1)
	assert.Equal(t, "custom", currentTurn[0].Content)
}

func TestRecordUserMessageTracksCustomEvent(t *testing.T) {
	tracker := &recordingTracker{}
	r := &runner{tracker: tracker}
	key := session.Key{AppName: "app", UserID: "demo-user", SessionID: "thread"}
	msg := &types.Message{Role: types.RoleUser, Content: "hi"}
	err := r.recordUserMessage(context.Background(), recordUserMessageInput(key, msg, nil))
	require.NoError(t, err)
	assert.Empty(t, msg.ID)
	assert.Empty(t, msg.Name)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	require.Len(t, tracker.events, 1)
	custom, ok := tracker.events[0].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, multimodal.CustomEventNameUserMessage, custom.Name)
	userMessage, ok := custom.Value.(types.Message)
	require.True(t, ok)
	assert.NotEmpty(t, userMessage.ID)
	assert.Equal(t, types.RoleUser, userMessage.Role)
	assert.Equal(t, "demo-user", userMessage.Name)
	content, ok := userMessage.ContentString()
	require.True(t, ok)
	assert.Equal(t, "hi", content)
}

func TestRecordUserMessageTracksForwardedPropsSourceMetadata(t *testing.T) {
	tracker := &recordingTracker{}
	r := &runner{tracker: tracker, eventSourceMetadataEnabled: true}
	key := session.Key{AppName: "app", UserID: "demo-user", SessionID: "thread"}
	msg := &types.Message{Role: types.RoleUser, Content: "hi"}
	forwardedProps := map[string]any{
		"file_url": "https://example.com/demo.png",
		"attachments": []any{
			map[string]any{"id": "file-1", "mimeType": "image/png"},
		},
	}
	runAgentInput := &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: forwardedProps,
	}
	err := r.recordUserMessage(context.Background(), recordUserMessageInput(key, msg, runAgentInput))
	require.NoError(t, err)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	require.Len(t, tracker.events, 1)
	custom, ok := tracker.events[0].(*aguievents.CustomEvent)
	require.True(t, ok)
	got, ok := custom.GetBaseEvent().RawEvent.(runForwardedPropsSourceMetadata)
	require.True(t, ok)
	assert.Equal(t, "run", got.RunID)
	metadata, ok := source.FromRawEvent(got)
	require.True(t, ok)
	assert.Equal(t, "demo-user", metadata.Author)
	assert.Equal(t, forwardedProps, metadata.ForwardedProps)
	payload, err := custom.ToJSON()
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(payload, &decoded))
	rawEvent, ok := decoded["rawEvent"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "run", rawEvent["runId"])
}

func TestRecordUserMessageSkipsForwardedPropsMetadataByDefault(t *testing.T) {
	tracker := &recordingTracker{}
	r := &runner{tracker: tracker}
	key := session.Key{AppName: "app", UserID: "demo-user", SessionID: "thread"}
	msg := &types.Message{Role: types.RoleUser, Content: "hi"}
	runAgentInput := &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: map[string]any{"file_url": "https://example.com/demo.png"},
	}
	err := r.recordUserMessage(context.Background(), recordUserMessageInput(key, msg, runAgentInput))
	require.NoError(t, err)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	require.Len(t, tracker.events, 1)
	custom, ok := tracker.events[0].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Nil(t, custom.GetBaseEvent().RawEvent)
}

func TestRecordUserMessageSkipsInvalidForwardedPropsMetadata(t *testing.T) {
	originalErrorfContext := log.ErrorfContext
	errorCalls := 0
	var gotFormat string
	log.ErrorfContext = func(_ context.Context, format string, _ ...any) {
		errorCalls++
		gotFormat = format
	}
	t.Cleanup(func() {
		log.ErrorfContext = originalErrorfContext
	})
	tracker := &recordingTracker{}
	r := &runner{tracker: tracker, eventSourceMetadataEnabled: true}
	key := session.Key{AppName: "app", UserID: "demo-user", SessionID: "thread"}
	msg := &types.Message{Role: types.RoleUser, Content: "hi"}
	runAgentInput := &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: map[string]any{"bad": func() {}},
	}
	err := r.recordUserMessage(context.Background(), recordUserMessageInput(key, msg, runAgentInput))
	require.NoError(t, err)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	require.Len(t, tracker.events, 1)
	custom, ok := tracker.events[0].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Nil(t, custom.GetBaseEvent().RawEvent)
	assert.Equal(t, 1, errorCalls)
	assert.Contains(t, gotFormat, "marshal forwardedProps source metadata")
}

func TestRecordUserMessageSkipsNilForwardedPropsMetadata(t *testing.T) {
	var forwardedProps map[string]any
	tracker := &recordingTracker{}
	r := &runner{tracker: tracker, eventSourceMetadataEnabled: true}
	key := session.Key{AppName: "app", UserID: "demo-user", SessionID: "thread"}
	msg := &types.Message{Role: types.RoleUser, Content: "hi"}
	runAgentInput := &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: forwardedProps,
	}
	err := r.recordUserMessage(context.Background(), recordUserMessageInput(key, msg, runAgentInput))
	require.NoError(t, err)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	require.Len(t, tracker.events, 1)
	custom, ok := tracker.events[0].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Nil(t, custom.GetBaseEvent().RawEvent)
}

func TestRecordUserMessageSkipsMissingForwardedPropsMetadata(t *testing.T) {
	tracker := &recordingTracker{}
	r := &runner{tracker: tracker, eventSourceMetadataEnabled: true}
	key := session.Key{AppName: "app", UserID: "demo-user", SessionID: "thread"}
	msg := &types.Message{Role: types.RoleUser, Content: "hi"}
	runAgentInput := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
	}
	err := r.recordUserMessage(context.Background(), recordUserMessageInput(key, msg, runAgentInput))
	require.NoError(t, err)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	require.Len(t, tracker.events, 1)
	custom, ok := tracker.events[0].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Nil(t, custom.GetBaseEvent().RawEvent)
}

func TestRunUsesResolvedAppNameForTrackKey(t *testing.T) {
	tracker := &recordingTracker{}
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:            "static-app",
		appNameResolver:    forwardedPropsAppNameResolver,
		runner:             underlying,
		translatorFactory:  defaultTranslatorFactory,
		userIDResolver:     func(context.Context, *adapter.RunAgentInput) (string, error) { return "demo-user", nil },
		stateResolver:      defaultStateResolver,
		runOptionResolver:  defaultRunOptionResolver,
		tracker:            tracker,
		startSpan:          defaultStartSpan,
		translateCallbacks: nil,
	}
	input := &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: map[string]any{"appName": "dynamic-app"},
		Messages:       []types.Message{{ID: "user-msg-1", Role: types.RoleUser, Content: "hi"}},
	}
	ch, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, ch)
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	require.NotEmpty(t, tracker.keys)
	for _, key := range tracker.keys {
		assert.Equal(t, "dynamic-app", key.AppName)
		assert.Equal(t, "demo-user", key.UserID)
		assert.Equal(t, "thread", key.SessionID)
	}
}

func TestRunUsesResolvedAppNameForUnderlyingRunner(t *testing.T) {
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(
		underlying,
		WithAppName("static-app"),
		WithAppNameResolver(forwardedPropsAppNameResolver),
	)
	input := &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: map[string]any{"appName": "dynamic-app"},
		Messages:       []types.Message{{ID: "user-msg-1", Role: types.RoleUser, Content: "hi"}},
	}
	ch, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, ch)
	assert.Equal(t, "dynamic-app", gotOptions.AppName)
}

func TestRunUsesStaticAppNameForUnderlyingRunner(t *testing.T) {
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(underlying, WithAppName("static-app"))
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{ID: "user-msg-1", Role: types.RoleUser, Content: "hi"}},
	}
	ch, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, ch)
	assert.Equal(t, "static-app", gotOptions.AppName)
}

func TestRunResolvedAppNameOverridesRunOptionResolverAppName(t *testing.T) {
	var gotOptions agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			gotOptions = agent.NewRunOptions(opts...)
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(
		underlying,
		WithAppName("static-app"),
		WithAppNameResolver(forwardedPropsAppNameResolver),
		WithRunOptionResolver(func(context.Context, *adapter.RunAgentInput) ([]agent.RunOption, error) {
			return []agent.RunOption{agent.WithAppName("custom-app")}, nil
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: map[string]any{"appName": "dynamic-app"},
		Messages:       []types.Message{{ID: "user-msg-1", Role: types.RoleUser, Content: "hi"}},
	}
	ch, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, ch)
	assert.Equal(t, "dynamic-app", gotOptions.AppName)
}

func TestRunAppNameResolverError(t *testing.T) {
	underlying := &fakeRunner{}
	r := &runner{
		runner:            underlying,
		appNameResolver:   func(context.Context, *adapter.RunAgentInput) (string, error) { return "", errors.New("boom") },
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    func(context.Context, *adapter.RunAgentInput) (string, error) { return "demo-user", nil },
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	ch, err := r.Run(context.Background(), input)
	assert.Nil(t, ch)
	assert.ErrorContains(t, err, "resolve app name")
	assert.Equal(t, 0, underlying.calls)
}

func TestResolveAppNameFallsBackToStaticAppName(t *testing.T) {
	r := &runner{appName: "static-app"}
	appName, err := r.resolveAppName(context.Background(), &adapter.RunAgentInput{})
	assert.NoError(t, err)
	assert.Equal(t, "static-app", appName)
	r.appNameResolver = func(context.Context, *adapter.RunAgentInput) (string, error) {
		return "", nil
	}
	appName, err = r.resolveAppName(context.Background(), &adapter.RunAgentInput{})
	assert.NoError(t, err)
	assert.Equal(t, "static-app", appName)
}

func TestResolveAppNameReturnsResolverError(t *testing.T) {
	r := &runner{
		appName: "static-app",
		appNameResolver: func(context.Context, *adapter.RunAgentInput) (string, error) {
			return "", errors.New("boom")
		},
	}
	appName, err := r.resolveAppName(context.Background(), &adapter.RunAgentInput{})
	assert.Empty(t, appName)
	assert.EqualError(t, err, "boom")
}

func TestRecordUserMessageRejectsNilAndNonUserRole(t *testing.T) {
	r := &runner{}
	key := session.Key{AppName: "app", UserID: "demo-user", SessionID: "thread"}
	err := r.recordUserMessage(context.Background(), recordUserMessageInput(key, nil, nil))
	assert.ErrorContains(t, err, "user message is nil")
	err = r.recordUserMessage(context.Background(), recordUserMessageInput(
		key,
		&types.Message{Role: types.RoleTool, Content: "hi"},
		nil,
	))
	assert.ErrorContains(t, err, "user message role must be user")
}

func recordUserMessageInput(
	key session.Key,
	message *types.Message,
	runAgentInput *adapter.RunAgentInput,
) *runInput {
	if runAgentInput == nil {
		runAgentInput = &adapter.RunAgentInput{}
	}
	return &runInput{
		key:           key,
		threadID:      runAgentInput.ThreadID,
		runID:         runAgentInput.RunID,
		runAgentInput: runAgentInput,
		messages:      &runAgentMessages{userMessage: message},
	}
}

func TestRunUserMessageRecordedInTrackAsCustomEventWithStringContent(t *testing.T) {
	tracker := &recordingTracker{}
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:            "app",
		runner:             underlying,
		translatorFactory:  defaultTranslatorFactory,
		userIDResolver:     func(context.Context, *adapter.RunAgentInput) (string, error) { return "demo-user", nil },
		stateResolver:      defaultStateResolver,
		runOptionResolver:  defaultRunOptionResolver,
		tracker:            tracker,
		startSpan:          defaultStartSpan,
		translateCallbacks: nil,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{ID: "user-msg-1", Role: types.RoleUser, Content: "hi"}},
	}

	ch, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, ch)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	var (
		found bool
		msg   types.Message
	)
	for _, evt := range tracker.events {
		custom, ok := evt.(*aguievents.CustomEvent)
		if !ok || custom.Name != multimodal.CustomEventNameUserMessage {
			continue
		}
		value, ok := custom.Value.(types.Message)
		require.True(t, ok)
		msg = value
		found = true
	}
	require.True(t, found)
	assert.Equal(t, "user-msg-1", msg.ID)
	assert.Equal(t, types.RoleUser, msg.Role)
	assert.Equal(t, "demo-user", msg.Name)
	content, ok := msg.ContentString()
	require.True(t, ok)
	assert.Equal(t, "hi", content)
}

func TestRunUserMessageRecordedInTrackAsCustomEventWithInputContents(t *testing.T) {
	tracker := &recordingTracker{}
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		appName:            "app",
		runner:             underlying,
		translatorFactory:  defaultTranslatorFactory,
		userIDResolver:     func(context.Context, *adapter.RunAgentInput) (string, error) { return "demo-user", nil },
		stateResolver:      defaultStateResolver,
		runOptionResolver:  defaultRunOptionResolver,
		tracker:            tracker,
		startSpan:          defaultStartSpan,
		translateCallbacks: nil,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{
			ID:   "user-msg-2",
			Role: types.RoleUser,
			Content: []any{
				map[string]any{"type": "binary", "mimeType": "image/jpeg", "url": "https://example.com/a.jpg"},
				map[string]any{"type": "text", "text": "hello"},
			},
		}},
	}

	ch, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	collectEvents(t, ch)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	var (
		found bool
		msg   types.Message
	)
	for _, evt := range tracker.events {
		custom, ok := evt.(*aguievents.CustomEvent)
		if !ok || custom.Name != multimodal.CustomEventNameUserMessage {
			continue
		}
		value, ok := custom.Value.(types.Message)
		require.True(t, ok)
		msg = value
		found = true
	}
	require.True(t, found)
	assert.Equal(t, "user-msg-2", msg.ID)
	assert.Equal(t, types.RoleUser, msg.Role)
	assert.Equal(t, "demo-user", msg.Name)
	contents, ok := msg.Content.([]types.InputContent)
	require.True(t, ok)
	require.Len(t, contents, 2)
	assert.Equal(t, types.InputContentTypeBinary, contents[0].Type)
	assert.Equal(t, "image/jpeg", contents[0].MimeType)
	assert.Equal(t, "https://example.com/a.jpg", contents[0].URL)
	assert.Equal(t, types.InputContentTypeText, contents[1].Type)
	assert.Equal(t, "hello", contents[1].Text)
}

func TestRunToolMessageSSEOrderAfterRunStarted(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event, 1)
			ch <- agentevent.New("inv", "assistant")
			close(ch)
			return ch, nil
		},
	}
	fakeTrans := &fakeTranslator{
		events: [][]aguievents.Event{
			{
				aguievents.NewActivityDeltaEvent(
					"activity-1",
					"graph.node.start",
					[]aguievents.JSONPatchOperation{
						{
							Op:   "add",
							Path: "/node",
							Value: map[string]any{
								"nodeId": "external_tool",
							},
						},
					},
				),
				aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")),
			},
		},
	}
	r := &runner{
		runner: underlying,
		translatorFactory: func(ctx context.Context, input *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:    NewOptions().UserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{
				ID:         "tool-msg-1",
				Role:       types.RoleTool,
				Content:    "tool result",
				ToolCallID: "call-1",
			},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 4)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	assert.IsType(t, (*aguievents.ToolCallResultEvent)(nil), evts[1])
	assert.IsType(t, (*aguievents.ActivityDeltaEvent)(nil), evts[2])
	assert.IsType(t, (*aguievents.TextMessageStartEvent)(nil), evts[3])
	resultEvent, ok := evts[1].(*aguievents.ToolCallResultEvent)
	require.True(t, ok)
	assert.Equal(t, "tool-msg-1", resultEvent.MessageID)
	assert.Equal(t, "call-1", resultEvent.ToolCallID)
	assert.Equal(t, "tool result", resultEvent.Content)
	require.Len(t, fakeTrans.seen, 1)
	assert.Equal(t, "assistant", fakeTrans.seen[0].Author)
	assert.False(t, fakeTrans.seen[0].Response.IsToolResultResponse())
}

func TestRunToolMessageTranslatedWhenEnabled(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	fakeTrans := &fakeTranslator{
		events: [][]aguievents.Event{{
			aguievents.NewCustomEvent("translated-tool-result", aguievents.WithValue("ok")),
		}},
	}
	r := &runner{
		runner: underlying,
		translatorFactory: func(ctx context.Context, input *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:                    NewOptions().UserIDResolver,
		stateResolver:                     defaultStateResolver,
		runOptionResolver:                 defaultRunOptionResolver,
		startSpan:                         defaultStartSpan,
		toolResultInputTranslationEnabled: true,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{
				ID:         "tool-msg-1",
				Role:       types.RoleTool,
				Content:    "tool result",
				Name:       "calculator",
				ToolCallID: "call-1",
			},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	customEvent, ok := evts[1].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, "translated-tool-result", customEvent.Name)
	require.Len(t, fakeTrans.seen, 1)
	seen := fakeTrans.seen[0]
	require.NotNil(t, seen)
	assert.Equal(t, toolResultInputEventAuthor, seen.Author)
	assert.Empty(t, seen.Tag)
	assert.Equal(t, "tool-msg-1", seen.ID)
	require.NotNil(t, seen.Response)
	assert.Equal(t, model.ObjectTypeToolResponse, seen.Response.Object)
	assert.True(t, seen.Response.IsToolResultResponse())
	require.Len(t, seen.Response.Choices, 1)
	assert.Equal(t, model.RoleTool, seen.Response.Choices[0].Message.Role)
	assert.Equal(t, "tool result", seen.Response.Choices[0].Message.Content)
	assert.Equal(t, "call-1", seen.Response.Choices[0].Message.ToolID)
	assert.Equal(t, "calculator", seen.Response.Choices[0].Message.ToolName)
}

func TestRunTailToolMessagesTranslatedWhenEnabled(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	fakeTrans := &fakeTranslator{
		events: [][]aguievents.Event{
			{aguievents.NewCustomEvent("translated-tool-result-1", aguievents.WithValue("one"))},
			{aguievents.NewCustomEvent("translated-tool-result-2", aguievents.WithValue("two"))},
		},
	}
	r := &runner{
		runner: underlying,
		translatorFactory: func(ctx context.Context, input *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:                    NewOptions().UserIDResolver,
		stateResolver:                     defaultStateResolver,
		runOptionResolver:                 defaultRunOptionResolver,
		startSpan:                         defaultStartSpan,
		toolResultInputTranslationEnabled: true,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{ID: "assistant", Role: types.RoleAssistant, Content: "calling tools"},
			{ID: "tool-msg-1", Role: types.RoleTool, Content: "tool result 1", Name: "calculator", ToolCallID: "call-1"},
			{ID: "tool-msg-2", Role: types.RoleTool, Content: "tool result 2", Name: "search", ToolCallID: "call-2"},
		},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 3)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	custom1, ok := evts[1].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, "translated-tool-result-1", custom1.Name)
	custom2, ok := evts[2].(*aguievents.CustomEvent)
	require.True(t, ok)
	assert.Equal(t, "translated-tool-result-2", custom2.Name)
	require.Len(t, fakeTrans.seen, 2)
	assert.Equal(t, "tool-msg-1", fakeTrans.seen[0].ID)
	assert.Equal(t, "tool result 1", fakeTrans.seen[0].Response.Choices[0].Message.Content)
	assert.Equal(t, "call-1", fakeTrans.seen[0].Response.Choices[0].Message.ToolID)
	assert.Equal(t, "calculator", fakeTrans.seen[0].Response.Choices[0].Message.ToolName)
	assert.Equal(t, "tool-msg-2", fakeTrans.seen[1].ID)
	assert.Equal(t, "tool result 2", fakeTrans.seen[1].Response.Choices[0].Message.Content)
	assert.Equal(t, "call-2", fakeTrans.seen[1].Response.Choices[0].Message.ToolID)
	assert.Equal(t, "search", fakeTrans.seen[1].Response.Choices[0].Message.ToolName)
}

func TestRunRunOptionResolverError(t *testing.T) {
	underlying := &fakeRunner{}
	fakeTrans := &fakeTranslator{}
	wantErr := errors.New("resolver broke")
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver: NewOptions().UserIDResolver,
		stateResolver:  defaultStateResolver,
		runOptionResolver: func(ctx context.Context, in *adapter.RunAgentInput) ([]agent.RunOption, error) {
			assert.Same(t, input, in)
			return nil, wantErr
		},
	}

	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "resolve run option")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunExternalToolConversionError(t *testing.T) {
	const (
		errResolveExternalToolsPrefix = "resolve external tools"
		toolDescription               = "missing name"
	)

	called := false
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			called = true
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(underlying)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
		Tools: []types.Tool{{
			Description: toolDescription,
		}},
	}

	eventsCh, err := r.Run(context.Background(), input)

	assert.Nil(t, eventsCh)
	require.Error(t, err)
	assert.ErrorContains(t, err, errResolveExternalToolsPrefix)
	assert.ErrorContains(t, err, errAGUIToolNameRequired)
	assert.False(t, called)
}

func TestRunStartSpanError(t *testing.T) {
	startErr := errors.New("start span fail")
	underlying := &fakeRunner{}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return &fakeTranslator{}, nil
		},
		userIDResolver: defaultUserIDResolver,
		stateResolver:  defaultStateResolver,
		runOptionResolver: func(ctx context.Context, in *adapter.RunAgentInput) ([]agent.RunOption, error) {
			assert.Same(t, input, in)
			return nil, nil
		},
		startSpan: func(ctx context.Context, in *adapter.RunAgentInput) (context.Context, trace.Span, error) {
			assert.Same(t, input, in)
			return ctx, trace.SpanFromContext(ctx), startErr
		},
	}

	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.ErrorIs(t, err, startErr)
	assert.Equal(t, 0, underlying.calls)
}

func TestRunLastMessageContentArray(t *testing.T) {
	messageCh := make(chan model.Message, 1)
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			messageCh <- message
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{
			Role: types.RoleUser,
			Content: []types.InputContent{
				{
					Type: types.InputContentTypeImage,
					Source: &types.InputContentSource{
						Type:  types.InputContentSourceTypeURL,
						Value: "https://example.com/resource/download?id=1",
					},
				},
				{Type: types.InputContentTypeText, Text: "图中有哪些信息?"},
			},
		}},
	}
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}

	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	require.NotNil(t, eventsCh)
	collectEvents(t, eventsCh)

	gotMessage := <-messageCh
	assert.Equal(t, model.RoleUser, gotMessage.Role)
	assert.Empty(t, gotMessage.Content)
	require.Len(t, gotMessage.ContentParts, 2)
	assert.Equal(t, model.ContentTypeImage, gotMessage.ContentParts[0].Type)
	require.NotNil(t, gotMessage.ContentParts[0].Image)
	assert.Equal(t, "https://example.com/resource/download?id=1", gotMessage.ContentParts[0].Image.URL)
	assert.Empty(t, gotMessage.ContentParts[0].Image.Detail)
	assert.Equal(t, model.ContentTypeText, gotMessage.ContentParts[1].Type)
	require.NotNil(t, gotMessage.ContentParts[1].Text)
	assert.Equal(t, "图中有哪些信息?", *gotMessage.ContentParts[1].Text)
	assert.Equal(t, 1, underlying.calls)
}

func TestInputMessagesFromRunAgentInputConvertsInputContentsFromAny(t *testing.T) {
	input := &adapter.RunAgentInput{
		Messages: []types.Message{{
			ID:   "msg-1",
			Role: types.RoleUser,
			Content: []any{
				map[string]any{"type": "binary", "mimeType": "image/jpeg", "url": "https://example.com/a.jpg"},
				map[string]any{"type": "text", "text": "hello"},
			},
		}},
	}

	got, err := inputMessagesFromRunAgentInput(input)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.inputMessage)
	assert.Equal(t, "msg-1", got.inputID)
	require.NotNil(t, got.userMessage)

	assert.Equal(t, model.RoleUser, got.inputMessage.Role)
	assert.Empty(t, got.inputMessage.Content)
	require.Len(t, got.inputMessage.ContentParts, 2)
	assert.Equal(t, model.ContentTypeImage, got.inputMessage.ContentParts[0].Type)
	require.NotNil(t, got.inputMessage.ContentParts[0].Image)
	assert.Equal(t, "https://example.com/a.jpg", got.inputMessage.ContentParts[0].Image.URL)

	contents, ok := got.userMessage.Content.([]types.InputContent)
	require.True(t, ok)
	require.Len(t, contents, 2)
	assert.Equal(t, types.InputContentTypeBinary, contents[0].Type)
	assert.Equal(t, "image/jpeg", contents[0].MimeType)
	assert.Equal(t, "https://example.com/a.jpg", contents[0].URL)
	assert.Equal(t, types.InputContentTypeText, contents[1].Type)
	assert.Equal(t, "hello", contents[1].Text)
}

func TestInputMessagesFromRunAgentInputCollectsTailToolMessages(t *testing.T) {
	input := &adapter.RunAgentInput{
		Messages: []types.Message{
			{ID: "old-tool", Role: types.RoleTool, Content: "old", ToolCallID: "old-call"},
			{ID: "assistant", Role: types.RoleAssistant, Content: "calling tools"},
			{ID: "tool-msg-1", Role: types.RoleTool, Content: "result 1", Name: "search", ToolCallID: "call-1"},
			{ID: "tool-msg-2", Role: types.RoleTool, Content: "result 2", Name: "lookup", ToolCallID: "call-2"},
		},
	}
	got, err := inputMessagesFromRunAgentInput(input)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.inputMessage)
	assert.Equal(t, "tool-msg-2", got.inputID)
	assert.Nil(t, got.userMessage)
	assert.Equal(t, model.RoleTool, got.inputMessage.Role)
	assert.Equal(t, "result 2", got.inputMessage.Content)
	assert.Equal(t, "call-2", got.inputMessage.ToolID)
	require.Len(t, got.toolMessages, 2)
	assert.Equal(t, "tool-msg-1", got.toolMessages[0].messageID)
	assert.Equal(t, "result 1", got.toolMessages[0].message.Content)
	assert.Equal(t, "search", got.toolMessages[0].message.ToolName)
	assert.Equal(t, "call-1", got.toolMessages[0].message.ToolID)
	assert.Equal(t, "tool-msg-2", got.toolMessages[1].messageID)
	assert.Equal(t, "result 2", got.toolMessages[1].message.Content)
	assert.Equal(t, "lookup", got.toolMessages[1].message.ToolName)
	assert.Equal(t, "call-2", got.toolMessages[1].message.ToolID)
}

func TestRunLastMessageContentNotString(t *testing.T) {
	underlying := &fakeRunner{}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{
			Role:    types.RoleUser,
			Content: map[string]any{"invalid": "payload"},
		}},
	}
	startSpanCalled := false
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan: func(ctx context.Context, in *adapter.RunAgentInput) (context.Context, trace.Span, error) {
			assert.Same(t, input, in)
			startSpanCalled = true
			return ctx, trace.SpanFromContext(ctx), nil
		},
	}

	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.ErrorContains(t, err, "build input message")
	assert.ErrorContains(t, err, "last message content is not a string")
	assert.False(t, startSpanCalled)
	assert.Equal(t, 0, underlying.calls)
}

func TestRunToolMessageContentNotString(t *testing.T) {
	underlying := &fakeRunner{}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{
			ID:         "tool-msg",
			Role:       types.RoleTool,
			Content:    map[string]any{"invalid": "payload"},
			ToolCallID: "call-1",
		}},
	}
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}
	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.ErrorContains(t, err, "build input message")
	assert.ErrorContains(t, err, "tool message \"tool-msg\" content is not a string")
	assert.Equal(t, 0, underlying.calls)
}

func TestRunFlushesTracker(t *testing.T) {
	recorder := &flushRecorder{}
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		tracker:           recorder,
		startSpan:         defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	ch, err := r.Run(context.Background(), input)
	assert.NoError(t, err)
	collectEvents(t, ch)
	assert.GreaterOrEqual(t, recorder.appendCount, 1)
	assert.Equal(t, 0, recorder.flushCount)
	assert.Equal(t, 1, recorder.closeCount)
}

func TestRunFlushesInitialTrackBeforePublishingRunStarted(t *testing.T) {
	for _, role := range []types.Role{types.RoleUser, types.RoleTool} {
		t.Run(string(role), func(t *testing.T) {
			tracker := newBlockingInitialFlushTracker()
			baseStarted := make(chan struct{}, 1)
			underlying := &fakeRunner{run: func(context.Context, string, string, model.Message,
				...agent.RunOption) (<-chan *agentevent.Event, error) {
				baseStarted <- struct{}{}
				ch := make(chan *agentevent.Event)
				close(ch)
				return ch, nil
			}}
			r := &runner{
				runner:            underlying,
				translatorFactory: defaultTranslatorFactory,
				userIDResolver:    defaultUserIDResolver,
				stateResolver:     defaultStateResolver,
				runOptionResolver: defaultRunOptionResolver,
				tracker:           tracker,
				startSpan:         defaultStartSpan,
				flushInterval:     time.Hour,
			}
			message := types.Message{Role: role, Content: "input"}
			if role == types.RoleTool {
				message.ToolCallID = "call"
			}
			events, err := r.Run(context.Background(), &adapter.RunAgentInput{
				ThreadID: "thread", RunID: "run", Messages: []types.Message{message},
			})
			require.NoError(t, err)
			select {
			case <-tracker.flushStarted:
			case <-time.After(time.Second):
				require.FailNow(t, "timeout waiting for initial track flush")
			}
			select {
			case evt := <-events:
				require.FailNowf(t, "RUN_STARTED published before initial flush", "%T", evt)
			case <-baseStarted:
				require.FailNow(t, "base runner started before initial RUN_STARTED was published")
			default:
			}

			gotTypes := tracker.eventTypes()
			if role == types.RoleUser {
				require.Equal(t, []aguievents.EventType{
					aguievents.EventTypeCustom,
					aguievents.EventTypeRunStarted,
				}, gotTypes)
			} else {
				require.Equal(t, []aguievents.EventType{aguievents.EventTypeRunStarted}, gotTypes)
			}
			close(tracker.releaseFlush)
			started, ok := waitForNextEvent(t, events).(*aguievents.RunStartedEvent)
			require.True(t, ok)
			require.Equal(t, "run", started.RunID())
			collectEvents(t, events)
			require.Equal(t, 1, tracker.flushCalls())
			require.Equal(t, 1, tracker.countType(aguievents.EventTypeRunStarted))
			require.Equal(t, 1, underlying.calls)
		})
	}
}

func TestRunSkipsInitialTrackFlushWhenPeriodicFlushDisabled(t *testing.T) {
	for _, follow := range []bool{false, true} {
		t.Run(fmt.Sprintf("follow_%t", follow), func(t *testing.T) {
			recorder := &flushRecorder{}
			underlying := &fakeRunner{run: func(context.Context, string, string, model.Message,
				...agent.RunOption) (<-chan *agentevent.Event, error) {
				ch := make(chan *agentevent.Event)
				close(ch)
				return ch, nil
			}}
			r := &runner{
				runner:                        underlying,
				translatorFactory:             defaultTranslatorFactory,
				userIDResolver:                defaultUserIDResolver,
				stateResolver:                 defaultStateResolver,
				runOptionResolver:             defaultRunOptionResolver,
				tracker:                       recorder,
				startSpan:                     defaultStartSpan,
				flushInterval:                 0,
				messagesSnapshotFollowEnabled: follow,
			}
			events, err := r.Run(context.Background(), &adapter.RunAgentInput{
				ThreadID: "thread", RunID: "run",
				Messages: []types.Message{{Role: types.RoleUser, Content: "input"}},
			})
			require.NoError(t, err)
			collectEvents(t, events)
			require.Equal(t, 0, recorder.flushCount)
			require.Equal(t, 1, recorder.closeCount)
		})
	}
}

func TestRunFlushesHookEventsWhileWrappedRunnerInitializes(t *testing.T) {
	tracker := &blockingInitialFlushTracker{flushCallsCh: make(chan int, 16)}
	wrappedRunStarted := make(chan struct{})
	releaseWrappedRun := make(chan struct{})
	agentEvents := make(chan *agentevent.Event)
	var releaseWrappedRunOnce sync.Once
	var closeAgentEventsOnce sync.Once
	t.Cleanup(func() {
		releaseWrappedRunOnce.Do(func() { close(releaseWrappedRun) })
		closeAgentEventsOnce.Do(func() { close(agentEvents) })
	})
	underlying := &fakeRunner{run: func(context.Context, string, string, model.Message,
		...agent.RunOption) (<-chan *agentevent.Event, error) {
		close(wrappedRunStarted)
		<-releaseWrappedRun
		return agentEvents, nil
	}}
	hookEmitted := make(chan struct{})
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		tracker:           tracker,
		startSpan:         defaultStartSpan,
		flushInterval:     5 * time.Millisecond,
		runHooks: []RunHook{func(ctx context.Context, run *Run) error {
			err := run.Emit(ctx, aguievents.NewCustomEvent("initializing"))
			close(hookEmitted)
			return err
		}},
	}
	events, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread", RunID: "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "input"}},
	})
	require.NoError(t, err)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for range events {
		}
	}()
	waitForFlushCall(t, tracker.flushCallsCh, 1)
	select {
	case <-wrappedRunStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for wrapped runner to start")
	}
	select {
	case <-hookEmitted:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for hook event")
	}
	waitForFlushCall(t, tracker.flushCallsCh, tracker.flushCalls()+1)
	require.Equal(t, 1, tracker.countCustomEventName("initializing"))

	releaseWrappedRunOnce.Do(func() { close(releaseWrappedRun) })
	closeAgentEventsOnce.Do(func() { close(agentEvents) })
	select {
	case <-drained:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for run to finish")
	}
	require.Equal(t, 1, underlying.calls)
}

func TestRunInitialTrackFlushFailureDoesNotAbortRun(t *testing.T) {
	tracker := &blockingInitialFlushTracker{
		flushCallsCh: make(chan int, 16),
		flushErrFn: func(call int) error {
			if call == 1 {
				return errors.New("flush failed")
			}
			return nil
		},
	}
	wrappedRunStarted := make(chan struct{})
	releaseWrappedRun := make(chan struct{})
	agentEvents := make(chan *agentevent.Event)
	var releaseWrappedRunOnce sync.Once
	var closeAgentEventsOnce sync.Once
	t.Cleanup(func() {
		releaseWrappedRunOnce.Do(func() { close(releaseWrappedRun) })
		closeAgentEventsOnce.Do(func() { close(agentEvents) })
	})
	underlying := &fakeRunner{run: func(context.Context, string, string, model.Message,
		...agent.RunOption) (<-chan *agentevent.Event, error) {
		close(wrappedRunStarted)
		<-releaseWrappedRun
		return agentEvents, nil
	}}
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		tracker:           tracker,
		startSpan:         defaultStartSpan,
		flushInterval:     5 * time.Millisecond,
	}
	events, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread", RunID: "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "input"}},
	})
	require.NoError(t, err)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, events))
	waitForFlushCall(t, tracker.flushCallsCh, 1)
	select {
	case <-wrappedRunStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for wrapped runner to start")
	}
	select {
	case call := <-tracker.flushCallsCh:
		require.FailNowf(t, "periodic flush started after failed startup flush", "call %d", call)
	case <-time.After(30 * time.Millisecond):
	}

	releaseWrappedRunOnce.Do(func() { close(releaseWrappedRun) })
	waitForFlushCall(t, tracker.flushCallsCh, 2)
	closeAgentEventsOnce.Do(func() { close(agentEvents) })
	collectEvents(t, events)
	require.GreaterOrEqual(t, tracker.flushCalls(), 2)
	require.Equal(t, 1, underlying.calls)
}

func TestRunConsumerMutationDoesNotChangeBufferedHistory(t *testing.T) {
	ctx := context.Background()
	svc := inmemory.NewSessionService()
	underlying := &fakeRunner{run: func(context.Context, string, string, model.Message,
		...agent.RunOption) (<-chan *agentevent.Event, error) {
		ch := make(chan *agentevent.Event)
		close(ch)
		return ch, nil
	}}
	value := map[string]any{"state": "original"}
	hookEvent := aguievents.NewCustomEvent("original", aguievents.WithValue(value))
	releaseHook := make(chan struct{})
	var releaseHookOnce sync.Once
	t.Cleanup(func() { releaseHookOnce.Do(func() { close(releaseHook) }) })
	r := New(
		underlying,
		WithAppName("app"),
		WithSessionService(svc),
		WithFlushInterval(time.Hour),
		WithRunHook(func(ctx context.Context, run *Run) error {
			err := run.Emit(ctx, hookEvent)
			<-releaseHook
			return err
		}),
	)
	events, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread", RunID: "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "input"}},
	})
	require.NoError(t, err)

	require.IsType(t, (*aguievents.RunStartedEvent)(nil), waitForNextEvent(t, events))
	received, ok := waitForNextEvent(t, events).(*aguievents.CustomEvent)
	require.True(t, ok)
	require.Equal(t, "original", received.Name)
	received.Name = "mutated"
	value["state"] = "changed"
	releaseHookOnce.Do(func() { close(releaseHook) })
	collectEvents(t, events)

	key := session.Key{AppName: "app", UserID: "user", SessionID: "thread"}
	trackEvents, err := svc.GetTrackEvents(ctx, key, aguitrack.TrackAGUI)
	require.NoError(t, err)
	found := false
	for _, trackEvent := range trackEvents.Events {
		parsed, parseErr := aguievents.EventFromJSON(trackEvent.Payload)
		require.NoError(t, parseErr)
		custom, ok := parsed.(*aguievents.CustomEvent)
		if !ok || custom.Name != "original" {
			continue
		}
		found = true
		require.Equal(t, map[string]any{"state": "original"}, custom.Value)
	}
	require.True(t, found)
}

func TestRecordTrackEventUsesDetachedPersistenceContext(t *testing.T) {
	recorder := &contextRecorderTracker{}
	r := &runner{
		tracker:                 recorder,
		trackPersistenceTimeout: time.Second,
	}
	parentCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := r.recordTrackEvent(
		parentCtx,
		session.Key{AppName: "app", UserID: "user", SessionID: "thread"},
		aguievents.NewRunStartedEvent("thread", "run"),
	)
	require.NoError(t, err)

	assert.NoError(t, recorder.ctxErr)
	assert.True(t, recorder.hasDeadline)
	assert.False(t, recorder.deadline.IsZero())
}

func TestRecordTrackEventTimeoutBoundsDetachedPersistence(t *testing.T) {
	r := &runner{
		tracker:                 deadlineWaitingTracker{},
		trackPersistenceTimeout: 10 * time.Millisecond,
	}

	start := time.Now()
	err := r.recordTrackEvent(
		context.Background(),
		session.Key{AppName: "app", UserID: "user", SessionID: "thread"},
		aguievents.NewRunStartedEvent("thread", "run"),
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}

func TestRunSSEDoesNotWaitForInFlightTrackFlushPersistence(t *testing.T) {
	agentEvents := make(chan *agentevent.Event, 2)
	underlying := &fakeRunner{
		run: func(context.Context, string, string, model.Message, ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	appendStarted := make(chan struct{})
	releaseAppend := make(chan struct{})
	var appendOnce sync.Once
	svc := &testSessionService{
		appendTrackFn: func(_ context.Context, _ *session.Session, trackEvent *session.TrackEvent,
			_ ...session.Option) error {
			parsed, err := aguievents.EventFromJSON(trackEvent.Payload)
			if err != nil {
				return err
			}
			if _, ok := parsed.(*aguievents.TextMessageContentEvent); ok {
				appendOnce.Do(func() { close(appendStarted) })
				<-releaseAppend
			}
			return nil
		},
	}
	r := New(
		underlying,
		WithAppName("demo"),
		WithSessionService(svc),
		WithFlushInterval(time.Millisecond),
		WithTrackPersistenceTimeout(time.Second),
	).(*runner)
	eventsCh, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	waitForAGUIEventType(t, eventsCh, (*aguievents.RunStartedEvent)(nil))
	agentEvents <- &agentevent.Event{Response: &model.Response{
		ID:        "assistant-1",
		Object:    model.ObjectTypeChatCompletionChunk,
		IsPartial: true,
		Choices: []model.Choice{{
			Delta: model.Message{Role: model.RoleAssistant, Content: "hello"},
		}},
	}}
	content := waitForTextMessageContent(t, eventsCh)
	assert.Equal(t, "assistant-1", content.MessageID)
	assert.Equal(t, "hello", content.Delta)
	select {
	case <-appendStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for track flush persistence")
	}
	agentEvents <- &agentevent.Event{Response: &model.Response{
		ID:        "assistant-1",
		Object:    model.ObjectTypeChatCompletionChunk,
		IsPartial: true,
		Choices: []model.Choice{{
			Delta: model.Message{Role: model.RoleAssistant, Content: "world"},
		}},
	}}
	content = waitForTextMessageContent(t, eventsCh)
	assert.Equal(t, "assistant-1", content.MessageID)
	assert.Equal(t, "world", content.Delta)
	close(releaseAppend)
	close(agentEvents)
	collectEvents(t, eventsCh)
}

func TestNewWithSessionServiceEnablesTracker(t *testing.T) {
	underlying := &fakeRunner{
		run: func(context.Context, string, string, model.Message, ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(underlying, WithSessionService(inmemory.NewSessionService()))
	run, ok := r.(*runner)
	assert.True(t, ok)
	assert.NotNil(t, run.tracker)
}

type nonTrackSessionService struct {
	session.Service
}

func TestNewWithSessionServiceWithoutTrackDisablesTracker(t *testing.T) {
	r := New(nil, WithSessionService(nonTrackSessionService{Service: inmemory.NewSessionService()}))
	run, ok := r.(*runner)
	assert.True(t, ok)
	assert.Nil(t, run.tracker)
}

func TestRunRejectsConcurrentSession(t *testing.T) {
	ch := make(chan *agentevent.Event)
	underlying := &fakeRunner{
		run: func(context.Context, string, string, model.Message, ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return ch, nil
		},
	}
	r := New(underlying).(*runner)

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}

	events1, err := r.Run(context.Background(), input)
	assert.NoError(t, err)

	input2 := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run-2",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi again"}},
	}
	events2, err := r.Run(context.Background(), input2)
	assert.Nil(t, events2)
	assert.Error(t, err)
	assert.ErrorIs(t, err, ErrRunAlreadyExists)

	close(ch)
	collectEvents(t, events1)
}

func TestRunClosesEventsAfterCleanup(t *testing.T) {
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	endStarted := make(chan struct{}, 2)
	releaseEnd := make(chan struct{})
	var releaseOnce sync.Once
	releaseSpan := func() {
		releaseOnce.Do(func() {
			close(releaseEnd)
		})
	}
	defer releaseSpan()
	span := &blockingSpan{
		Span:       trace.SpanFromContext(context.Background()),
		endStarted: endStarted,
		releaseEnd: releaseEnd,
	}
	r := &runner{
		runner:            underlying,
		translatorFactory: defaultTranslatorFactory,
		userIDResolver:    defaultUserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan: func(ctx context.Context, in *adapter.RunAgentInput) (context.Context, trace.Span, error) {
			return ctx, span, nil
		},
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	events1, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	waitForNextEvent(t, events1)
	select {
	case <-endStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for span end")
	}
	select {
	case _, ok := <-events1:
		require.True(t, ok, "events closed before cleanup completed")
	default:
	}
	input2 := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run-2",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi again"}},
	}
	events2, err := r.Run(context.Background(), input2)
	require.NoError(t, err)
	waitForNextEvent(t, events2)
	releaseSpan()
	waitForChannelClose(t, events1)
	waitForChannelClose(t, events2)
}

func TestRunRunOptionResolverOptions(t *testing.T) {
	fakeTrans := &fakeTranslator{}
	resolverCalled := false
	optionsApplied := false
	underlying := &fakeRunner{}
	underlying.run = func(ctx context.Context,
		userID, sessionID string,
		message model.Message,
		opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
		assert.Equal(t, "user-123", userID)
		assert.Len(t, opts, 1)
		var runOpts agent.RunOptions
		for _, opt := range opts {
			opt(&runOpts)
		}
		assert.Equal(t, "resolver-request-id", runOpts.RequestID)
		optionsApplied = true
		ch := make(chan *agentevent.Event)
		go func() {
			close(ch)
		}()
		return ch, nil
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver: func(context.Context, *adapter.RunAgentInput) (string, error) {
			return "user-123", nil
		},
		stateResolver: defaultStateResolver,
		runOptionResolver: func(ctx context.Context, in *adapter.RunAgentInput) ([]agent.RunOption, error) {
			assert.Same(t, input, in)
			resolverCalled = true
			return []agent.RunOption{agent.WithRequestID("resolver-request-id")}, nil
		},
		startSpan: defaultStartSpan,
	}

	eventsCh, err := r.Run(context.Background(), input)
	assert.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	assert.NotEmpty(t, evts)
	assert.True(t, resolverCalled)
	assert.True(t, optionsApplied)
	assert.Equal(t, 1, underlying.calls)
}

func TestRunStateResolverMergesRuntimeState(t *testing.T) {
	var runOpts agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			for _, opt := range opts {
				opt(&runOpts)
			}
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(
		underlying,
		WithStateResolver(func(context.Context, *adapter.RunAgentInput) (map[string]any, error) {
			return map[string]any{
				"k1":                  "v1",
				graph.CfgKeyLineageID: "from-state",
			}, nil
		}),
		WithRunOptionResolver(func(context.Context, *adapter.RunAgentInput) ([]agent.RunOption, error) {
			return []agent.RunOption{
				agent.WithRuntimeState(map[string]any{
					graph.CfgKeyLineageID: "from-runopt",
					"k2":                  "v2",
				}),
			}, nil
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	_ = collectEvents(t, eventsCh)

	require.NotNil(t, runOpts.RuntimeState)
	assert.Equal(t, "v1", runOpts.RuntimeState["k1"])
	assert.Equal(t, "from-state", runOpts.RuntimeState[graph.CfgKeyLineageID])
	assert.Equal(t, "v2", runOpts.RuntimeState["k2"])
}

func TestRunDefaultStateResolverForwardsObjectState(t *testing.T) {
	var runOpts agent.RunOptions
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			for _, opt := range opts {
				opt(&runOpts)
			}
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := New(underlying)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		State:    map[string]any{"document": "hello"},
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	_ = collectEvents(t, eventsCh)

	require.NotNil(t, runOpts.RuntimeState)
	assert.Equal(t, "hello", runOpts.RuntimeState["document"])
}

func TestRunStateResolverError(t *testing.T) {
	underlying := &fakeRunner{}
	wantErr := errors.New("state resolver failed")
	r := New(
		underlying,
		WithStateResolver(func(context.Context, *adapter.RunAgentInput) (map[string]any, error) {
			return nil, wantErr
		}),
	)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := r.Run(context.Background(), input)
	assert.Nil(t, eventsCh)
	assert.ErrorContains(t, err, "resolve state")
	assert.ErrorIs(t, err, wantErr)
	assert.Equal(t, 0, underlying.calls)
}

func TestRunTranslateError(t *testing.T) {
	fakeTrans := &fakeTranslator{err: errors.New("bad event")}
	eventsCh := make(chan *agentevent.Event, 1)
	eventsCh <- &agentevent.Event{}
	close(eventsCh)

	underlying := &fakeRunner{}
	underlying.run = func(ctx context.Context,
		userID, sessionID string,
		message model.Message,
		_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
		return eventsCh, nil
	}

	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:    NewOptions().UserIDResolver,
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	aguiCh, err := r.Run(context.Background(), input)
	assert.NoError(t, err)
	evts := collectEvents(t, aguiCh)
	assert.Len(t, evts, 2)
	_, ok := evts[1].(*aguievents.RunErrorEvent)
	assert.True(t, ok)
}

func TestRunNormal(t *testing.T) {
	fakeTrans := &fakeTranslator{events: [][]aguievents.Event{
		{aguievents.NewTextMessageStartEvent("msg-1")},
		{aguievents.NewTextMessageEndEvent("msg-1"), aguievents.NewRunFinishedEvent("thread", "run")},
	}}

	underlying := &fakeRunner{}
	underlying.run = func(ctx context.Context,
		userID, sessionID string,
		message model.Message,
		_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
		assert.Equal(t, "user-123", userID)
		assert.Equal(t, "thread", sessionID)
		ch := make(chan *agentevent.Event, 2)
		ch <- &agentevent.Event{}
		ch <- &agentevent.Event{}
		close(ch)
		return ch, nil
	}
	r := &runner{
		runner: underlying,
		translatorFactory: func(_ context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver: func(context.Context, *adapter.RunAgentInput) (string, error) {
			return "user-123", nil
		},
		stateResolver:     defaultStateResolver,
		runOptionResolver: defaultRunOptionResolver,
		startSpan:         defaultStartSpan,
	}

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}

	aguiCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, aguiCh)
	assert.Len(t, evts, 4)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	assert.IsType(t, (*aguievents.TextMessageStartEvent)(nil), evts[1])
	assert.IsType(t, (*aguievents.TextMessageEndEvent)(nil), evts[2])
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), evts[3])
	assert.Equal(t, 1, underlying.calls)
}

func TestRunAgentInputHook(t *testing.T) {
	t.Run("replace input", func(t *testing.T) {
		underlying := &fakeRunner{}
		underlying.run = func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			assert.Equal(t, "user-123", userID)
			assert.Equal(t, "new-thread", sessionID)
			assert.Equal(t, "new message", message.Content)
			ch := make(chan *agentevent.Event)
			go func() {
				close(ch)
			}()
			return ch, nil
		}
		baseInput := &adapter.RunAgentInput{
			ThreadID: "thread",
			RunID:    "run",
			Messages: []types.Message{{Role: types.RoleUser, Content: "old"}},
		}
		replaced := &adapter.RunAgentInput{
			ThreadID: "new-thread",
			RunID:    "run",
			Messages: []types.Message{{Role: types.RoleUser, Content: "new message"}},
		}
		r := &runner{
			runner: underlying,
			translatorFactory: func(ctx context.Context, _ *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
				return &fakeTranslator{}, nil
			},
			userIDResolver: func(ctx context.Context, input *adapter.RunAgentInput) (string, error) {
				assert.Equal(t, replaced, input)
				return "user-123", nil
			},
			stateResolver: defaultStateResolver,
			runAgentInputHook: func(ctx context.Context, input *adapter.RunAgentInput) (*adapter.RunAgentInput, error) {
				assert.Equal(t, baseInput, input)
				return replaced, nil
			},
			runOptionResolver: defaultRunOptionResolver,
			startSpan:         defaultStartSpan,
		}

		eventsCh, err := r.Run(context.Background(), baseInput)
		assert.NoError(t, err)
		collectEvents(t, eventsCh)
		assert.Equal(t, 1, underlying.calls)
	})

	t.Run("nil hook result keeps original", func(t *testing.T) {
		underlying := &fakeRunner{}
		underlying.run = func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			assert.Equal(t, "thread", sessionID)
			ch := make(chan *agentevent.Event)
			go func() {
				close(ch)
			}()
			return ch, nil
		}
		originalInput := &adapter.RunAgentInput{
			ThreadID: "thread",
			RunID:    "run",
			Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
		}
		r := &runner{
			runner: underlying,
			translatorFactory: func(ctx context.Context, in *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
				assert.Same(t, originalInput, in)
				return &fakeTranslator{}, nil
			},
			userIDResolver: func(ctx context.Context, in *adapter.RunAgentInput) (string, error) {
				assert.Same(t, originalInput, in)
				return "user", nil
			},
			stateResolver: defaultStateResolver,
			runAgentInputHook: func(ctx context.Context, in *adapter.RunAgentInput) (*adapter.RunAgentInput, error) {
				return nil, nil
			},
			runOptionResolver: defaultRunOptionResolver,
			startSpan:         defaultStartSpan,
		}

		ch, err := r.Run(context.Background(), originalInput)
		assert.NoError(t, err)
		collectEvents(t, ch)
		assert.Equal(t, 1, underlying.calls)
	})

	t.Run("hook error bubbles up", func(t *testing.T) {
		wantErr := errors.New("hook fail")
		r := &runner{
			runner: &fakeRunner{},
			runAgentInputHook: func(ctx context.Context, input *adapter.RunAgentInput) (*adapter.RunAgentInput, error) {
				return nil, wantErr
			},
			runOptionResolver: defaultRunOptionResolver,
			startSpan:         defaultStartSpan,
		}
		_, err := r.Run(context.Background(), &adapter.RunAgentInput{})
		assert.Error(t, err)
		assert.ErrorContains(t, err, "run input hook")
		assert.ErrorIs(t, err, wantErr)
	})
}

func TestRunnerHandleBeforeWithCallback(t *testing.T) {
	t.Run("without callback", func(t *testing.T) {
		base := agentevent.New("inv", "assistant")
		r := &runner{}
		got, err := r.handleBeforeTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Same(t, base, got)
	})
	t.Run("with callback", func(t *testing.T) {
		base := agentevent.New("inv", "assistant")
		replacement := agentevent.New("inv-replacement", "assistant")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return replacement, nil
				}),
		}
		got, err := r.handleBeforeTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Equal(t, replacement, got)
	})
	t.Run("return err", func(t *testing.T) {
		base := agentevent.New("inv", "assistant")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return nil, errors.New("fail")
				}),
		}
		got, err := r.handleBeforeTranslate(context.Background(), base)
		assert.Error(t, err)
		assert.Nil(t, got)
	})
	t.Run("both nil", func(t *testing.T) {
		base := agentevent.New("inv", "assistant")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return nil, nil
				}),
		}
		got, err := r.handleBeforeTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Same(t, base, got)
	})
	t.Run("multiple callbacks", func(t *testing.T) {
		base := agentevent.New("inv", "assistant")
		event1 := agentevent.New("inv-1", "assistant")
		event2 := agentevent.New("inv-2", "assistant")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return event1, nil
				}).
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return event2, nil
				}),
		}
		got, err := r.handleBeforeTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Equal(t, event1, got)
	})
	t.Run("multiple callbacks return nil", func(t *testing.T) {
		base := agentevent.New("inv", "assistant")
		event2 := agentevent.New("inv-2", "assistant")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return nil, nil
				}).
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return event2, nil
				}),
		}
		got, err := r.handleBeforeTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Equal(t, event2, got)
	})
	t.Run("multiple callbacks return err", func(t *testing.T) {
		base := agentevent.New("inv", "assistant")
		event2 := agentevent.New("inv-2", "assistant")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return nil, errors.New("fail")
				}).
				RegisterBeforeTranslate(func(ctx context.Context, event *agentevent.Event) (*agentevent.Event, error) {
					return event2, nil
				}),
		}
		got, err := r.handleBeforeTranslate(context.Background(), base)
		assert.Error(t, err)
		assert.Nil(t, got)
	})
}

func TestRunnerHandleAfterWithCallback(t *testing.T) {
	t.Run("without callback", func(t *testing.T) {
		base := aguievents.NewRunFinishedEvent("thread", "run")
		r := &runner{}
		got, err := r.handleAfterTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Same(t, base, got)
	})
	t.Run("with callback", func(t *testing.T) {
		base := aguievents.NewRunFinishedEvent("thread", "run")
		replacement := aguievents.NewRunErrorEvent("callback override")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return replacement, nil
				}),
		}
		got, err := r.handleAfterTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Equal(t, replacement, got)
	})
	t.Run("return err", func(t *testing.T) {
		base := aguievents.NewRunFinishedEvent("thread", "run")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return nil, errors.New("fail")
				}),
		}
		got, err := r.handleAfterTranslate(context.Background(), base)
		assert.Error(t, err)
		assert.Nil(t, got)
	})
	t.Run("both nil", func(t *testing.T) {
		base := aguievents.NewRunFinishedEvent("thread", "run")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return nil, nil
				}),
		}
		got, err := r.handleAfterTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Same(t, base, got)
	})
	t.Run("multiple callbacks", func(t *testing.T) {
		base := aguievents.NewRunFinishedEvent("thread", "run")
		event1 := aguievents.NewRunFinishedEvent("thread", "run")
		event2 := aguievents.NewRunFinishedEvent("thread", "run")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return event1, nil
				}).
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return event2, nil
				}),
		}
		got, err := r.handleAfterTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Equal(t, event1, got)
	})
	t.Run("multiple callbacks return nil", func(t *testing.T) {
		base := aguievents.NewRunFinishedEvent("thread", "run")
		event2 := aguievents.NewRunFinishedEvent("thread", "run")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return nil, nil
				}).
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return event2, nil
				}),
		}
		got, err := r.handleAfterTranslate(context.Background(), base)
		assert.NoError(t, err)
		assert.Equal(t, event2, got)
	})
	t.Run("multiple callbacks return err", func(t *testing.T) {
		base := aguievents.NewRunFinishedEvent("thread", "run")
		event2 := aguievents.NewRunFinishedEvent("thread", "run")
		r := &runner{
			translateCallbacks: translator.NewCallbacks().
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return nil, errors.New("fail")
				}).
				RegisterAfterTranslate(func(ctx context.Context, event aguievents.Event) (aguievents.Event, error) {
					return event2, nil
				}),
		}
		got, err := r.handleAfterTranslate(context.Background(), base)
		assert.Error(t, err)
		assert.Nil(t, got)
	})
}

func TestRunnerBeforeTranslateCallbackOverridesInput(t *testing.T) {
	original := agentevent.NewResponseEvent("inv", "assistant",
		&model.Response{
			ID:      "id",
			Object:  model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{Message: model.Message{Role: model.RoleAssistant, Content: "original"}}}})
	replacement := agentevent.NewResponseEvent("inv", "assistant",
		&model.Response{
			ID:      "id",
			Object:  model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{Message: model.Message{Role: model.RoleAssistant, Content: "replacement"}}}})

	callbacks := translator.NewCallbacks().
		RegisterBeforeTranslate(func(ctx context.Context, evt *agentevent.Event) (*agentevent.Event, error) {
			return replacement, nil
		})

	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event, 1)
			ch <- original
			close(ch)
			return ch, nil
		}}

	r := New(underlying, WithTranslateCallbacks(callbacks))

	input := &adapter.RunAgentInput{ThreadID: "thread", RunID: "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hello"}}}
	ch, err := r.Run(context.Background(), input)
	assert.NoError(t, err)
	out := collectEvents(t, ch)

	assert.Len(t, out, 4)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), out[0])
	assert.IsType(t, (*aguievents.TextMessageStartEvent)(nil), out[1])
	assert.IsType(t, (*aguievents.TextMessageContentEvent)(nil), out[2])
	assert.IsType(t, (*aguievents.TextMessageEndEvent)(nil), out[3])

	contentEvent, ok := out[2].(*aguievents.TextMessageContentEvent)
	assert.True(t, ok)
	assert.Equal(t, "replacement", contentEvent.Delta)
}

func TestRunnerAfterTranslateCallbackOverridesEmission(t *testing.T) {
	replacement := aguievents.NewRunErrorEvent("override")
	fakeTrans := &fakeTranslator{events: [][]aguievents.Event{{aguievents.NewRunFinishedEvent("thread", "run")}}}
	callbacks := translator.NewCallbacks().
		RegisterAfterTranslate(func(ctx context.Context, evt aguievents.Event) (aguievents.Event, error) {
			if _, ok := evt.(*aguievents.RunFinishedEvent); ok {
				return replacement, nil
			}
			return nil, nil
		})

	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event, 1)
			ch <- agentevent.New("inv", "assistant")
			close(ch)
			return ch, nil
		}}

	r := &runner{
		runner: underlying,
		translatorFactory: func(ctx context.Context, input *adapter.RunAgentInput, _ ...translator.Option) (translator.Translator, error) {
			return fakeTrans, nil
		},
		userIDResolver:     NewOptions().UserIDResolver,
		stateResolver:      defaultStateResolver,
		translateCallbacks: callbacks,
		runOptionResolver:  defaultRunOptionResolver,
		startSpan:          defaultStartSpan,
	}

	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hello"}},
	}
	ch, err := r.Run(context.Background(), input)
	assert.NoError(t, err)
	out := collectEvents(t, ch)
	require.Len(t, out, 2)
	assert.IsType(t, (*aguievents.RunErrorEvent)(nil), out[1])
}

type fakeTranslator struct {
	events [][]aguievents.Event
	err    error
	seen   []*agentevent.Event
}

func (f *fakeTranslator) Translate(ctx context.Context, evt *agentevent.Event) ([]aguievents.Event, error) {
	f.seen = append(f.seen, evt)
	if f.err != nil {
		return nil, f.err
	}
	if len(f.events) == 0 {
		return nil, nil
	}
	out := f.events[0]
	f.events = f.events[1:]
	return out, nil
}

type flushRecorder struct {
	appendCount int
	flushCount  int
	closeCount  int
}

func (f *flushRecorder) AppendEvent(ctx context.Context, key session.Key, event aguievents.Event) error {
	f.appendCount++
	return nil
}

func (f *flushRecorder) GetEvents(ctx context.Context, key session.Key, opts ...session.Option) (*session.TrackEvents, error) {
	return nil, nil
}

func (f *flushRecorder) Flush(ctx context.Context, key session.Key) error {
	f.flushCount++
	return nil
}

func (f *flushRecorder) Close(ctx context.Context, key session.Key) error {
	f.closeCount++
	return nil
}

type blockingInitialFlushTracker struct {
	mu           sync.Mutex
	events       []aguievents.Event
	flushCount   int
	flushStarted chan struct{}
	flushCallsCh chan int
	releaseFlush chan struct{}
	flushErr     error
	flushErrFn   func(int) error
	flushOnce    sync.Once
}

func newBlockingInitialFlushTracker() *blockingInitialFlushTracker {
	release := make(chan struct{})
	return &blockingInitialFlushTracker{
		flushStarted: make(chan struct{}),
		releaseFlush: release,
	}
}

func (t *blockingInitialFlushTracker) AppendEvent(
	_ context.Context,
	_ session.Key,
	event aguievents.Event,
) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, event)
	return nil
}

func (t *blockingInitialFlushTracker) GetEvents(
	context.Context,
	session.Key,
	...session.Option,
) (*session.TrackEvents, error) {
	return nil, nil
}

func (t *blockingInitialFlushTracker) Flush(ctx context.Context, _ session.Key) error {
	t.mu.Lock()
	t.flushCount++
	flushCount := t.flushCount
	t.mu.Unlock()
	if t.flushCallsCh != nil {
		t.flushCallsCh <- flushCount
	}
	if t.flushStarted != nil {
		t.flushOnce.Do(func() { close(t.flushStarted) })
	}
	if t.releaseFlush != nil {
		select {
		case <-t.releaseFlush:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if t.flushErrFn != nil {
		return t.flushErrFn(flushCount)
	}
	return t.flushErr
}

func waitForFlushCall(t *testing.T, calls <-chan int, want int) {
	t.Helper()
	for {
		select {
		case got := <-calls:
			if got >= want {
				return
			}
		case <-time.After(time.Second):
			require.FailNowf(t, "timeout waiting for track flush", "want call %d", want)
		}
	}
}

func (t *blockingInitialFlushTracker) Close(context.Context, session.Key) error {
	return nil
}

func (t *blockingInitialFlushTracker) eventTypes() []aguievents.EventType {
	t.mu.Lock()
	defer t.mu.Unlock()
	types := make([]aguievents.EventType, 0, len(t.events))
	for _, event := range t.events {
		types = append(types, event.Type())
	}
	return types
}

func (t *blockingInitialFlushTracker) countType(eventType aguievents.EventType) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	count := 0
	for _, event := range t.events {
		if event.Type() == eventType {
			count++
		}
	}
	return count
}

func (t *blockingInitialFlushTracker) countCustomEventName(name string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	count := 0
	for _, event := range t.events {
		custom, ok := event.(*aguievents.CustomEvent)
		if ok && custom.Name == name {
			count++
		}
	}
	return count
}

func (t *blockingInitialFlushTracker) flushCalls() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.flushCount
}

type contextRecorderTracker struct {
	ctxErr      error
	deadline    time.Time
	hasDeadline bool
}

func (c *contextRecorderTracker) AppendEvent(ctx context.Context, _ session.Key, _ aguievents.Event) error {
	c.ctxErr = ctx.Err()
	c.deadline, c.hasDeadline = ctx.Deadline()
	return nil
}

func (c *contextRecorderTracker) GetEvents(context.Context, session.Key,
	...session.Option) (*session.TrackEvents, error) {
	return nil, nil
}

func (c *contextRecorderTracker) Flush(context.Context, session.Key) error {
	return nil
}

func (c *contextRecorderTracker) Close(context.Context, session.Key) error {
	return nil
}

type deadlineWaitingTracker struct{}

func (deadlineWaitingTracker) AppendEvent(ctx context.Context, _ session.Key, _ aguievents.Event) error {
	<-ctx.Done()
	return ctx.Err()
}

func (deadlineWaitingTracker) GetEvents(context.Context, session.Key,
	...session.Option) (*session.TrackEvents, error) {
	return nil, nil
}

func (deadlineWaitingTracker) Flush(context.Context, session.Key) error {
	return nil
}

func (deadlineWaitingTracker) Close(context.Context, session.Key) error {
	return nil
}

type recordingTracker struct {
	mu         sync.Mutex
	events     []aguievents.Event
	keys       []session.Key
	flushCount int
	closeCount int
}

func (r *recordingTracker) AppendEvent(ctx context.Context, key session.Key, event aguievents.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys = append(r.keys, key)
	r.events = append(r.events, event)
	return nil
}

func (r *recordingTracker) GetEvents(ctx context.Context, key session.Key, opts ...session.Option) (*session.TrackEvents, error) {
	return nil, nil
}

func (r *recordingTracker) Flush(ctx context.Context, key session.Key) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushCount++
	return nil
}

func (r *recordingTracker) Close(ctx context.Context, key session.Key) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeCount++
	return nil
}

type capturingAGUIInvocationAgent struct {
	name                string
	message             model.Message
	hasRewriter         bool
	aguiRun             *Run
	hasAGUIRun          bool
	emitAGUICustomEvent bool
	aguiEmitErr         error
}

func (a *capturingAGUIInvocationAgent) Info() agent.Info {
	return agent.Info{Name: a.name}
}

func (a *capturingAGUIInvocationAgent) SubAgents() []agent.Agent {
	return nil
}

func (a *capturingAGUIInvocationAgent) FindSubAgent(name string) agent.Agent {
	return nil
}

func (a *capturingAGUIInvocationAgent) Tools() []tool.Tool {
	return nil
}

func (a *capturingAGUIInvocationAgent) Run(
	ctx context.Context,
	invocation *agent.Invocation,
) (<-chan *agentevent.Event, error) {
	a.message = invocation.Message
	a.hasRewriter = invocation.RunOptions.UserMessageRewriter != nil
	if run, ok := RunFromContext(ctx); ok {
		a.aguiRun = run
		a.hasAGUIRun = true
		if a.emitAGUICustomEvent {
			a.aguiEmitErr = run.Emit(ctx, aguievents.NewCustomEvent("agent.status", aguievents.WithValue("ready")))
		}
	}
	ch := make(chan *agentevent.Event)
	close(ch)
	return ch, nil
}

type runContextObservation struct {
	argument    *Run
	fromContext *Run
	ok          bool
}

type errorTracker struct {
	appendErr  error
	flushErr   error
	flushCalls int
}

func (e *errorTracker) AppendEvent(ctx context.Context,
	_ session.Key, _ aguievents.Event) error {
	return e.appendErr
}

func (e *errorTracker) GetEvents(ctx context.Context,
	_ session.Key, _ ...session.Option) (*session.TrackEvents, error) {
	return nil, nil
}

func (e *errorTracker) Flush(ctx context.Context,
	_ session.Key) error {
	e.flushCalls++
	return e.flushErr
}

func (e *errorTracker) Close(ctx context.Context,
	_ session.Key) error {
	return e.flushErr
}

func forwardedPropsAppNameResolver(_ context.Context, input *adapter.RunAgentInput) (string, error) {
	props, ok := input.ForwardedProps.(map[string]any)
	if !ok || props == nil {
		return "", nil
	}
	appName, _ := props["appName"].(string)
	return appName, nil
}

type spySpan struct {
	trace.Span
	endCalls int
}

func (s *spySpan) End(options ...trace.SpanEndOption) {
	s.endCalls++
	s.Span.End(options...)
}

type blockingSpan struct {
	trace.Span
	endStarted chan struct{}
	releaseEnd chan struct{}
}

func (s *blockingSpan) End(options ...trace.SpanEndOption) {
	select {
	case s.endStarted <- struct{}{}:
	default:
	}
	<-s.releaseEnd
	s.Span.End(options...)
}

type fakeRunner struct {
	run func(ctx context.Context,
		userID, sessionID string,
		message model.Message,
		opts ...agent.RunOption) (<-chan *agentevent.Event, error)
	calls int
}

func (f *fakeRunner) Run(ctx context.Context,
	userID, sessionID string,
	message model.Message,
	opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
	f.calls++
	if f.run != nil {
		return f.run(ctx, userID, sessionID, message, opts...)
	}
	return nil, nil
}

func (f *fakeRunner) Close() error {
	return nil
}

func TestRunTrackingErrorsAreIgnored(t *testing.T) {
	appendErr := errors.New("append failed")
	flushErr := errors.New("flush failed")
	tracker := &errorTracker{appendErr: appendErr, flushErr: flushErr}
	underlying := &fakeRunner{
		run: func(ctx context.Context,
			userID, sessionID string,
			message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			ch := make(chan *agentevent.Event)
			close(ch)
			return ch, nil
		},
	}
	r := &runner{
		runner:                        underlying,
		translatorFactory:             defaultTranslatorFactory,
		userIDResolver:                defaultUserIDResolver,
		stateResolver:                 defaultStateResolver,
		runOptionResolver:             defaultRunOptionResolver,
		tracker:                       tracker,
		startSpan:                     defaultStartSpan,
		flushInterval:                 time.Hour,
		messagesSnapshotFollowEnabled: true,
	}
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{
			{
				Role:    types.RoleUser,
				Content: "hi",
			},
		},
	}

	eventsCh, err := r.Run(context.Background(), input)
	assert.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	assert.Len(t, evts, 1)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	assert.Equal(t, 1, tracker.flushCalls)
}

func TestRunUsesCanonicalToolCallIDFromInstalledPlugin(t *testing.T) {
	modelStub := &toolCallIDRunnerIntegrationModel{
		responses: [][]*model.Response{
			{{
				ID:        "rsp-tool",
				Object:    model.ObjectTypeChatCompletion,
				Done:      true,
				IsPartial: false,
				Choices: []model.Choice{{
					Index: 0,
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{{
							ID:   "call-1",
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      "echo",
								Arguments: []byte(`{"value":"ok"}`),
							},
						}},
					},
				}},
			}},
			{{
				ID:        "rsp-final",
				Object:    model.ObjectTypeChatCompletion,
				Done:      true,
				IsPartial: false,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("done"),
				}},
			}},
		},
	}
	echoTool := function.NewFunctionTool(
		func(_ context.Context, input struct {
			Value string `json:"value"`
		}) (string, error) {
			return input.Value, nil
		},
		function.WithName("echo"),
		function.WithDescription("Echoes the input."),
	)
	ag := llmagent.New(
		"assistant",
		llmagent.WithModel(modelStub),
		llmagent.WithTools([]tool.Tool{echoTool}),
	)
	underlying := baserunner.NewRunner(
		"toolcallid-agui-app",
		ag,
		baserunner.WithPlugins(toolcallidplugin.New()),
	)
	t.Cleanup(func() {
		require.NoError(t, underlying.Close())
	})
	r := New(underlying)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hello"}},
	}
	eventCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	events := collectEvents(t, eventCh)
	var (
		startID  string
		argsID   string
		endID    string
		resultID string
	)
	for _, evt := range events {
		switch v := evt.(type) {
		case *aguievents.ToolCallStartEvent:
			startID = v.ToolCallID
		case *aguievents.ToolCallArgsEvent:
			argsID = v.ToolCallID
		case *aguievents.ToolCallEndEvent:
			endID = v.ToolCallID
		case *aguievents.ToolCallResultEvent:
			resultID = v.ToolCallID
		}
	}
	require.NotEmpty(t, startID)
	require.Equal(t, startID, argsID)
	require.Equal(t, startID, endID)
	require.Equal(t, startID, resultID)
	require.NotEqual(t, "call-1", startID)
	require.Contains(t, startID, "trpc-agent-go-toolcall:")
}

func TestRunEmitsToolResultsAsEachParallelCallCompletes(t *testing.T) {
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseSlow)
		})
	}
	t.Cleanup(release)

	slowTool := function.NewFunctionTool(
		func(ctx context.Context, _ struct{}) (string, error) {
			close(slowStarted)
			select {
			case <-releaseSlow:
				return "slow", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
		function.WithName("slow"),
		function.WithDescription("Waits until released."),
	)
	fastTool := function.NewFunctionTool(
		func(ctx context.Context, _ struct{}) (string, error) {
			select {
			case <-slowStarted:
				return "fast", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
		function.WithName("fast"),
		function.WithDescription("Returns after the slow tool starts."),
	)
	modelStub := &toolCallIDRunnerIntegrationModel{
		responses: [][]*model.Response{
			{{
				ID:     "tool-calls",
				Object: model.ObjectTypeChatCompletion,
				Done:   true,
				Choices: []model.Choice{{
					Index: 0,
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{
								ID:   "call-slow",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      "slow",
									Arguments: []byte(`{}`),
								},
							},
							{
								ID:   "call-fast",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      "fast",
									Arguments: []byte(`{}`),
								},
							},
						},
					},
				}},
			}},
			{{
				ID:     "final",
				Object: model.ObjectTypeChatCompletion,
				Done:   true,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("done"),
				}},
			}},
		},
	}
	ag := llmagent.New(
		"assistant",
		llmagent.WithModel(modelStub),
		llmagent.WithTools([]tool.Tool{slowTool, fastTool}),
		llmagent.WithEnableParallelTools(true),
	)
	underlying := baserunner.NewRunner("per-tool-result-agui-app", ag)
	t.Cleanup(func() {
		require.NoError(t, underlying.Close())
	})
	r := New(
		underlying,
		WithRunOptionResolver(func(
			context.Context,
			*adapter.RunAgentInput,
		) ([]agent.RunOption, error) {
			return []agent.RunOption{
				agent.WithToolResultEventPerCallEnabled(true),
			}, nil
		}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	eventCh, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "run tools"}},
	})
	require.NoError(t, err)

	var events []aguievents.Event
	for {
		select {
		case evt, ok := <-eventCh:
			require.True(t, ok, "event stream closed before the first tool result")
			events = append(events, evt)
			result, ok := evt.(*aguievents.ToolCallResultEvent)
			if !ok {
				continue
			}
			require.Equal(t, "call-fast", result.ToolCallID)
			goto firstResultReceived
		case <-ctx.Done():
			require.FailNow(t, "timeout waiting for the first tool result")
		}
	}

firstResultReceived:
	release()
	events = append(events, collectEvents(t, eventCh)...)

	var resultIDs []string
	for _, evt := range events {
		if result, ok := evt.(*aguievents.ToolCallResultEvent); ok {
			resultIDs = append(resultIDs, result.ToolCallID)
		}
	}
	require.Equal(t, []string{"call-fast", "call-slow"}, resultIDs)
	require.NoError(t, aguievents.ValidateSequence(events))
}

func TestRunGraphToolMetadataUsesCanonicalToolCallID(t *testing.T) {
	const canonicalToolCallID = "trpc-agent-go-toolcall:inv-1:rsp-1:call-1:c0:t0"
	rawToolMeta, err := json.Marshal(graph.ToolExecutionMetadata{
		ResponseID: "assistant-1",
		ToolName:   "echo",
		ToolID:     canonicalToolCallID,
		Phase:      graph.ToolExecutionPhaseStart,
		Input:      `{"value":"ok"}`,
	})
	require.NoError(t, err)
	agentEvents := make(chan *agentevent.Event, 2)
	agentEvents <- &agentevent.Event{
		ID: "tool-start",
		StateDelta: map[string][]byte{
			graph.MetadataKeyTool: rawToolMeta,
		},
	}
	agentEvents <- &agentevent.Event{
		ID: "tool-result",
		Response: &model.Response{
			Object: model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Message: model.Message{
					Role:     model.RoleTool,
					Content:  "ok",
					ToolID:   canonicalToolCallID,
					ToolName: "echo",
				},
			}},
		},
	}
	close(agentEvents)
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message,
			_ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	r := New(underlying)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hello"}},
	}
	eventCh, err := r.Run(context.Background(), input)
	require.NoError(t, err)
	events := collectEvents(t, eventCh)
	var (
		startID  string
		argsID   string
		endID    string
		resultID string
	)
	for _, evt := range events {
		switch v := evt.(type) {
		case *aguievents.ToolCallStartEvent:
			startID = v.ToolCallID
		case *aguievents.ToolCallArgsEvent:
			argsID = v.ToolCallID
		case *aguievents.ToolCallEndEvent:
			endID = v.ToolCallID
		case *aguievents.ToolCallResultEvent:
			resultID = v.ToolCallID
		}
	}
	require.Equal(t, canonicalToolCallID, startID)
	require.Equal(t, canonicalToolCallID, argsID)
	require.Equal(t, canonicalToolCallID, endID)
	require.Equal(t, canonicalToolCallID, resultID)
}

func TestRunStreamingToolResultActivityEnabledTracksOnlyFinalToolResult(t *testing.T) {
	sessionService := inmemory.NewSessionService()
	agentEvents := make(chan *agentevent.Event, 5)
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			ID:     "msg-tool-call",
			Object: model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID:   "call-1",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "streamer",
							Arguments: []byte(`{"count":2}`),
						},
					}},
				},
			}},
		},
	}
	agentEvents <- &agentevent.Event{
		ID: "tool-partial-1",
		Response: &model.Response{
			Object:    model.ObjectTypeToolResponse,
			IsPartial: true,
			Choices: []model.Choice{{
				Delta: model.Message{Role: model.RoleTool, ToolID: "call-1", Content: "Hello"},
			}},
		},
	}
	agentEvents <- &agentevent.Event{
		ID: "tool-partial-2",
		Response: &model.Response{
			Object:    model.ObjectTypeToolResponse,
			IsPartial: true,
			Choices: []model.Choice{{
				Delta: model.Message{Role: model.RoleTool, ToolID: "call-1", Content: " World"},
			}},
		},
	}
	agentEvents <- &agentevent.Event{
		ID: "tool-final",
		Response: &model.Response{
			Object: model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Message: model.Message{Role: model.RoleTool, ToolID: "call-1", Content: `{"final":"done"}`},
			}},
		},
	}
	agentEvents <- &agentevent.Event{
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	close(agentEvents)
	underlying := &fakeRunner{
		run: func(ctx context.Context, userID, sessionID string, message model.Message, _ ...agent.RunOption) (<-chan *agentevent.Event, error) {
			return agentEvents, nil
		},
	}
	rr, ok := New(
		underlying,
		WithAppName("demo"),
		WithSessionService(sessionService),
		WithStreamingToolResultActivityEnabled(true),
	).(*runner)
	require.True(t, ok)
	input := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	eventsCh, err := rr.Run(context.Background(), input)
	require.NoError(t, err)
	evts := collectEvents(t, eventsCh)
	require.Len(t, evts, 8)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evts[0])
	assert.IsType(t, (*aguievents.ToolCallStartEvent)(nil), evts[1])
	assert.IsType(t, (*aguievents.ToolCallArgsEvent)(nil), evts[2])
	assert.IsType(t, (*aguievents.ToolCallEndEvent)(nil), evts[3])
	assert.IsType(t, (*aguievents.ActivitySnapshotEvent)(nil), evts[4])
	assert.IsType(t, (*aguievents.ActivityDeltaEvent)(nil), evts[5])
	assert.IsType(t, (*aguievents.ToolCallResultEvent)(nil), evts[6])
	assert.IsType(t, (*aguievents.RunFinishedEvent)(nil), evts[7])
	result, ok := evts[6].(*aguievents.ToolCallResultEvent)
	require.True(t, ok)
	assert.Equal(t, "call-1", result.ToolCallID)
	assert.Equal(t, `{"final":"done"}`, result.Content)
	trackEvents, err := rr.tracker.GetEvents(context.Background(), session.Key{
		AppName:   "demo",
		UserID:    "user",
		SessionID: "thread",
	})
	require.NoError(t, err)
	require.NotNil(t, trackEvents)
	for _, trackEvent := range trackEvents.Events {
		evt, decodeErr := aguievents.EventFromJSON(trackEvent.Payload)
		require.NoError(t, decodeErr)
		assert.False(t, aguitool.IsStreamingToolResultActivityEvent(evt))
	}
	snapshotStream, err := rr.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "snapshot",
	})
	require.NoError(t, err)
	snapshotEvents := collectEvents(t, snapshotStream)
	require.Len(t, snapshotEvents, 3)
	snapshot, ok := snapshotEvents[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 3)
	assert.Equal(t, types.RoleUser, snapshot.Messages[0].Role)
	assert.Equal(t, types.RoleAssistant, snapshot.Messages[1].Role)
	assert.Equal(t, types.RoleTool, snapshot.Messages[2].Role)
	assert.Equal(t, "call-1", snapshot.Messages[2].ToolCallID)
	for _, msg := range snapshot.Messages {
		assert.NotEqual(t, types.RoleActivity, msg.Role)
	}
}

func TestRunStreamingToolResultActivityEnabledUsesMergedFinalToolResult(t *testing.T) {
	outcome := runStreamingToolResultIntegrationScenario(t, []any{"Hello", " World"})
	assertStreamingToolResultActivityOutcome(t, outcome, "Hello", "Hello World", `"Hello World"`)
}

func TestRunStreamingToolResultActivityEnabledUsesExplicitFinalResultChunk(t *testing.T) {
	outcome := runStreamingToolResultIntegrationScenario(t, []any{
		"line-1",
		" line-2",
		tool.FinalResultChunk{Result: map[string]any{"final": "done"}},
	})
	assertStreamingToolResultActivityOutcome(t, outcome, "line-1", "line-1 line-2", `{"final":"done"}`)
}

func TestRunConcurrentAgentToolStreamsEndToEnd(t *testing.T) {
	a1Gate := make(chan struct{})
	b1Gate := make(chan struct{})
	a2Gate := make(chan struct{})
	b2Gate := make(chan struct{})
	aEndGate := make(chan struct{})
	bEndGate := make(chan struct{})
	childA := llmagent.New("child_a", llmagent.WithModel(&gatedAGUIStreamModel{
		name:      "child-a-model",
		messageID: "child-a-msg",
		steps: []gatedAGUIStreamStep{
			{gate: a1Gate, content: "a1"},
			{gate: a2Gate, content: "a2"},
			{gate: aEndGate, finish: true},
		},
	}))
	childB := llmagent.New("child_b", llmagent.WithModel(&gatedAGUIStreamModel{
		name:      "child-b-model",
		messageID: "child-b-msg",
		steps: []gatedAGUIStreamStep{
			{gate: b1Gate, content: "b1"},
			{gate: b2Gate, content: "b2"},
			{gate: bEndGate, finish: true},
		},
	}))
	parentModel := &toolCallIDRunnerIntegrationModel{
		responses: [][]*model.Response{
			{concurrentAgentToolParentToolCallResponse()},
			{{
				ID:     "parent-final",
				Object: model.ObjectTypeChatCompletion,
				Done:   true,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("parent done"),
				}},
			}},
		},
	}
	parent := llmagent.New(
		"parent",
		llmagent.WithModel(parentModel),
		llmagent.WithTools([]tool.Tool{
			agenttool.NewTool(childA, agenttool.WithStreamInner(true)),
			agenttool.NewTool(childB, agenttool.WithStreamInner(true)),
		}),
		llmagent.WithEnableParallelTools(true),
	)
	sessionService := inmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, sessionService.Close()) })
	underlying := baserunner.NewRunner(
		"concurrent-agenttool-agui-app",
		parent,
		baserunner.WithSessionService(sessionService),
	)
	t.Cleanup(func() { require.NoError(t, underlying.Close()) })
	rr, ok := New(
		underlying,
		WithAppName("demo"),
		WithSessionService(sessionService),
		WithConcurrentMessageStreamsEnabled(true),
	).(*runner)
	require.True(t, ok)
	eventsCh, err := rr.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "delegate"}},
	})
	require.NoError(t, err)
	events := collectConcurrentAgentToolEvents(t, eventsCh, concurrentAgentToolGates{
		a1: a1Gate, b1: b1Gate,
		a2: a2Gate, b2: b2Gate,
		aEnd: aEndGate, bEnd: bEndGate,
	})
	require.NoError(t, aguievents.ValidateSequence(events))
	assert.Equal(t, []string{
		"start:child-a-msg",
		"content:child-a-msg:a1",
		"start:child-b-msg",
		"content:child-b-msg:b1",
		"content:child-a-msg:a2",
		"content:child-b-msg:b2",
		"end:child-a-msg",
		"end:child-b-msg",
	}, childTextLifecycle(events))
	snapshotMessages := loadSnapshotMessages(t, rr)
	assert.True(t, containsSnapshotMessageContent(snapshotMessages, types.RoleAssistant, "a1a2"))
	assert.True(t, containsSnapshotMessageContent(snapshotMessages, types.RoleAssistant, "b1b2"))
}

func concurrentAgentToolParentToolCallResponse() *model.Response {
	return &model.Response{
		ID:     "parent-tool-calls",
		Object: model.ObjectTypeChatCompletion,
		Done:   true,
		Choices: []model.Choice{{
			Index: 0,
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						ID:   "call-child-a",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "child_a",
							Arguments: []byte(`{"request":"ask child a"}`),
						},
					},
					{
						ID:   "call-child-b",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "child_b",
							Arguments: []byte(`{"request":"ask child b"}`),
						},
					},
				},
			},
		}},
	}
}

type concurrentAgentToolGates struct {
	a1   chan struct{}
	b1   chan struct{}
	a2   chan struct{}
	b2   chan struct{}
	aEnd chan struct{}
	bEnd chan struct{}
}

func collectConcurrentAgentToolEvents(
	t *testing.T,
	ch <-chan aguievents.Event,
	gates concurrentAgentToolGates,
) []aguievents.Event {
	t.Helper()
	close(gates.a1)
	releasedB1 := false
	releasedA2 := false
	releasedB2 := false
	releasedAEnd := false
	releasedBEnd := false
	var out []aguievents.Event
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, evt)
			releaseConcurrentAgentToolGate(
				evt,
				gates,
				&releasedB1,
				&releasedA2,
				&releasedB2,
				&releasedAEnd,
				&releasedBEnd,
			)
		case <-time.After(time.Second):
			assert.FailNow(t, "timeout collecting concurrent agent tool events")
			return out
		}
	}
}

func releaseConcurrentAgentToolGate(
	evt aguievents.Event,
	gates concurrentAgentToolGates,
	releasedB1 *bool,
	releasedA2 *bool,
	releasedB2 *bool,
	releasedAEnd *bool,
	releasedBEnd *bool,
) {
	content, ok := evt.(*aguievents.TextMessageContentEvent)
	if ok {
		if content.MessageID == "child-a-msg" && content.Delta == "a1" && !*releasedB1 {
			close(gates.b1)
			*releasedB1 = true
		}
		if content.MessageID == "child-b-msg" && content.Delta == "b1" && !*releasedA2 {
			close(gates.a2)
			*releasedA2 = true
		}
		if content.MessageID == "child-a-msg" && content.Delta == "a2" && !*releasedB2 {
			close(gates.b2)
			*releasedB2 = true
		}
		if content.MessageID == "child-b-msg" && content.Delta == "b2" && !*releasedAEnd {
			close(gates.aEnd)
			*releasedAEnd = true
		}
		return
	}
	end, ok := evt.(*aguievents.TextMessageEndEvent)
	if ok && end.MessageID == "child-a-msg" && !*releasedBEnd {
		close(gates.bEnd)
		*releasedBEnd = true
	}
}

type gatedAGUIStreamModel struct {
	name      string
	messageID string
	steps     []gatedAGUIStreamStep
}

type gatedAGUIStreamStep struct {
	gate    <-chan struct{}
	content string
	finish  bool
}

func (m *gatedAGUIStreamModel) Info() model.Info {
	return model.Info{Name: m.name}
}

func (m *gatedAGUIStreamModel) GenerateContent(
	ctx context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	steps := append([]gatedAGUIStreamStep(nil), m.steps...)
	ch := make(chan *model.Response)
	go func() {
		defer close(ch)
		for _, step := range steps {
			if step.gate != nil {
				select {
				case <-ctx.Done():
					return
				case <-step.gate:
				}
			}
			select {
			case <-ctx.Done():
				return
			case ch <- gatedAGUIStreamResponse(m.messageID, step):
			}
		}
		select {
		case <-ctx.Done():
			return
		case ch <- &model.Response{
			ID:     m.messageID,
			Object: model.ObjectTypeChatCompletion,
			Done:   true,
			Choices: []model.Choice{{
				Index:   0,
				Message: model.Message{Role: model.RoleAssistant},
			}},
		}:
		}
	}()
	return ch, nil
}

func gatedAGUIStreamResponse(messageID string, step gatedAGUIStreamStep) *model.Response {
	choice := model.Choice{
		Index: 0,
		Delta: model.Message{Role: model.RoleAssistant, Content: step.content},
	}
	if step.finish {
		reason := "stop"
		choice.Delta = model.Message{Role: model.RoleAssistant}
		choice.FinishReason = &reason
	}
	return &model.Response{
		ID:        messageID,
		Object:    model.ObjectTypeChatCompletionChunk,
		IsPartial: true,
		Choices:   []model.Choice{choice},
	}
}

func childTextLifecycle(events []aguievents.Event) []string {
	var lifecycle []string
	for _, evt := range events {
		switch e := evt.(type) {
		case *aguievents.TextMessageStartEvent:
			if isChildAGUIMessageID(e.MessageID) {
				lifecycle = append(lifecycle, "start:"+e.MessageID)
			}
		case *aguievents.TextMessageContentEvent:
			if isChildAGUIMessageID(e.MessageID) {
				lifecycle = append(lifecycle, "content:"+e.MessageID+":"+e.Delta)
			}
		case *aguievents.TextMessageEndEvent:
			if isChildAGUIMessageID(e.MessageID) {
				lifecycle = append(lifecycle, "end:"+e.MessageID)
			}
		}
	}
	return lifecycle
}

func isChildAGUIMessageID(messageID string) bool {
	return messageID == "child-a-msg" || messageID == "child-b-msg"
}

func containsSnapshotMessageContent(
	messages []types.Message,
	role types.Role,
	content string,
) bool {
	for _, msg := range messages {
		got, ok := msg.ContentString()
		if ok && msg.Role == role && got == content {
			return true
		}
	}
	return false
}

type toolCallIDRunnerIntegrationModel struct {
	mu        sync.Mutex
	responses [][]*model.Response
	callIndex int
}

func (m *toolCallIDRunnerIntegrationModel) Info() model.Info {
	return model.Info{Name: "toolcallid-agui-model"}
}

func (m *toolCallIDRunnerIntegrationModel) GenerateContent(
	_ context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	m.mu.Lock()
	callIndex := m.callIndex
	m.callIndex++
	var responses []*model.Response
	if callIndex < len(m.responses) {
		responses = m.responses[callIndex]
	}
	m.mu.Unlock()
	ch := make(chan *model.Response, len(responses))
	for _, rsp := range responses {
		ch <- cloneToolCallIDRunnerIntegrationResponse(rsp)
	}
	close(ch)
	return ch, nil
}

func cloneToolCallIDRunnerIntegrationResponse(rsp *model.Response) *model.Response {
	if rsp == nil {
		return nil
	}
	cloned := rsp.Clone()
	choices := make([]model.Choice, len(rsp.Choices))
	for i, choice := range rsp.Choices {
		choices[i] = choice
		choices[i].Message = cloneToolCallIDRunnerIntegrationMessage(choice.Message)
		choices[i].Delta = cloneToolCallIDRunnerIntegrationMessage(choice.Delta)
	}
	cloned.Choices = choices
	return cloned
}

func cloneToolCallIDRunnerIntegrationMessage(message model.Message) model.Message {
	cloned := message
	if len(message.ToolCalls) > 0 {
		cloned.ToolCalls = append([]model.ToolCall(nil), message.ToolCalls...)
	}
	if len(message.ContentParts) > 0 {
		cloned.ContentParts = append([]model.ContentPart(nil), message.ContentParts...)
	}
	return cloned
}

type streamingToolResultIntegrationOutcome struct {
	runner     *runner
	events     []aguievents.Event
	toolCallID string
}

func runStreamingToolResultIntegrationScenario(
	t *testing.T,
	chunks []any,
) streamingToolResultIntegrationOutcome {
	t.Helper()
	modelStub := &toolCallIDRunnerIntegrationModel{
		responses: [][]*model.Response{
			{{
				ID:        "rsp-tool",
				Object:    model.ObjectTypeChatCompletion,
				Done:      true,
				IsPartial: false,
				Choices: []model.Choice{{
					Index: 0,
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{{
							ID:   "call-1",
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      "streamer",
								Arguments: []byte(`{}`),
							},
						}},
					},
				}},
			}},
			{{
				ID:        "rsp-final",
				Object:    model.ObjectTypeChatCompletion,
				Done:      true,
				IsPartial: false,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("done"),
				}},
			}},
		},
	}
	streamTool := function.NewStreamableFunctionTool[struct{}, string](
		func(_ context.Context, _ struct{}) (*tool.StreamReader, error) {
			stream := tool.NewStream(len(chunks))
			go func() {
				defer stream.Writer.Close()
				for _, chunk := range chunks {
					if stream.Writer.Send(tool.StreamChunk{Content: chunk}, nil) {
						return
					}
				}
			}()
			return stream.Reader, nil
		},
		function.WithName("streamer"),
		function.WithDescription("Streams tool output."),
	)
	ag := llmagent.New(
		"assistant",
		llmagent.WithModel(modelStub),
		llmagent.WithTools([]tool.Tool{streamTool}),
	)
	underlying := baserunner.NewRunner("streaming-tool-result-agui-app", ag)
	t.Cleanup(func() {
		require.NoError(t, underlying.Close())
	})
	rr, ok := New(
		underlying,
		WithAppName("demo"),
		WithSessionService(inmemory.NewSessionService()),
		WithStreamingToolResultActivityEnabled(true),
	).(*runner)
	require.True(t, ok)
	eventsCh, err := rr.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hello"}},
	})
	require.NoError(t, err)
	events := collectEvents(t, eventsCh)
	var toolCallID string
	for _, evt := range events {
		start, ok := evt.(*aguievents.ToolCallStartEvent)
		if ok {
			toolCallID = start.ToolCallID
			break
		}
	}
	require.NotEmpty(t, toolCallID)
	return streamingToolResultIntegrationOutcome{
		runner:     rr,
		events:     events,
		toolCallID: toolCallID,
	}
}

func assertStreamingToolResultActivityOutcome(
	t *testing.T,
	outcome streamingToolResultIntegrationOutcome,
	wantSnapshotContent string,
	wantMergedActivityContent string,
	wantFinalToolResultContent string,
) {
	t.Helper()
	var (
		toolCallStartIndex int = -1
		toolCallArgsIndex  int = -1
		toolCallEndIndex   int = -1
		snapshotIndex      int = -1
		deltaIndex         int = -1
		resultIndex        int = -1
		snapshotEvent      *aguievents.ActivitySnapshotEvent
		deltaEvent         *aguievents.ActivityDeltaEvent
		resultEvents       []*aguievents.ToolCallResultEvent
	)
	for i, evt := range outcome.events {
		switch e := evt.(type) {
		case *aguievents.ToolCallStartEvent:
			toolCallStartIndex = i
			assert.Equal(t, outcome.toolCallID, e.ToolCallID)
		case *aguievents.ToolCallArgsEvent:
			toolCallArgsIndex = i
			assert.Equal(t, outcome.toolCallID, e.ToolCallID)
		case *aguievents.ToolCallEndEvent:
			toolCallEndIndex = i
			assert.Equal(t, outcome.toolCallID, e.ToolCallID)
		case *aguievents.ActivitySnapshotEvent:
			snapshotIndex = i
			snapshotEvent = e
		case *aguievents.ActivityDeltaEvent:
			deltaIndex = i
			deltaEvent = e
		case *aguievents.ToolCallResultEvent:
			resultIndex = i
			resultEvents = append(resultEvents, e)
		}
	}
	require.Len(t, resultEvents, 1)
	require.NotNil(t, snapshotEvent)
	require.NotNil(t, deltaEvent)
	assert.Greater(t, toolCallStartIndex, -1)
	assert.Greater(t, toolCallArgsIndex, toolCallStartIndex)
	assert.Greater(t, toolCallEndIndex, toolCallArgsIndex)
	assert.Greater(t, snapshotIndex, toolCallEndIndex)
	assert.Greater(t, deltaIndex, snapshotIndex)
	assert.Greater(t, resultIndex, deltaIndex)
	assert.Equal(t, aguitool.StreamingToolResultActivityMessageID(outcome.toolCallID), snapshotEvent.MessageID)
	assert.Equal(t, aguitool.StreamingToolResultActivityMessageID(outcome.toolCallID), deltaEvent.MessageID)
	assert.Equal(t, aguitool.StreamingToolResultActivityType, snapshotEvent.ActivityType)
	assert.Equal(t, aguitool.StreamingToolResultActivityType, deltaEvent.ActivityType)
	snapshotContent, ok := snapshotEvent.Content.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, outcome.toolCallID, snapshotContent["toolCallId"])
	assert.Equal(t, wantSnapshotContent, snapshotContent["content"])
	require.Len(t, deltaEvent.Patch, 1)
	assert.Equal(t, "add", deltaEvent.Patch[0].Op)
	assert.Equal(t, "/content", deltaEvent.Patch[0].Path)
	assert.Equal(t, wantMergedActivityContent, deltaEvent.Patch[0].Value)
	assert.Equal(t, outcome.toolCallID, resultEvents[0].ToolCallID)
	assert.Equal(t, wantFinalToolResultContent, resultEvents[0].Content)
	require.NotNil(t, outcome.runner.tracker)
	trackEvents, err := outcome.runner.tracker.GetEvents(context.Background(), session.Key{
		AppName:   "demo",
		UserID:    "user",
		SessionID: "thread",
	})
	require.NoError(t, err)
	require.NotNil(t, trackEvents)
	toolResultCount := 0
	for _, trackEvent := range trackEvents.Events {
		evt, decodeErr := aguievents.EventFromJSON(trackEvent.Payload)
		require.NoError(t, decodeErr)
		assert.False(t, aguitool.IsStreamingToolResultActivityEvent(evt))
		resultEvent, ok := evt.(*aguievents.ToolCallResultEvent)
		if !ok || resultEvent.ToolCallID != outcome.toolCallID {
			continue
		}
		toolResultCount++
		assert.Equal(t, wantFinalToolResultContent, resultEvent.Content)
	}
	assert.Equal(t, 1, toolResultCount)
	snapshotMessages := loadSnapshotMessages(t, outcome.runner)
	toolMessageCount := 0
	for _, msg := range snapshotMessages {
		assert.NotEqual(t, types.RoleActivity, msg.Role)
		if msg.Role != types.RoleTool || msg.ToolCallID != outcome.toolCallID {
			continue
		}
		toolMessageCount++
		assert.Equal(t, wantFinalToolResultContent, toolSnapshotContentString(t, msg))
	}
	assert.Equal(t, 1, toolMessageCount)
}

func loadSnapshotMessages(t *testing.T, rr *runner) []types.Message {
	t.Helper()
	snapshotStream, err := rr.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "snapshot",
	})
	require.NoError(t, err)
	snapshotEvents := collectEvents(t, snapshotStream)
	require.Len(t, snapshotEvents, 3)
	snapshot, ok := snapshotEvents[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	return snapshot.Messages
}

func toolSnapshotContentString(t *testing.T, msg types.Message) string {
	t.Helper()
	switch content := msg.Content.(type) {
	case string:
		return content
	case *string:
		require.NotNil(t, content)
		return *content
	default:
		require.FailNowf(t, "unexpected tool snapshot content type", "%T", msg.Content)
		return ""
	}
}

func collectEvents(t *testing.T, ch <-chan aguievents.Event) []aguievents.Event {
	t.Helper()
	var out []aguievents.Event
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, evt)
		case <-time.After(time.Second):
			assert.FailNow(t, "timeout collecting events")
			return out
		}
	}
}

func waitForChannelClose(t *testing.T, ch <-chan aguievents.Event) {
	t.Helper()
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-time.After(time.Second):
			require.FailNow(t, "timeout waiting for channel close")
		}
	}
}

func waitForNextEvent(t *testing.T, ch <-chan aguievents.Event) aguievents.Event {
	t.Helper()
	select {
	case evt, ok := <-ch:
		require.True(t, ok, "channel closed before next event")
		return evt
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for next event")
		return nil
	}
}

func assertNoAGUIEvent(t *testing.T, ch <-chan aguievents.Event, wait time.Duration) {
	t.Helper()
	select {
	case evt, ok := <-ch:
		require.True(t, ok, "channel closed before next event")
		require.FailNowf(t, "unexpected event", "%T", evt)
	case <-time.After(wait):
	}
}

func assertNoHookEvent(t *testing.T, ch <-chan hookEvent) {
	t.Helper()
	select {
	case req := <-ch:
		require.FailNowf(t, "unexpected hook event", "%T", req.event)
	default:
	}
}

func waitForHookStart(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for hook start")
	}
}

func waitForRunContextObservation(t *testing.T, ch <-chan runContextObservation) runContextObservation {
	t.Helper()
	select {
	case observation := <-ch:
		return observation
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for run context observation")
		return runContextObservation{}
	}
}

func hasRunFinishedEvent(events []aguievents.Event) bool {
	for _, evt := range events {
		if _, ok := evt.(*aguievents.RunFinishedEvent); ok {
			return true
		}
	}
	return false
}

func hasRunErrorEvent(events []aguievents.Event) bool {
	for _, evt := range events {
		if _, ok := evt.(*aguievents.RunErrorEvent); ok {
			return true
		}
	}
	return false
}

func hasCustomEventNamed(events []aguievents.Event, name string) bool {
	for _, evt := range events {
		custom, ok := evt.(*aguievents.CustomEvent)
		if ok && custom.Name == name {
			return true
		}
	}
	return false
}

func TestTranslateCallbackError(t *testing.T) {
	t.Run("before translate callback error", func(t *testing.T) {
		callbacks := translator.NewCallbacks().
			RegisterBeforeTranslate(func(ctx context.Context, evt *agentevent.Event) (*agentevent.Event, error) {
				return nil, errors.New("fail")
			})
		r := &runner{
			runner: &fakeRunner{
				run: func(ctx context.Context, userID, sessionID string, message model.Message,
					opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
					ch := make(chan *agentevent.Event, 1)
					ch <- agentevent.New("inv", "assistant")
					close(ch)
					return ch, nil
				},
			},
			translateCallbacks: callbacks,
			translatorFactory:  defaultTranslatorFactory,
			userIDResolver:     defaultUserIDResolver,
			stateResolver:      defaultStateResolver,
			runOptionResolver:  defaultRunOptionResolver,
			startSpan:          defaultStartSpan,
		}
		input := &adapter.RunAgentInput{
			ThreadID: "thread",
			RunID:    "run",
			Messages: []types.Message{{Role: types.RoleUser, Content: "hello"}},
		}
		ch, err := r.Run(context.Background(), input)
		assert.NoError(t, err)
		evts := collectEvents(t, ch)
		assert.Len(t, evts, 2)
		_, ok := evts[1].(*aguievents.RunErrorEvent)
		assert.True(t, ok)
	})
	t.Run("after translate callback error", func(t *testing.T) {
		callbacks := translator.NewCallbacks().
			RegisterAfterTranslate(func(ctx context.Context, evt aguievents.Event) (aguievents.Event, error) {
				return nil, errors.New("fail")
			})
		underlying := &fakeRunner{
			run: func(ctx context.Context, userID, sessionID string, message model.Message,
				opts ...agent.RunOption) (<-chan *agentevent.Event, error) {
				ch := make(chan *agentevent.Event, 1)
				ch <- agentevent.New("inv", "assistant")
				close(ch)
				return ch, nil
			},
		}
		r := &runner{
			runner:             underlying,
			translateCallbacks: callbacks,
			translatorFactory:  defaultTranslatorFactory,
			userIDResolver:     defaultUserIDResolver,
			stateResolver:      defaultStateResolver,
			runOptionResolver:  defaultRunOptionResolver,
			startSpan:          defaultStartSpan,
		}
		input := &adapter.RunAgentInput{
			ThreadID: "thread",
			RunID:    "run",
			Messages: []types.Message{{Role: types.RoleUser, Content: "hello"}},
		}
		ch, err := r.Run(context.Background(), input)
		assert.NoError(t, err)
		evts := collectEvents(t, ch)
		assert.Len(t, evts, 1)
		_, ok := evts[0].(*aguievents.RunErrorEvent)
		assert.True(t, ok)
		assert.Equal(t, 0, underlying.calls)
	})
}

func TestEmitEventStopsWhenContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &runner{}
	events := make(chan aguievents.Event)
	input := &runInput{threadID: "thread", runID: "run"}
	ok := r.emitEvent(ctx, events, aguievents.NewRunStartedEvent("thread", "run"), input)
	assert.False(t, ok)
}

func TestEmitEventStopsWhenAfterTranslateFailsAndContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &runner{
		translateCallbacks: translator.NewCallbacks().RegisterAfterTranslate(
			func(context.Context, aguievents.Event) (aguievents.Event, error) {
				return nil, errors.New("after translate fail")
			},
		),
	}
	events := make(chan aguievents.Event)
	input := &runInput{threadID: "thread", runID: "run"}
	ok := r.emitEvent(ctx, events, aguievents.NewRunStartedEvent("thread", "run"), input)
	assert.False(t, ok)
}

func TestEmitEventLogsAtTraceLevel(t *testing.T) {
	originalTracefContext := log.TracefContext
	originalDebugfContext := log.DebugfContext
	traceCalls := 0
	debugCalls := 0
	log.TracefContext = func(_ context.Context, format string, args ...any) {
		traceCalls++
		assert.Equal(t, "agui emit event: emitted event: %v, threadID: %s, runID: %s", format)
		require.Len(t, args, 3)
		assert.Equal(t, "thread", args[1])
		assert.Equal(t, "run", args[2])
	}
	log.DebugfContext = func(_ context.Context, _ string, _ ...any) {
		debugCalls++
	}
	t.Cleanup(func() {
		log.TracefContext = originalTracefContext
		log.DebugfContext = originalDebugfContext
	})
	r := &runner{}
	events := make(chan aguievents.Event, 1)
	input := &runInput{threadID: "thread", runID: "run"}
	ok := r.emitEvent(context.Background(), events, aguievents.NewRunStartedEvent("thread", "run"), input)
	assert.True(t, ok)
	assert.Equal(t, 1, traceCalls)
	assert.Zero(t, debugCalls)
}

func TestHandleAgentEventStopsWhenEmitCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &runner{}
	events := make(chan aguievents.Event)
	input := &runInput{
		threadID:   "thread",
		runID:      "run",
		translator: &fakeTranslator{events: [][]aguievents.Event{{aguievents.NewRunFinishedEvent("thread", "run")}}},
	}
	ok := r.handleAgentEvent(ctx, events, input, agentevent.New("inv", "assistant"))
	assert.False(t, ok)
}

type reasoningFragment struct {
	messageID string
	text      string
}

func TestInterleavedReasoningOnlyChangesHistory(t *testing.T) {
	original := []reasoningFragment{
		{"reasoning-a", "a1"}, {"reasoning-b", "b1"}, {"reasoning-a", "a2"},
		{"reasoning-b", "b2"}, {"reasoning-a", "a3"}, {"reasoning-a", "a4"},
	}
	t.Run("group by message", func(t *testing.T) {
		live, history := runInterleavedReasoning(t, false)
		require.Equal(t, original, live)
		// The start of b closes the first group. The last b delta precedes the last a delta.
		require.Equal(t, []reasoningFragment{
			{"reasoning-a", "a1"}, {"reasoning-b", "b1b2"}, {"reasoning-a", "a2a3a4"},
		}, history)
	})
	t.Run("preserve each source event", func(t *testing.T) {
		live, history := runInterleavedReasoning(t, true)
		require.Equal(t, original, live)
		// Even adjacent deltas for a have distinct source event IDs.
		require.Equal(t, original, history)
	})
}

func runInterleavedReasoning(t *testing.T, withSource bool) (live, history []reasoningFragment) {
	t.Helper()
	ctx := context.Background()
	svc := inmemory.NewSessionService()
	defer svc.Close()
	chunks := []struct{ id, text string }{
		{"a", "a1"}, {"b", "b1"}, {"a", "a2"}, {"b", "b2"}, {"a", "a3"}, {"a", "a4"},
	}
	ch := make(chan *agentevent.Event, len(chunks)+1)
	for _, chunk := range chunks {
		ch <- &agentevent.Event{
			ID: "event-" + chunk.text, Author: "assistant",
			Response: &model.Response{
				ID: chunk.id, Object: model.ObjectTypeChatCompletionChunk,
				Choices: []model.Choice{{Delta: model.Message{Role: model.RoleAssistant, ReasoningContent: chunk.text}}},
			},
		}
	}
	ch <- &agentevent.Event{Response: &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true}}
	close(ch)
	base := &fakeRunner{run: func(context.Context, string, string, model.Message, ...agent.RunOption) (<-chan *agentevent.Event, error) {
		return ch, nil
	}}
	r := New(base, WithAppName("app"), WithSessionService(svc), WithReasoningContentEnabled(true),
		WithEventSourceMetadataEnabled(withSource),
		WithFlushInterval(0), WithAggregationOption(aggregator.WithInterleavedReasoning(true)))
	stream, err := r.Run(ctx, &adapter.RunAgentInput{ThreadID: "thread", RunID: "run",
		Messages: []types.Message{{ID: "user-1", Role: types.RoleUser, Content: "hi"}}})
	require.NoError(t, err)
	for _, evt := range collectEvents(t, stream) {
		if delta, ok := evt.(*aguievents.ReasoningMessageContentEvent); ok {
			live = append(live, reasoningFragment{delta.MessageID, delta.Delta})
		}
	}
	sess, err := svc.GetSession(ctx, session.Key{AppName: "app", UserID: "user", SessionID: "thread"})
	require.NoError(t, err)
	require.NotNil(t, sess)
	stored, err := sess.GetTrackEvents(aguitrack.TrackAGUI)
	require.NoError(t, err)
	for _, e := range stored.Events {
		evt, err := aguievents.EventFromJSON(e.Payload)
		require.NoError(t, err)
		if delta, ok := evt.(*aguievents.ReasoningMessageContentEvent); ok {
			history = append(history, reasoningFragment{delta.MessageID, delta.Delta})
			if withSource {
				metadata, ok := source.FromRawEvent(delta.RawEvent)
				require.True(t, ok)
				assert.Equal(t, "event-"+delta.Delta, metadata.EventID)
				assert.Equal(t, "assistant", metadata.Author)
			}
		}
	}
	return live, history
}
