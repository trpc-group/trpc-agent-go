//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestRunStreamsPromptUpdatesAndEmitsSingleFinalEvent(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_stream",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "prompt-stream",
	})
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	var got []*event.Event
	for evt := range events {
		got = append(got, evt)
	}

	var assistantText string
	var reasoning string
	var finals []*event.Event
	var toolEvents int
	var planEvents int
	var stateDeltas int
	for _, evt := range got {
		require.NotEqual(t, model.ObjectTypeRunnerCompletion, evt.Response.Object)
		if len(evt.StateDelta) > 0 {
			stateDeltas++
		}
		if evt.Response.IsPartial && len(evt.Response.Choices) > 0 {
			assistantText += evt.Response.Choices[0].Delta.Content
			reasoning += evt.Response.Choices[0].Delta.ReasoningContent
		}
		if _, ok := evt.Extensions[acpToolUpdateExtension]; ok {
			toolEvents++
		}
		if _, ok := evt.Extensions[acpPlanExtension]; ok {
			planEvents++
		}
		if evt.Response.Done && !evt.Response.IsPartial &&
			evt.Response.Object == model.ObjectTypeChatCompletion {
			finals = append(finals, evt)
		}
	}
	require.Len(t, finals, 1)
	require.Equal(t, "hello world", finals[0].Response.Choices[0].Message.Content)
	require.Equal(t, "thinking", finals[0].Response.Choices[0].Message.ReasoningContent)
	require.Equal(t, "hello world", assistantText)
	require.Equal(t, "thinking", reasoning)
	require.Equal(t, 3, finals[0].Response.Usage.PromptTokens)
	require.Equal(t, 5, finals[0].Response.Usage.CompletionTokens)
	require.Equal(t, 8, finals[0].Response.Usage.TotalTokens)
	require.Equal(t, 1, toolEvents)
	require.Equal(t, 1, planEvents)
	require.Equal(t, 1, stateDeltas)
}

func TestRunReturnsExplicitErrorOnSessionUpdateOverflow(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_overflow",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "prompt-overflow",
	})
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)

	var overflowErr *event.Event
	for evt := range events {
		if evt.Error != nil && evt.Error.Message == errSessionUpdateOverflow.Error() {
			overflowErr = evt
		}
	}
	require.NotNil(t, overflowErr)
}

func TestRunOverflowWaitsForCancelBeforeNextPrompt(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_overflow_wait_cancel",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "overflow-cancel-wait",
	}
	firstInvocation := newSessionInvocation(t, service, key)
	firstInvocation.Message = model.NewUserMessage("first")
	secondInvocation := &agent.Invocation{
		Session:        firstInvocation.Session,
		SessionService: service,
		Message:        model.NewUserMessage("second"),
	}

	firstEvents, err := acpAgent.Run(context.Background(), firstInvocation)
	require.NoError(t, err)
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	var turn *activeTurn
	require.Eventually(t, func() bool {
		var ok bool
		turn, ok = binding.process.activeTurns.get(binding.id)
		return ok && turn.hasOverflowed()
	}, 2*time.Second, 10*time.Millisecond)

	secondEvents, err := acpAgent.Run(context.Background(), secondInvocation)
	require.NoError(t, err)
	firstCollected := make(chan []*event.Event, 1)
	secondCollected := make(chan []*event.Event, 1)
	go func() { firstCollected <- collectEvents(firstEvents) }()
	go func() { secondCollected <- collectEvents(secondEvents) }()

	first := waitCollectedEvents(t, firstCollected)
	second := waitCollectedEvents(t, secondCollected)
	require.True(t, hasEventError(first, errSessionUpdateOverflow.Error()))
	require.False(t, hasEventError(second, "prompt arrived before pending cancel completed"))
	require.NotEmpty(t, second)
}

func TestRunOverflowRetiresProcessAndRecoversSameRun(t *testing.T) {
	t.Parallel()

	marker := t.TempDir() + "/overflow-marker"
	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_overflow_ignore_cancel_once",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_OVERFLOW_MARKER="+marker),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "overflow-retire",
	}
	firstInvocation := newSessionInvocation(t, service, key)
	firstInvocation.Message = model.NewUserMessage("first")
	secondInvocation := &agent.Invocation{
		Session:        firstInvocation.Session,
		SessionService: service,
		Message:        model.NewUserMessage("second"),
	}

	firstEvents, err := acpAgent.Run(context.Background(), firstInvocation)
	require.NoError(t, err)
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	var turn *activeTurn
	require.Eventually(t, func() bool {
		var ok bool
		turn, ok = binding.process.activeTurns.get(binding.id)
		return ok && turn.hasOverflowed()
	}, 2*time.Second, 10*time.Millisecond)

	secondEvents, err := acpAgent.Run(context.Background(), secondInvocation)
	require.NoError(t, err)
	firstCollected := make(chan []*event.Event, 1)
	secondCollected := make(chan []*event.Event, 1)
	go func() { firstCollected <- collectEvents(firstEvents) }()
	go func() { secondCollected <- collectEvents(secondEvents) }()

	first := waitCollectedEvents(t, firstCollected)
	second := waitCollectedEvents(t, secondCollected)
	require.True(t, hasEventError(first, errSessionUpdateOverflow.Error()))
	require.False(t, hasEventError(second, "prompt arrived before pending cancel completed"))
	require.NotEmpty(t, second)
	require.Equal(t, uint64(2),
		snapshotConnectionManager(acpAgent.connections).generation)
}

func TestRunContextCancellationSendsCancelAndKeepsProcess(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_cancel",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "prompt-cancel",
	})
	invocation.Message = model.NewUserMessage("hello")
	ctx, cancel := context.WithCancel(context.Background())

	events, err := acpAgent.Run(ctx, invocation)
	require.NoError(t, err)

	collected := make(chan []*event.Event, 1)
	go func() {
		var got []*event.Event
		for evt := range events {
			got = append(got, evt)
		}
		collected <- got
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case got := <-collected:
		require.NotEmpty(t, got)
	case <-time.After(3 * time.Second):
		t.Fatal("prompt cancellation did not finish")
	}
	require.Equal(t, lifecycleRunning,
		snapshotConnectionManager(acpAgent.connections).state)
}

func collectEvents(events <-chan *event.Event) []*event.Event {
	var collected []*event.Event
	for evt := range events {
		collected = append(collected, evt)
	}
	return collected
}

func waitCollectedEvents(
	t *testing.T,
	collected <-chan []*event.Event,
) []*event.Event {
	t.Helper()
	select {
	case events := <-collected:
		return events
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for events")
		return nil
	}
}

func hasEventError(events []*event.Event, contains string) bool {
	for _, evt := range events {
		if evt.Error != nil && strings.Contains(evt.Error.Message, contains) {
			return true
		}
	}
	return false
}

func TestRunCancellationWithoutReaderReleasesResources(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_stream",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "prompt-cancel-unread",
	}
	invocation := newSessionInvocation(t, service, key)
	invocation.Message = model.NewUserMessage("hello")
	ctx, cancel := context.WithCancel(context.Background())

	events, err := acpAgent.Run(ctx, invocation)
	require.NoError(t, err)
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	require.Eventually(t, func() bool {
		_, ok := binding.process.activeTurns.get(binding.id)
		return ok
	}, time.Second, 10*time.Millisecond)

	cancel()
	require.Eventually(t, func() bool {
		acpAgent.connections.activityMu.Lock()
		active := acpAgent.connections.activeOperations
		acpAgent.connections.activityMu.Unlock()
		if active != 0 {
			return false
		}
		gateCtx, gateCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer gateCancel()
		if err := binding.acquirePrompt(gateCtx); err != nil {
			return false
		}
		binding.releasePrompt()
		return true
	}, 3*time.Second, 10*time.Millisecond)

	select {
	case _, ok := <-events:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("event channel remained open after canceled prompt")
	}
}

func TestRunProcessExitFailsTurnAndNextRunRebuilds(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_process_exit",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "process-exit",
	})
	invocation.Message = model.NewUserMessage("hello")

	firstEvents, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	var firstError *event.Event
	for evt := range firstEvents {
		if evt.Error != nil {
			firstError = evt
		}
	}
	require.NotNil(t, firstError)
	require.Contains(t, firstError.Error.Message, "process exited")
	require.Contains(t, firstError.Error.Message, "acp helper stderr")
	require.Equal(t, lifecycleStopped,
		snapshotConnectionManager(acpAgent.connections).state)
	require.Equal(t, uint64(1),
		snapshotConnectionManager(acpAgent.connections).generation)

	invocation.Message = model.NewUserMessage("again")
	secondEvents, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	for range secondEvents {
	}
	require.Equal(t, uint64(2),
		snapshotConnectionManager(acpAgent.connections).generation)
}
