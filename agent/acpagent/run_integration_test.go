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
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	trunner "trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestRunStaleEmptySnapshotRestoresCurrentPersistedIdentity(t *testing.T) {
	for _, mode := range []string{"load_success", "load_unknown", "new_only"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := integrationContext(t)
			requestLog := t.TempDir() + "/requests"
			workspace := SessionWorkspace{ID: "workspace", WorkDir: t.TempDir()}
			started, unblock := make(chan struct{}), make(chan struct{})
			var release sync.Once
			t.Cleanup(func() { release.Do(func() { close(unblock) }) })
			var first atomic.Bool
			acpAgent := newHelperAgentWithOptions(t, mode, io.Discard, false,
				WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"),
				WithSessionWorkDirResolver(func(ctx context.Context, key session.Key) (SessionWorkspace, error) {
					if !first.Swap(true) {
						close(started)
						select {
						case <-unblock:
						case <-ctx.Done():
							return SessionWorkspace{}, ctx.Err()
						}
					}
					return workspace, nil
				}),
			)
			service := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "stale"}
			newSessionInvocation(t, service, key)
			r := trunner.NewRunner(key.AppName, acpAgent, trunner.WithSessionService(service))
			t.Cleanup(func() { _ = r.Close() })
			type runResult struct {
				events []*event.Event
				err    error
			}
			done := make(chan runResult, 1)
			go func() {
				out, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("A"))
				result := runResult{err: err}
				if err == nil {
					result.events = collectEvents(out)
				}
				done <- result
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("first request did not reach workspace resolution")
			}
			out, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("B"))
			require.NoError(t, err)
			requirePromptSuccess(t, collectEventsBounded(t, out))
			original := acpAgent.sessions.lookup(key)
			require.NotNil(t, original)
			before := snapshotSessionStateMustLoad(t, service, key, original.boundState)
			require.NoError(t, acpAgent.CloseSession(ctx, key))
			require.Nil(t, acpAgent.sessions.lookup(key))
			require.Equal(t, before, snapshotSessionStateMustLoad(t, service, key, original.boundState))
			release.Do(func() { close(unblock) })
			var result runResult
			select {
			case result = <-done:
			case <-ctx.Done():
				t.Fatal("first request did not finish")
			}
			wantPrompts, wantLoads := 1, 1
			switch mode {
			case "load_success":
				require.NoError(t, result.err)
				requirePromptSuccess(t, result.events)
				restored := acpAgent.sessions.lookup(key)
				require.NotNil(t, restored)
				require.Equal(t, original.id, restored.id)
				wantPrompts = 2
			case "load_unknown":
				require.Error(t, result.err)
				require.Equal(t, ErrorCodeSessionUnknown, *model.ResponseErrorFromError(result.err, "agent_run_error").Code)
				require.Nil(t, acpAgent.sessions.lookup(key))
			case "new_only":
				require.ErrorIs(t, result.err, ErrSessionRecoveryUnsupported)
				require.Nil(t, acpAgent.sessions.lookup(key))
				wantLoads = 0
			}
			require.Equal(t, before, snapshotSessionStateMustLoad(t, service, key, original.boundState))
			methods := readHelperRequests(t, requestLog)
			require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
			require.Equal(t, wantLoads, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
			require.Equal(t, wantPrompts, countHelperRequests(methods, acpsdk.AgentMethodSessionPrompt))
		})
	}
}

func TestRunDisconnectedProcessIsRetiredAndNextRunRestores(t *testing.T) {
	t.Parallel()
	requestLog := t.TempDir() + "/requests"
	acpAgent := newHelperAgentWithOptions(t, "load_disconnect_once", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_DISCONNECT_MARKER="+t.TempDir()+"/disconnected", "ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"),
	)
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "disconnected"}
	invocation := newSessionInvocation(t, service, key)
	invocation.Message = model.NewUserMessage("hello")
	binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	otherKey := session.Key{AppName: "app", UserID: "other-user", SessionID: "other"}
	other := newSessionInvocation(t, service, otherKey)
	otherBinding, err := acpAgent.acquireSession(integrationContext(t), other)
	require.NoError(t, err)
	before := loadSessionState(t, service, invocation.Session)
	out, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	got := collectEventsBounded(t, out)
	require.NotEmpty(t, got)
	require.True(t, got[len(got)-1].IsError())
	requireProcessDone(t, binding.process)
	require.True(t, binding.retired.Load())
	require.True(t, otherBinding.retired.Load())
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.Nil(t, acpAgent.sessions.lookup(otherKey))
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	out, err = acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEventsBounded(t, out))
	restored := acpAgent.sessions.lookup(key)
	require.Equal(t, binding.id, restored.id)
	require.NotSame(t, binding.process, restored.process)
	require.Equal(t, uint64(2), restored.generation)
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	methods := readHelperRequests(t, requestLog)
	require.Equal(t, 2, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
	require.Equal(t, 2, countHelperRequests(methods, acpsdk.AgentMethodSessionPrompt))
	require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
}

func TestRunPromptUnknownSessionRetiresBindingWithoutReplay(t *testing.T) {
	for _, mode := range []string{"load_success", "load_unknown"} {
		t.Run(mode, func(t *testing.T) {
			requestLog := t.TempDir() + "/requests"
			acpAgent := newHelperAgentWithOptions(t, mode, io.Discard, false,
				WithAuthMethodSelectorFunc(agentLoginSelector()),
				WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"),
			)
			service := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "unknown"}
			invocation := newSessionInvocation(t, service, key)
			invocation.Message = model.NewUserMessage("hello")
			binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
			require.NoError(t, err)
			before := loadSessionState(t, service, invocation.Session)
			_, err = binding.process.connection.CloseSession(integrationContext(t), acpsdk.CloseSessionRequest{SessionId: binding.id})
			require.NoError(t, err)
			out, err := acpAgent.Run(integrationContext(t), invocation)
			require.NoError(t, err)
			got := collectEventsBounded(t, out)
			require.NotEmpty(t, got)
			require.True(t, got[len(got)-1].IsError())
			require.Contains(t, got[len(got)-1].Error.Message, "Resource not found")
			require.True(t, binding.retired.Load())
			require.Nil(t, acpAgent.sessions.lookup(key))
			require.Same(t, binding.process, acpAgent.connections.currentProcess())
			require.Equal(t, before, loadSessionState(t, service, invocation.Session))
			methods := readHelperRequests(t, requestLog)
			require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionPrompt))
			require.Zero(t, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
			out, err = acpAgent.Run(integrationContext(t), invocation)
			if mode == "load_success" {
				require.NoError(t, err)
				requirePromptSuccess(t, collectEventsBounded(t, out))
				require.Equal(t, binding.id, acpAgent.sessions.lookup(key).id)
			} else {
				require.Error(t, err)
				require.NotNil(t, model.ResponseErrorFromError(err, "agent_run_error").Code)
				require.Equal(t, ErrorCodeSessionUnknown, *model.ResponseErrorFromError(err, "agent_run_error").Code)
				require.Nil(t, out)
				require.Nil(t, acpAgent.sessions.lookup(key))
			}
			require.Equal(t, before, loadSessionState(t, service, invocation.Session))
			methods = readHelperRequests(t, requestLog)
			require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
			require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
			wantPrompts := 2
			if mode == "load_unknown" {
				wantPrompts = 1
			}
			require.Equal(t, wantPrompts, countHelperRequests(methods, acpsdk.AgentMethodSessionPrompt))
		})
	}
}

func TestRunPromptRejectionKeepsBinding(t *testing.T) {
	t.Parallel()
	acpAgent := newHelperAgentWithOptions(t, "load_prompt_error", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "rejected"}
	invocation := newSessionInvocation(t, inmemory.NewSessionService(), key)
	invocation.Message = model.NewUserMessage("hello")
	binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		out, err := acpAgent.Run(integrationContext(t), invocation)
		require.NoError(t, err)
		got := collectEventsBounded(t, out)
		require.NotEmpty(t, got)
		require.True(t, got[len(got)-1].IsError())
		require.Contains(t, got[len(got)-1].Error.Message, "Invalid params")
		require.Same(t, binding, acpAgent.sessions.lookup(key))
		require.False(t, binding.retired.Load())
	}
}

const integrationTestTimeout = 5 * time.Second

func TestRunSendsAdvertisedPromptBlocks(t *testing.T) {
	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_media_echo",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "prompt-media",
	})
	invocation.Message = model.NewUserMessage("inspect")
	invocation.Message.AddImageData([]byte("image-bytes"), "", "png")
	invocation.Message.AddAudioData([]byte("audio-bytes"), "wav")
	invocation.Message.AddFileData("notes.txt", []byte("file-bytes"), "text/plain")

	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	got := collectEventsBounded(t, events)
	requirePromptSuccess(t, got)

	var content string
	for _, evt := range got {
		if evt.Response != nil &&
			evt.Response.Done &&
			!evt.Response.IsPartial &&
			len(evt.Response.Choices) > 0 {
			content = evt.Response.Choices[0].Message.Content
		}
	}
	require.NotEmpty(t, content)
	var blocks []acpsdk.ContentBlock
	require.NoError(t, json.Unmarshal([]byte(content), &blocks))
	require.Len(t, blocks, 4)
	require.Equal(t, "inspect", blocks[0].Text.Text)
	require.NotNil(t, blocks[1].Image)
	require.Equal(t,
		base64.StdEncoding.EncodeToString([]byte("image-bytes")),
		blocks[1].Image.Data)
	require.Equal(t, "image/png", blocks[1].Image.MimeType)
	require.NotNil(t, blocks[2].Audio)
	require.Equal(t,
		base64.StdEncoding.EncodeToString([]byte("audio-bytes")),
		blocks[2].Audio.Data)
	require.Equal(t, "audio/wav", blocks[2].Audio.MimeType)
	require.NotNil(t, blocks[3].Resource)
	resource := blocks[3].Resource.Resource.TextResourceContents
	require.NotNil(t, resource)
	require.Equal(t, "file:///notes.txt", resource.Uri)
	require.Equal(t, "file-bytes", resource.Text)
	require.NotNil(t, resource.MimeType)
	require.Equal(t, "text/plain", *resource.MimeType)
}

func TestRunWarnsAndDropsUnadvertisedPromptContent(t *testing.T) {
	logs := captureACPWarnLogs(t)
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
		SessionID: "unsupported-media",
	})
	invocation.Message = model.NewUserMessage("inspect")
	invocation.Message.AddImageData([]byte("image-bytes"), "", "png")
	invocation.Message.AddFileData("notes.txt", []byte("file-bytes"), "text/plain")

	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEventsBounded(t, events))
	require.Contains(t, logs.String(), "prompt media is not supported by agent")
	require.Contains(t, logs.String(), "media_type=image")
	require.Contains(t, logs.String(), "inline file resource is not supported by agent")
	require.Contains(t, logs.String(), "capability=embeddedContext")
}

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

	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	got := collectEventsBounded(t, events)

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
	require.Zero(t, stateDeltas)
}

func TestRunUsesEventChannelBufferSize(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_cancel",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEventChannelBufferSize(3),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "event-buffer",
	})
	invocation.Message = model.NewUserMessage("hello")
	invocation.RunOptions = agent.NewRunOptions(
		agent.WithEventChannelBufferSize(7),
	)
	ctx, cancel := context.WithCancel(context.Background())
	events, err := acpAgent.Run(ctx, invocation)
	require.NoError(t, err)
	require.Equal(t, 7, cap(events))
	cancel()
	_ = collectEventsBounded(t, events)
}

func TestRunWithoutReaderDoesNotBlockNextPrompt(t *testing.T) {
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
		SessionID: "overflow-cancel-wait",
	}
	firstInvocation := newSessionInvocation(t, service, key)
	firstInvocation.Message = model.NewUserMessage("first")
	secondInvocation := &agent.Invocation{
		Session:        firstInvocation.Session,
		SessionService: service,
		Message:        model.NewUserMessage("second"),
	}

	firstEvents, err := acpAgent.Run(integrationContext(t), firstInvocation)
	require.NoError(t, err)
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	require.Eventually(t, func() bool {
		_, active := binding.process.activeTurns.get(binding.id)
		return !active
	}, 2*time.Second, 10*time.Millisecond)

	secondEvents, err := acpAgent.Run(integrationContext(t), secondInvocation)
	require.NoError(t, err)
	second := collectEventsBounded(t, secondEvents)
	requirePromptSuccess(t, second)
	first := collectEventsBounded(t, firstEvents)
	require.NotEmpty(t, first)
}

func TestRunDroppedStreamingUpdatesDoNotLoseFinal(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_stream",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEventChannelBufferSize(2),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "delivery-drop-final",
	}
	invocation := newSessionInvocation(t, service, key)
	invocation.Message = model.NewUserMessage("hello")
	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	var final *event.Event
	for _, evt := range collectEventsBounded(t, events) {
		require.Nil(t, evt.Error)
		if evt.Response.Done && !evt.Response.IsPartial {
			final = evt
		}
	}
	require.NotNil(t, final)
	require.Equal(t, "hello world", final.Response.Choices[0].Message.Content)
}

func TestRunContextCancellationSendsCancelAndKeepsProcess(t *testing.T) {
	t.Parallel()

	promptMarker := t.TempDir() + "/prompt-received"
	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_cancel",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_PROMPT_RECEIVED_MARKER="+promptMarker),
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
	key := session.Key{
		AppName:   invocation.Session.AppName,
		UserID:    invocation.Session.UserID,
		SessionID: invocation.Session.ID,
	}
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)

	collected := make(chan []*event.Event, 1)
	go func() {
		var got []*event.Event
		for evt := range events {
			got = append(got, evt)
		}
		collected <- got
	}()
	requireFileEventually(t, promptMarker)
	cancel()
	select {
	case got := <-collected:
		require.NotEmpty(t, got)
	case <-time.After(3 * time.Second):
		t.Fatal("prompt cancellation did not finish")
	}
	require.Equal(t, lifecycleRunning,
		snapshotConnectionManager(acpAgent.connections).state)
	require.False(t, binding.retired.Load())
	require.Same(t, binding, acpAgent.sessions.lookup(key))
}

func TestRunContextCancellationIsolatesUnconfirmedRemoteTurn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		mode           string
		wantGeneration uint64
	}{
		{
			name:           "session close confirms cleanup",
			mode:           "prompt_cancel_hold",
			wantGeneration: 1,
		},
		{
			name:           "session close failure retires process",
			mode:           "prompt_cancel_hold_close_error",
			wantGeneration: 2,
		},
		{
			name:           "missing close capability retires process",
			mode:           "prompt_cancel_hold_no_close",
			wantGeneration: 2,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			marker := t.TempDir() + "/cancel-marker"
			requestLog := t.TempDir() + "/requests"
			acpAgent := newHelperAgentWithOptions(
				t,
				test.mode,
				io.Discard,
				false,
				WithAuthMethodSelectorFunc(agentLoginSelector()),
				WithEnv("ACP_HELPER_CANCEL_MARKER="+marker, "ACP_HELPER_REQUEST_LOG="+requestLog),
			)
			service := inmemory.NewSessionService()
			key := session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "cancel-unconfirmed-" + test.mode,
			}
			firstInvocation := newSessionInvocation(t, service, key)
			firstInvocation.Message = model.NewUserMessage("first")
			secondInvocation := &agent.Invocation{
				Session:        firstInvocation.Session,
				SessionService: service,
				Message:        model.NewUserMessage("second"),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			firstEvents, err := acpAgent.Run(ctx, firstInvocation)
			require.NoError(t, err)
			firstCollected := make(chan []*event.Event, 1)
			go func() { firstCollected <- collectEvents(firstEvents) }()
			require.Eventually(t, func() bool {
				_, err := os.Stat(marker)
				return err == nil
			}, 2*time.Second, 10*time.Millisecond)
			oldBinding := acpAgent.sessions.lookup(key)
			require.NotNil(t, oldBinding)

			before := loadSessionState(t, service, firstInvocation.Session)
			newRequests := countHelperRequests(readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionNew)
			cancel()
			secondEvents, err := acpAgent.Run(integrationContext(t), secondInvocation)
			require.NoError(t, err)
			secondCollected := make(chan []*event.Event, 1)
			go func() { secondCollected <- collectEvents(secondEvents) }()

			first := waitCollectedEvents(t, firstCollected)
			second := waitCollectedEvents(t, secondCollected)
			require.True(t, hasEventError(first, context.Canceled.Error()))
			require.True(t, hasEventError(first, errPromptCancelUnconfirmed.Error()))
			if test.mode == "prompt_cancel_hold_close_error" {
				require.True(t, hasEventError(first, "session close called"))
			}
			if test.mode == "prompt_cancel_hold_no_close" {
				require.True(t, hasEventError(first, errSessionCloseUnsupported.Error()))
			}
			require.True(t, hasEventError(second, "session/load"))
			require.False(t, hasEventError(second, "prompt arrived"))
			require.Equal(t, before, loadSessionState(t, service, firstInvocation.Session))
			require.Equal(t, before, loadSessionState(t, service, secondInvocation.Session))
			methods := readHelperRequests(t, requestLog)
			require.Equal(t, newRequests, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
			require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionPrompt))
			require.Contains(t, methods, acpsdk.AgentMethodSessionLoad)
			require.Equal(t, test.wantGeneration,
				snapshotConnectionManager(acpAgent.connections).generation)

			require.Nil(t, acpAgent.sessions.lookup(key))
			require.True(t, oldBinding.retired.Load())
		})
	}
}

func collectEvents(events <-chan *event.Event) []*event.Event {
	var collected []*event.Event
	for evt := range events {
		collected = append(collected, evt)
	}
	return collected
}

func collectEventsBounded(t *testing.T, events <-chan *event.Event) []*event.Event {
	t.Helper()
	collected := make(chan []*event.Event, 1)
	go func() {
		collected <- collectEvents(events)
	}()
	return waitCollectedEvents(t, collected)
}

func integrationContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), integrationTestTimeout)
	t.Cleanup(cancel)
	return ctx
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

func requirePromptSuccess(t *testing.T, events []*event.Event) {
	t.Helper()
	require.NotEmpty(t, events)
	finalEvents := 0
	for _, evt := range events {
		require.NotNil(t, evt)
		require.Nil(t, evt.Error)
		if evt.Response != nil &&
			evt.Response.Done &&
			!evt.Response.IsPartial &&
			evt.Response.Object == model.ObjectTypeChatCompletion {
			finalEvents++
		}
	}
	require.Equal(t, 1, finalEvents)
}

func requireFileEventually(t *testing.T, path string) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
}

func TestRunCancellationWithoutReaderReleasesResources(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_cancel",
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
		gateCtx, gateCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer gateCancel()
		if err := binding.acquirePrompt(gateCtx); err != nil {
			return false
		}
		binding.releasePrompt()
		return true
	}, 3*time.Second, 10*time.Millisecond)

	require.True(t, hasEventError(
		collectEventsBounded(t, events),
		context.Canceled.Error(),
	))
}

func TestRunWithoutReaderPreservesBufferedFinal(t *testing.T) {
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
		SessionID: "overflow-no-reader",
	}
	invocation := newSessionInvocation(t, service, key)
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	require.Eventually(t, func() bool {
		_, active := binding.process.activeTurns.get(binding.id)
		return !active
	}, 2*time.Second, 10*time.Millisecond)
	require.False(t, binding.retired.Load())

	var final *event.Event
	for _, evt := range collectEventsBounded(t, events) {
		if evt.Response.Done &&
			!evt.Response.IsPartial &&
			evt.Response.Object == model.ObjectTypeChatCompletion {
			final = evt
		}
	}
	require.NotNil(t, final)
	require.Equal(t, "hello world",
		final.Response.Choices[0].Message.Content)
}

func TestRunnerPersistsCompletedACPToolEvents(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_tool_result",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	r := trunner.NewRunner("app", acpAgent, trunner.WithSessionService(service))
	t.Cleanup(func() {
		require.NoError(t, r.Close())
		require.NoError(t, acpAgent.Close())
	})

	events, err := r.Run(
		integrationContext(t),
		"user",
		"persisted-tool",
		model.NewUserMessage("read the file"),
	)
	require.NoError(t, err)
	_ = collectEventsBounded(t, events)

	stored, err := service.GetSession(context.Background(), session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "persisted-tool",
	})
	require.NoError(t, err)
	var toolCall, toolResult bool
	for _, evt := range stored.Events {
		if evt.IsToolCallResponse() && !evt.IsPartial {
			toolCall = true
		}
		if evt.IsToolResultResponse() {
			toolResult = true
			require.Equal(t, "file contents", evt.Choices[0].Message.Content)
		}
	}
	require.True(t, toolCall)
	require.True(t, toolResult)
}

func TestRunCompletionWithoutReaderReleasesPrompt(t *testing.T) {
	t.Parallel()

	promptMarker := t.TempDir() + "/prompt-received"
	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_stream",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_PROMPT_RECEIVED_MARKER="+promptMarker),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "completion-no-reader",
	}
	invocation := newSessionInvocation(t, service, key)
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	requireFileEventually(t, promptMarker)
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	require.Eventually(t, func() bool {
		_, active := binding.process.activeTurns.get(binding.id)
		return !active
	}, 3*time.Second, 10*time.Millisecond)
	require.False(t, binding.retired.Load())
	collected := make(chan []*event.Event, 1)
	go func() { collected <- collectEvents(events) }()
	_ = waitCollectedEvents(t, collected)
}

func TestRunProcessExitFailsTurnAndNextRunRebuilds(t *testing.T) {
	t.Parallel()

	exitMarker := t.TempDir() + "/process-exited"
	requestLog := t.TempDir() + "/requests"
	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_process_exit",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_PROCESS_EXIT_MARKER="+exitMarker, "ACP_HELPER_REQUEST_LOG="+requestLog),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "process-exit",
	})
	invocation.Message = model.NewUserMessage("hello")

	firstEvents, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	key := session.Key{
		AppName:   invocation.Session.AppName,
		UserID:    invocation.Session.UserID,
		SessionID: invocation.Session.ID,
	}
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	before := loadSessionState(t, service, invocation.Session)
	var firstError *event.Event
	for _, evt := range collectEventsBounded(t, firstEvents) {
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
	require.True(t, binding.retired.Load())
	require.Nil(t, acpAgent.sessions.lookup(key))

	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	newRequests := countHelperRequests(readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionNew)
	invocation.Message = model.NewUserMessage("again")
	secondEvents, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEventsBounded(t, secondEvents))
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	require.Equal(t, binding.id, acpAgent.sessions.lookup(key).id)
	methods := readHelperRequests(t, requestLog)
	require.Equal(t, newRequests, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
	require.Equal(t, 2, countHelperRequests(methods, acpsdk.AgentMethodSessionPrompt))
	require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
	require.Equal(t, uint64(2),
		snapshotConnectionManager(acpAgent.connections).generation)
}
