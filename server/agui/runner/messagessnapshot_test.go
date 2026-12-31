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
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/aggregator"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/internal/eventstream"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/internal/multimodal"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/internal/source"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/internal/track"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/translator"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestMessagesSnapshotRequiresAppName(t *testing.T) {
	svc := &testSessionService{}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		tracker:           tracker,
	}

	ch, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	assert.Nil(t, ch)
	assert.Error(t, err)
}

func TestMessagesSnapshotRequiresRunner(t *testing.T) {
	r := &runner{}
	ch, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	assert.Nil(t, ch)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "runner is nil")
}

func TestMessagesSnapshotRequiresInput(t *testing.T) {
	r := &runner{
		runner: noopBaseRunner{},
	}
	ch, err := r.MessagesSnapshot(context.Background(), nil)
	assert.Nil(t, ch)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "run input cannot be nil")
}

func TestMessagesSnapshotRequiresSessionService(t *testing.T) {
	r := &runner{
		runner:         noopBaseRunner{},
		appName:        "demo",
		userIDResolver: NewOptions().UserIDResolver,
	}

	ch, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	assert.Nil(t, ch)
	assert.Error(t, err)
}

func TestMessagesSnapshotHappyPath(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hello"),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "thinking")),
			newTrackEvent(t, aguievents.NewToolCallStartEvent("tool-call-1", "calc", aguievents.WithParentMessageID("assistant-1"))),
			newTrackEvent(t, aguievents.NewToolCallArgsEvent("tool-call-1", "{\"a\":1}")),
			newTrackEvent(t, aguievents.NewToolCallEndEvent("tool-call-1")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-1")),
			newTrackEvent(t, aguievents.NewToolCallResultEvent("tool-msg-1", "tool-call-1", "42")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)

	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])

	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 3)
	assert.Equal(t, types.RoleUser, snapshot.Messages[0].Role)
	content, ok := snapshot.Messages[0].ContentString()
	require.True(t, ok)
	assert.Equal(t, "hello", content)
	assert.Equal(t, types.RoleAssistant, snapshot.Messages[1].Role)
	require.Len(t, snapshot.Messages[1].ToolCalls, 1)
	assert.Equal(t, "calc", snapshot.Messages[1].ToolCalls[0].Function.Name)
	assert.Equal(t, types.RoleTool, snapshot.Messages[2].Role)
	assert.Equal(t, "tool-call-1", snapshot.Messages[2].ToolCallID)

	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
}

func TestMessagesSnapshotAcceptsLegacyTextUserBoundary(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("old-assistant", "orphan")),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("user-1", aguievents.WithRole("user"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("user-1", "hello")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("user-1")),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "hi")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-1")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 2)
	assert.Equal(t, types.RoleUser, snapshot.Messages[0].Role)
	assert.Equal(t, "user-1", snapshot.Messages[0].ID)
	assert.Equal(t, types.RoleAssistant, snapshot.Messages[1].Role)
	assert.Equal(t, "assistant-1", snapshot.Messages[1].ID)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
}

func TestMessagesSnapshotIncludesRunEventsWhenEnabled(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hi"),
			newTrackEvent(t, aguievents.NewRunStartedEvent("thread", "real-run-1")),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "hello")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-1")),
			newTrackEvent(t, aguievents.NewRunFinishedEventWithOptions(
				"thread",
				"real-run-1",
				aguievents.WithResult("ok"),
			)),
			newTrackEvent(t, aguievents.NewRunErrorEvent(
				"boom",
				aguievents.WithRunID("real-run-2"),
				aguievents.WithErrorCode("E_RUN"),
			)),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
		messagesSnapshotRunLifecycleEventsEnabled: true,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "history-run"},
	)
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 5)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])

	assert.Equal(t, types.RoleUser, snapshot.Messages[0].Role)
	assert.Equal(t, types.RoleActivity, snapshot.Messages[1].Role)
	assert.Equal(t, string(aguievents.EventTypeRunStarted), snapshot.Messages[1].ActivityType)
	startedContent, ok := snapshot.Messages[1].ContentActivity()
	require.True(t, ok)
	assert.Equal(t, map[string]any{"threadId": "thread", "runId": "real-run-1"}, startedContent)

	assert.Equal(t, types.RoleAssistant, snapshot.Messages[2].Role)
	content, ok := snapshot.Messages[2].ContentString()
	require.True(t, ok)
	assert.Equal(t, "hello", content)

	assert.Equal(t, types.RoleActivity, snapshot.Messages[3].Role)
	assert.Equal(t, string(aguievents.EventTypeRunFinished), snapshot.Messages[3].ActivityType)
	finishedContent, ok := snapshot.Messages[3].ContentActivity()
	require.True(t, ok)
	assert.Equal(t, map[string]any{"threadId": "thread", "runId": "real-run-1", "result": "ok"}, finishedContent)

	assert.Equal(t, types.RoleActivity, snapshot.Messages[4].Role)
	assert.Equal(t, string(aguievents.EventTypeRunError), snapshot.Messages[4].ActivityType)
	errContent, ok := snapshot.Messages[4].ContentActivity()
	require.True(t, ok)
	assert.Equal(t, map[string]any{"message": "boom", "runId": "real-run-2", "code": "E_RUN"}, errContent)
}

func TestMessagesSnapshotOmitsRunEventsByDefault(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hi"),
			newTrackEvent(t, aguievents.NewRunStartedEvent("thread", "real-run")),
			newTrackEvent(t, aguievents.NewRunFinishedEvent("thread", "real-run")),
			newTrackEvent(t, aguievents.NewRunErrorEvent("boom", aguievents.WithRunID("real-run"))),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "history-run"},
	)
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 1)
	assert.Equal(t, types.RoleUser, snapshot.Messages[0].Role)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
}

func TestMessagesSnapshotAttachesSourceMetadataIndex(t *testing.T) {
	baseTime := time.Date(2026, 6, 12, 10, 0, 0, 0, time.UTC)
	assistantMetadata := source.Metadata{
		EventID:      "evt-assistant",
		Author:       "member-a",
		InvocationID: "inv-assistant",
		Branch:       "root.member-a",
	}
	toolMetadata := source.Metadata{
		EventID:      "evt-tool-result",
		Author:       "member-a",
		InvocationID: "inv-tool",
		Branch:       "root.member-a",
	}
	orphanMetadata := source.Metadata{
		EventID:      "evt-orphan",
		Author:       "member-a",
		InvocationID: "inv-orphan",
		Branch:       "root.member-a",
	}
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newTrackEventAt(t, withSnapshotRawEvent(
				withSnapshotTimestamp(aguievents.NewTextMessageStartEvent(
					"orphan-assistant",
					aguievents.WithRole("assistant"),
				), baseTime.Add(-time.Second)),
				orphanMetadata,
			), baseTime.Add(time.Hour)),
			newTrackEventAt(t, withSnapshotTimestamp(aguievents.NewCustomEvent(
				multimodal.CustomEventNameUserMessage,
				aguievents.WithValue(types.Message{
					ID:      "user-1",
					Role:    types.RoleUser,
					Content: "hi",
				}),
			), baseTime), baseTime.Add(time.Hour)),
			newTrackEventAt(t, withSnapshotTimestamp(
				aguievents.NewRunFinishedEvent("thread", "real-run"),
				baseTime.Add(500*time.Millisecond),
			), baseTime.Add(time.Hour)),
			newTrackEventAt(t, withSnapshotRawEvent(
				withSnapshotTimestamp(aguievents.NewToolCallStartEvent(
					"tool-call-1",
					"calc",
					aguievents.WithParentMessageID("assistant-1"),
				), baseTime.Add(time.Second)),
				assistantMetadata,
			), baseTime.Add(time.Hour)),
			newTrackEventAt(t, withSnapshotRawEvent(
				withSnapshotTimestamp(aguievents.NewToolCallEndEvent("tool-call-1"), baseTime.Add(2*time.Second)),
				assistantMetadata,
			), baseTime.Add(time.Hour)),
			newTrackEventAt(t, withSnapshotRawEvent(
				withSnapshotTimestamp(aguievents.NewToolCallResultEvent(
					"tool-msg-1",
					"tool-call-1",
					"42",
				), baseTime.Add(3*time.Second)),
				toolMetadata,
			), baseTime.Add(time.Hour)),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:                     noopBaseRunner{},
		userIDResolver:             NewOptions().UserIDResolver,
		runAgentInputHook:          NewOptions().RunAgentInputHook,
		appName:                    "demo",
		tracker:                    tracker,
		eventSourceMetadataEnabled: true,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)

	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	got, ok := snapshot.GetBaseEvent().RawEvent.(source.SnapshotMetadata)
	require.True(t, ok)
	require.Len(t, got.Messages, 3)
	require.Len(t, got.ToolCalls, 1)
	require.Contains(t, got.Messages, "user-1")
	require.Contains(t, got.Messages, "assistant-1")
	require.Contains(t, got.Messages, "tool-msg-1")
	require.Contains(t, got.ToolCalls, "tool-call-1")
	assertSnapshotSourceMetadata(t, source.Metadata{}, got.Messages["user-1"])
	assertSnapshotMetadataTimestamp(t, got.Messages["user-1"], baseTime)
	assertSnapshotSourceMetadata(t, assistantMetadata, got.Messages["assistant-1"])
	assertSnapshotMetadataTimestamp(t, got.Messages["assistant-1"], baseTime.Add(time.Second))
	assertSnapshotSourceMetadata(t, toolMetadata, got.Messages["tool-msg-1"])
	assertSnapshotMetadataTimestamp(t, got.Messages["tool-msg-1"], baseTime.Add(3*time.Second))
	assertSnapshotSourceMetadata(t, assistantMetadata, got.ToolCalls["tool-call-1"])
	assertSnapshotMetadataTimestamp(t, got.ToolCalls["tool-call-1"], baseTime.Add(time.Second))
}

func TestMessagesSnapshotAttachesForwardedPropsRunMetadata(t *testing.T) {
	baseTime := time.Date(2026, 6, 12, 10, 0, 0, 0, time.UTC)
	forwardedProps := map[string]any{
		"file_url": "https://example.com/demo.png",
		"attachments": []any{
			map[string]any{"id": "file-1", "mimeType": "image/png"},
		},
	}
	userEvent := withSnapshotRawEvent(
		withSnapshotTimestamp(aguievents.NewCustomEvent(
			multimodal.CustomEventNameUserMessage,
			aguievents.WithValue(types.Message{
				ID:      "user-1",
				Role:    types.RoleUser,
				Content: "hi",
			}),
		), baseTime),
		map[string]any{
			"runId":          "real-run",
			"author":         "demo-user",
			"forwardedProps": forwardedProps,
		},
	)
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newTrackEventAt(t, userEvent, baseTime.Add(time.Hour)),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:                     noopBaseRunner{},
		userIDResolver:             NewOptions().UserIDResolver,
		runAgentInputHook:          NewOptions().RunAgentInputHook,
		appName:                    "demo",
		tracker:                    tracker,
		eventSourceMetadataEnabled: true,
	}
	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 1)
	gotRawEvent, ok := snapshot.GetBaseEvent().RawEvent.(source.SnapshotMetadata)
	require.True(t, ok)
	require.Contains(t, gotRawEvent.Runs, "real-run")
	gotRun := gotRawEvent.Runs["real-run"]
	assert.Equal(t, "demo-user", gotRun.Author)
	assert.Equal(t, forwardedProps, gotRun.ForwardedProps)
	assertSnapshotMetadataTimestamp(t, gotRun, baseTime)
	require.Contains(t, gotRawEvent.Messages, "user-1")
	assert.Nil(t, gotRawEvent.Messages["user-1"].ForwardedProps)
}

func TestMessagesSnapshotUsesResolvedAppName(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hi"),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "hello")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-1")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		appNameResolver:   forwardedPropsAppNameResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "static-app",
		tracker:           tracker,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{
		ThreadID:       "thread",
		RunID:          "run",
		ForwardedProps: map[string]any{"appName": "dynamic-app"},
	})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 2)
	assert.Equal(t, "dynamic-app", svc.lastGetKey.AppName)
	assert.Equal(t, types.RoleAssistant, snapshot.Messages[1].Role)
	assert.Equal(t, "dynamic-app", snapshot.Messages[1].Name)
}

func TestMessagesSnapshotPreservesDistinctCanonicalToolCallIDsAcrossTurns(t *testing.T) {
	firstToolCallID := "trpc-agent-go-toolcall:inv-1:rsp-1:call-1:c0:t0"
	secondToolCallID := "trpc-agent-go-toolcall:inv-2:rsp-2:call-1:c0:t0"
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hello"),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewToolCallStartEvent(firstToolCallID, "calc", aguievents.WithParentMessageID("assistant-1"))),
			newTrackEvent(t, aguievents.NewToolCallArgsEvent(firstToolCallID, "{\"a\":1}")),
			newTrackEvent(t, aguievents.NewToolCallEndEvent(firstToolCallID)),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-1")),
			newTrackEvent(t, aguievents.NewToolCallResultEvent("tool-msg-1", firstToolCallID, "1")),
			newUserMessageTrackEvent(t, "user-2", "again"),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-2", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewToolCallStartEvent(secondToolCallID, "calc", aguievents.WithParentMessageID("assistant-2"))),
			newTrackEvent(t, aguievents.NewToolCallArgsEvent(secondToolCallID, "{\"a\":2}")),
			newTrackEvent(t, aguievents.NewToolCallEndEvent(secondToolCallID)),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-2")),
			newTrackEvent(t, aguievents.NewToolCallResultEvent("tool-msg-2", secondToolCallID, "2")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}
	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 6)
	require.Len(t, snapshot.Messages[1].ToolCalls, 1)
	require.Len(t, snapshot.Messages[4].ToolCalls, 1)
	assert.Equal(t, firstToolCallID, snapshot.Messages[1].ToolCalls[0].ID)
	assert.Equal(t, secondToolCallID, snapshot.Messages[4].ToolCalls[0].ID)
	assert.Equal(t, firstToolCallID, snapshot.Messages[2].ToolCallID)
	assert.Equal(t, secondToolCallID, snapshot.Messages[5].ToolCallID)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
}

func TestMessagesSnapshotAllowsConcurrentRequests(t *testing.T) {
	unblock := make(chan struct{})
	trackEvents := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("msg-1", "hello")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("msg-1")),
		},
	}
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           &blockingTracker{unblock: unblock, events: trackEvents},
	}

	input := &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"}

	stream1, err := r.MessagesSnapshot(context.Background(), input)
	require.NoError(t, err)

	stream2, err := r.MessagesSnapshot(context.Background(), input)
	require.NoError(t, err)

	close(unblock)

	evts1 := collectAGUIEvents(t, stream1)
	evts2 := collectAGUIEvents(t, stream2)
	require.Len(t, evts1, 3)
	require.Len(t, evts2, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), evts1[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), evts1[1])
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), evts1[2])
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), evts2[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), evts2[1])
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), evts2[2])
}

func TestMessagesSnapshotAllowsConcurrentWithRunningRun(t *testing.T) {
	agentCh := make(chan *event.Event)
	underlying := &fakeRunner{
		run: func(context.Context, string, string, model.Message, ...agent.RunOption) (<-chan *event.Event, error) {
			return agentCh, nil
		},
	}
	r := New(underlying).(*runner)
	unblock := make(chan struct{})
	close(unblock)
	trackEvents := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("msg-1", "hello")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("msg-1")),
		},
	}
	r.appName = "demo"
	r.tracker = &blockingTracker{unblock: unblock, events: trackEvents}

	runInput := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}

	runStream, err := r.Run(context.Background(), runInput)
	require.NoError(t, err)
	select {
	case evt := <-runStream:
		require.IsType(t, (*aguievents.RunStartedEvent)(nil), evt)
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for RUN_STARTED")
	}

	snapshotStream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
	})
	require.NoError(t, err)
	snapshotEvts := collectAGUIEvents(t, snapshotStream)
	require.Len(t, snapshotEvts, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), snapshotEvts[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), snapshotEvts[1])
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), snapshotEvts[2])

	close(agentCh)
	_ = collectEvents(t, runStream)
}

func TestMessagesSnapshotAfterCancelDuringReasoningKeepsSnapshotValid(t *testing.T) {
	svc := &testSessionService{}
	svc.appendTrackFn = func(ctx context.Context, sess *session.Session,
		evt *session.TrackEvent, opts ...session.Option) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if evt != nil {
			svc.trackEvents = append(svc.trackEvents, *evt)
		}
		return nil
	}
	r := New(
		&reasoningWaitRunner{},
		WithAppName("demo"),
		WithSessionService(svc),
		WithReasoningContentEnabled(true),
		WithFlushInterval(0),
	).(*runner)

	runInput := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}

	runStream, err := r.Run(context.Background(), runInput)
	require.NoError(t, err)
	waitForAGUIEventType(t, runStream, (*aguievents.ReasoningMessageContentEvent)(nil))

	err = r.Cancel(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	waitForAGUIStreamClose(t, runStream)

	snapshotStream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "snapshot",
	})
	require.NoError(t, err)

	snapshotEvents := collectAGUIEvents(t, snapshotStream)
	require.Len(t, snapshotEvents, 3)

	snapshot, ok := snapshotEvents[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.NoError(t, snapshot.Validate())
}

func TestMessagesSnapshotFollowAfterCancelStopsAtTerminalEvent(t *testing.T) {
	svc := &testSessionService{}
	svc.appendTrackFn = func(ctx context.Context, sess *session.Session,
		evt *session.TrackEvent, opts ...session.Option) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if evt != nil {
			svc.trackEvents = append(svc.trackEvents, *evt)
		}
		return nil
	}
	r := New(
		&reasoningWaitRunner{},
		WithAppName("demo"),
		WithSessionService(svc),
		WithReasoningContentEnabled(true),
		WithFlushInterval(time.Millisecond),
		WithMessagesSnapshotFollowEnabled(true),
		WithMessagesSnapshotFollowMaxDuration(20*time.Millisecond),
	).(*runner)
	runInput := &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	}
	runStream, err := r.Run(context.Background(), runInput)
	require.NoError(t, err)
	waitForAGUIEventType(t, runStream, (*aguievents.ReasoningMessageContentEvent)(nil))
	err = r.Cancel(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	waitForAGUIStreamClose(t, runStream)
	snapshotStream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "snapshot",
	})
	require.NoError(t, err)
	snapshotEvents := collectAGUIEvents(t, snapshotStream)
	require.Len(t, snapshotEvents, 3)
	snapshot, ok := snapshotEvents[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.NoError(t, snapshot.Validate())
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), snapshotEvents[2])
}

func TestMessagesSnapshotFollowReceivesPeriodicFlushedContent(t *testing.T) {
	underlying := &streamingWaitRunner{
		started: make(chan struct{}),
		events:  make(chan *event.Event, 1),
	}
	r := New(
		underlying,
		WithAppName("demo"),
		WithSessionService(inmemory.NewSessionService()),
		WithFlushInterval(10*time.Millisecond),
		WithMessagesSnapshotFollowEnabled(true),
		WithMessagesSnapshotFollowMaxDuration(time.Second),
		WithTrackPersistenceTimeout(200*time.Millisecond),
	).(*runner)
	runStream, err := r.Run(context.Background(), &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	waitForAGUIEventType(t, runStream, (*aguievents.RunStartedEvent)(nil))
	select {
	case <-underlying.started:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for runner start")
	}
	runDone := make(chan struct{})
	go func() {
		for range runStream {
		}
		close(runDone)
	}()
	defer func() {
		close(underlying.events)
		<-runDone
	}()
	snapshotCtx, cancelSnapshot := context.WithCancel(context.Background())
	defer cancelSnapshot()
	snapshotStream, err := r.MessagesSnapshot(snapshotCtx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "snapshot",
	})
	require.NoError(t, err)
	waitForAGUIEventType(t, snapshotStream, (*aguievents.MessagesSnapshotEvent)(nil))
	underlying.events <- &event.Event{Response: &model.Response{
		ID:        "assistant-1",
		Object:    model.ObjectTypeChatCompletionChunk,
		IsPartial: true,
		Choices: []model.Choice{{
			Delta: model.Message{
				Role:    model.RoleAssistant,
				Content: "hello",
			},
		}},
	}}
	content := waitForTextMessageContent(t, snapshotStream)
	require.Equal(t, "assistant-1", content.MessageID)
	require.Equal(t, "hello", content.Delta)
}

func TestMessagesSnapshotFollowReceivesPeriodicFlushedContentForToolRun(t *testing.T) {
	ctx := context.Background()
	sessionService := inmemory.NewSessionService()
	key := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
	sess, err := sessionService.CreateSession(ctx, key, session.StateMap{})
	require.NoError(t, err)
	seedEvents := []session.TrackEvent{
		newUserMessageTrackEvent(t, "user-1", "use the tool"),
		newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-0", aguievents.WithRole("assistant"))),
		newTrackEvent(t, aguievents.NewToolCallStartEvent("call-1", "calc", aguievents.WithParentMessageID("assistant-0"))),
		newTrackEvent(t, aguievents.NewToolCallArgsEvent("call-1", "{}")),
		newTrackEvent(t, aguievents.NewToolCallEndEvent("call-1")),
		newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-0")),
	}
	for _, evt := range seedEvents {
		trackEvent := evt
		require.NoError(t, sessionService.AppendTrackEvent(ctx, sess, &trackEvent))
	}
	underlying := &streamingWaitRunner{
		started: make(chan struct{}),
		events:  make(chan *event.Event, 1),
	}
	r := New(
		underlying,
		WithAppName("demo"),
		WithSessionService(sessionService),
		WithFlushInterval(10*time.Millisecond),
		WithMessagesSnapshotFollowEnabled(true),
		WithMessagesSnapshotFollowMaxDuration(time.Second),
		WithTrackPersistenceTimeout(200*time.Millisecond),
	).(*runner)
	runStream, err := r.Run(ctx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "run",
		Messages: []types.Message{{
			ID:         "tool-msg-1",
			Role:       types.RoleTool,
			Content:    "result",
			Name:       "calc",
			ToolCallID: "call-1",
		}},
	})
	require.NoError(t, err)
	waitForAGUIEventType(t, runStream, (*aguievents.RunStartedEvent)(nil))
	waitForAGUIEventType(t, runStream, (*aguievents.ToolCallResultEvent)(nil))
	select {
	case <-underlying.started:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for runner start")
	}
	runDone := make(chan struct{})
	go func() {
		for range runStream {
		}
		close(runDone)
	}()
	defer func() {
		close(underlying.events)
		<-runDone
	}()
	snapshotCtx, cancelSnapshot := context.WithCancel(ctx)
	defer cancelSnapshot()
	snapshotStream, err := r.MessagesSnapshot(snapshotCtx, &adapter.RunAgentInput{
		ThreadID: "thread",
		RunID:    "snapshot",
	})
	require.NoError(t, err)
	waitForAGUIEventType(t, snapshotStream, (*aguievents.MessagesSnapshotEvent)(nil))
	underlying.events <- &event.Event{Response: &model.Response{
		ID:        "assistant-1",
		Object:    model.ObjectTypeChatCompletionChunk,
		IsPartial: true,
		Choices: []model.Choice{{
			Delta: model.Message{
				Role:    model.RoleAssistant,
				Content: "hello",
			},
		}},
	}}
	content := waitForTextMessageContent(t, snapshotStream)
	require.Equal(t, "assistant-1", content.MessageID)
	require.Equal(t, "hello", content.Delta)
}

func TestMessagesSnapshotEmptyTrack(t *testing.T) {
	svc := &testSessionService{}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 2)
	require.IsType(t, (*aguievents.RunErrorEvent)(nil), collected[1])
}

func TestMessagesSnapshotGetSessionError(t *testing.T) {
	svc := &testSessionService{getErr: errors.New("boom")}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 2)
	require.IsType(t, (*aguievents.RunErrorEvent)(nil), collected[1])
}

func TestMessagesSnapshotUserIDResolverError(t *testing.T) {
	svc := &testSessionService{trackEvents: []session.TrackEvent{newUserMessageTrackEvent(t, "user-1", "hi")}}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	userIDResolver := func(context.Context, *adapter.RunAgentInput) (string, error) {
		return "", errors.New("boom")
	}
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    userIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.Error(t, err)
	assert.Nil(t, stream)
	assert.Contains(t, err.Error(), "resolve user ID")
}

func TestMessagesSnapshotRecoversUserIDResolverPanic(t *testing.T) {
	svc := &testSessionService{trackEvents: []session.TrackEvent{newUserMessageTrackEvent(t, "user-1", "hi")}}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner: noopBaseRunner{},
		userIDResolver: func(context.Context, *adapter.RunAgentInput) (string, error) {
			panic("bad forwarded props")
		},
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	require.Error(t, err)
	assert.Nil(t, stream)
	assert.Equal(t, "messages snapshot internal error", err.Error())
	// The panic payload may carry request internals and must stay out of the
	// error returned to HTTP clients.
	assert.NotContains(t, err.Error(), "bad forwarded props")
}

func TestMessagesSnapshotAppNameResolverError(t *testing.T) {
	svc := &testSessionService{}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner: noopBaseRunner{},
		appNameResolver: func(context.Context, *adapter.RunAgentInput) (string, error) {
			return "", errors.New("boom")
		},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		tracker:           tracker,
	}
	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "run"},
	)
	assert.Nil(t, stream)
	assert.ErrorContains(t, err, "resolve app name")
}

func TestMessagesSnapshotRunAgentInputHookError(t *testing.T) {
	svc := &testSessionService{}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:         noopBaseRunner{},
		appName:        "demo",
		tracker:        tracker,
		userIDResolver: NewOptions().UserIDResolver,
		runAgentInputHook: func(context.Context, *adapter.RunAgentInput) (*adapter.RunAgentInput, error) {
			return nil, errors.New("hook fail")
		},
	}

	ch, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	assert.Nil(t, ch)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "run input hook")
}

func TestMessagesSnapshotWithoutUserBoundaryReturnsEmptySnapshot(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("user-1", "hello")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Empty(t, snapshot.Messages)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
}

func TestMessagesSnapshotTrimsOrphanPrefixToUserBoundary(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("old-assistant", "orphan")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("old-assistant")),
			newUserMessageTrackEvent(t, "user-1", "hi"),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "hello")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-1")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 2)
	assert.Equal(t, types.RoleUser, snapshot.Messages[0].Role)
	assert.Equal(t, "user-1", snapshot.Messages[0].ID)
	assert.Equal(t, types.RoleAssistant, snapshot.Messages[1].Role)
	content, ok := snapshot.Messages[1].ContentString()
	require.True(t, ok)
	assert.Equal(t, "hello", content)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
}

func TestMessagesSnapshotFollowSkipsUnsafeInitialWindow(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("assistant-1", "orphan"), base),
		},
	}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("assistant-1", "tail"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(2*time.Millisecond)),
		},
	}
	tracker := &sequenceTracker{first: initial, second: follow}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tracker,
		flushInterval:                     time.Millisecond,
		timeout:                           20 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 20 * time.Millisecond,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Empty(t, snapshot.Messages)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
	tracker.mu.Lock()
	calls := tracker.calls
	tracker.mu.Unlock()
	require.Equal(t, 1, calls)
}

func TestTrimTrackEventsToHistoryStartAcceptsLegacyTextUserStart(t *testing.T) {
	events := []session.TrackEvent{
		newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "orphan")),
		newTrackEvent(t, aguievents.NewTextMessageStartEvent("user-1", aguievents.WithRole("user"))),
		newTrackEvent(t, aguievents.NewTextMessageContentEvent("user-1", "hello")),
		newTrackEvent(t, aguievents.NewTextMessageEndEvent("user-1")),
	}
	trimmed, safeForFollow := trimTrackEventsToHistoryStart(events)
	require.True(t, safeForFollow)
	require.Equal(t, events[1:], trimmed)
}

func TestTrimTrackEventsToHistoryStartUsesCustomUserMessage(t *testing.T) {
	events := []session.TrackEvent{
		{Track: track.TrackAGUI, Payload: []byte("{")},
		newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "orphan")),
		newUserMessageTrackEvent(t, "user-1", "hello"),
		newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-2", aguievents.WithRole("assistant"))),
	}
	trimmed, safeForFollow := trimTrackEventsToHistoryStart(events)
	require.True(t, safeForFollow)
	require.Len(t, trimmed, 2)
	require.Equal(t, events[2:], trimmed)
}

func TestTrimTrackEventsToHistoryStartKeepsEmptyWindowSafe(t *testing.T) {
	trimmed, safeForFollow := trimTrackEventsToHistoryStart(nil)
	require.True(t, safeForFollow)
	require.Nil(t, trimmed)
}

func TestIsUserMessageTrackEventRejectsEmptyPayload(t *testing.T) {
	require.False(t, isUserMessageTrackEvent(session.TrackEvent{}))
}

func TestMessagesSnapshotReduceErrorEmitsSnapshotThenError(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hello"),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("user-1", "!")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:            noopBaseRunner{},
		userIDResolver:    NewOptions().UserIDResolver,
		runAgentInputHook: NewOptions().RunAgentInputHook,
		appName:           "demo",
		tracker:           tracker,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 1)
	require.NotNil(t, snapshot.Messages[0].Content)
	content, ok := snapshot.Messages[0].ContentString()
	require.True(t, ok)
	require.Equal(t, "hello", content)
	errEvt, ok := collected[2].(*aguievents.RunErrorEvent)
	require.True(t, ok)
	assert.Contains(t, errEvt.Message, "reduce track events")
}

func TestMessagesSnapshotBestEffortSkipsReduceError(t *testing.T) {
	svc := &testSessionService{
		trackEvents: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hello"),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("user-1", "!")),
			newTrackEvent(t, aguievents.NewTextMessageStartEvent("assistant-1", aguievents.WithRole("assistant"))),
			newTrackEvent(t, aguievents.NewTextMessageContentEvent("assistant-1", "after")),
			newTrackEvent(t, aguievents.NewTextMessageEndEvent("assistant-1")),
		},
	}
	tracker, err := track.New(svc)
	require.NoError(t, err)
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tracker,
		messagesSnapshotBestEffortEnabled: true,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 2)
	userContent, ok := snapshot.Messages[0].ContentString()
	require.True(t, ok)
	assert.Equal(t, "hello", userContent)
	assistantContent, ok := snapshot.Messages[1].ContentString()
	require.True(t, ok)
	assert.Equal(t, "after", assistantContent)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
}

func TestMessagesSnapshotFollowUntilTerminalEvent(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
		},
	}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewCustomEvent("node.progress", aguievents.WithValue(map[string]any{"p": 1})),
				base.Add(3*time.Millisecond)),
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(4*time.Millisecond)),
		},
	}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           &sequenceTracker{first: initial, second: follow},
		flushInterval:                     5 * time.Millisecond,
		timeout:                           100 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 100 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"},
	)
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 4)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
	require.IsType(t, (*aguievents.CustomEvent)(nil), collected[2])
	finished, ok := collected[3].(*aguievents.RunFinishedEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", finished.RunID())
}

func TestMessagesSnapshotFollowContinuesOpenReasoningFromSnapshot(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewReasoningMessageStartEvent("reasoning-msg-1", "reasoning"), base),
		},
	}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewReasoningMessageContentEvent("reasoning-msg-1", "thinking"),
				base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewReasoningMessageEndEvent("reasoning-msg-1"), base.Add(2*time.Millisecond)),
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(3*time.Millisecond)),
		},
	}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           &sequenceTracker{first: initial, second: follow},
		flushInterval:                     time.Millisecond,
		timeout:                           100 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 100 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(
		context.Background(),
		&adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"},
	)
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 5)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 2)
	assert.Equal(t, "reasoning-msg-1", snapshot.Messages[1].ID)
	assert.Equal(t, types.RoleReasoning, snapshot.Messages[1].Role)
	content, ok := snapshot.Messages[1].ContentString()
	require.True(t, ok)
	assert.Equal(t, "", content)
	require.IsType(t, (*aguievents.ReasoningMessageContentEvent)(nil), collected[2])
	require.IsType(t, (*aguievents.ReasoningMessageEndEvent)(nil), collected[3])
	finished, ok := collected[4].(*aguievents.RunFinishedEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", finished.RunID())
}

func TestMessagesSnapshotFollowInterleavedReasoningAcrossRunners(t *testing.T) {
	svc := inmemory.NewSessionService()
	defer svc.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	key := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
	chunks := make(chan *event.Event, 4)
	owner := New(&streamingWaitRunner{started: make(chan struct{}), events: chunks},
		WithAppName(key.AppName), WithSessionService(svc), WithReasoningContentEnabled(true),
		WithFlushInterval(0), WithAggregationOption(aggregator.WithInterleavedReasoning(true)),
	).(*runner)
	client, disconnect := eventstream.WithConsumer(ctx)
	live, err := owner.Run(client, &adapter.RunAgentInput{
		ThreadID: key.SessionID, RunID: "owner",
		Messages: []types.Message{{ID: "user-1", Role: types.RoleUser, Content: "hi"}},
	})
	require.NoError(t, err)
	closeInput := sync.OnceFunc(func() { close(chunks) })
	defer waitForAGUIStreamClose(t, live)
	defer closeInput()
	defer disconnect()

	send := func(id, text string) {
		chunks <- &event.Event{Response: &model.Response{
			ID: id, Object: model.ObjectTypeChatCompletionChunk, IsPartial: true,
			Choices: []model.Choice{{Delta: model.Message{Role: model.RoleAssistant, ReasoningContent: text}}},
		}}
	}
	// Each live delta has already reached the tracker. Flush with both messages still open.
	for _, part := range []reasoningFragment{{"a", "a1"}, {"b", "b1"}, {"a", "a2"}, {"b", "b2"}} {
		send(part.messageID, part.text)
		waitForAGUIEventType(t, live, (*aguievents.ReasoningMessageContentEvent)(nil))
	}
	require.NoError(t, owner.flushTrack(ctx, key))
	disconnect()

	reader := New(noopBaseRunner{}, WithAppName(key.AppName), WithSessionService(svc),
		WithMessagesSnapshotFollowEnabled(true), WithFlushInterval(time.Millisecond),
		WithMessagesSnapshotFollowMaxDuration(time.Second),
	).(MessagesSnapshotter)
	snapshot := func(runID, wantA, wantB string) <-chan aguievents.Event {
		t.Helper()
		stream, err := reader.MessagesSnapshot(ctx, &adapter.RunAgentInput{ThreadID: key.SessionID, RunID: runID})
		require.NoError(t, err)
		require.IsType(t, (*aguievents.RunStartedEvent)(nil), nextAGUIEvent(t, stream))
		snap, ok := nextAGUIEvent(t, stream).(*aguievents.MessagesSnapshotEvent)
		require.True(t, ok)
		require.NoError(t, snap.Validate())
		require.Len(t, snap.Messages, 3)
		require.Equal(t, "user-1", snap.Messages[0].ID)
		for i, want := range []reasoningFragment{{"reasoning-a", wantA}, {"reasoning-b", wantB}} {
			msg := snap.Messages[i+1]
			require.Equal(t, types.RoleReasoning, msg.Role)
			text, ok := msg.ContentString()
			require.True(t, ok)
			require.Equal(t, want, reasoningFragment{msg.ID, text})
		}
		return stream
	}
	follow := snapshot("resume", "a1a2", "b1b2")

	// Continue the same messages only after the second runner has delivered the snapshot.
	send("b", "b3")
	send("a", "a3")
	send("b", "b4")
	chunks <- &event.Event{Response: &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true}}
	closeInput()

	// The last b delta follows a3. Only the new batch should reach the reconnected client.
	var got []reasoningFragment
	rest := collectEvents(t, follow)
	for _, evt := range rest {
		if delta, ok := evt.(*aguievents.ReasoningMessageContentEvent); ok {
			got = append(got, reasoningFragment{delta.MessageID, delta.Delta})
		}
	}
	require.Equal(t, []reasoningFragment{{"reasoning-a", "a3"}, {"reasoning-b", "b3b4"}}, got)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), rest[len(rest)-1])
	require.Equal(t, "resume", rest[len(rest)-1].RunID())

	replay := collectEvents(t, snapshot("replay", "a1a2a3", "b1b2b3b4"))
	require.Len(t, replay, 1)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), replay[0])
	require.Equal(t, "replay", replay[0].RunID())
}

func TestTrackEndsWithTerminalRunEvent(t *testing.T) {
	base := time.Now().Add(-time.Second)
	nonTerminal := newTrackEventAt(t, aguievents.NewCustomEvent("node.progress", aguievents.WithValue(map[string]any{"p": 1})), base)
	finished := newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "run"), base.Add(time.Millisecond))
	runErr := newTrackEventAt(t, aguievents.NewRunErrorEvent("boom"), base.Add(2*time.Millisecond))

	require.False(t, trackEndsWithTerminalRunEvent(nil))
	require.False(t, trackEndsWithTerminalRunEvent([]session.TrackEvent{}))
	require.False(t, trackEndsWithTerminalRunEvent([]session.TrackEvent{{Track: track.TrackAGUI, Timestamp: base}}))
	require.False(t, trackEndsWithTerminalRunEvent([]session.TrackEvent{{Track: track.TrackAGUI, Payload: []byte("{"), Timestamp: base}}))
	require.False(t, trackEndsWithTerminalRunEvent([]session.TrackEvent{finished, nonTerminal}))
	require.True(t, trackEndsWithTerminalRunEvent([]session.TrackEvent{nonTerminal, finished}))
	require.True(t, trackEndsWithTerminalRunEvent([]session.TrackEvent{nonTerminal, runErr}))
}

func TestMessagesSnapshotFollowSkipsWhenInitialAlreadyTerminal(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(3*time.Millisecond)),
		},
	}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewCustomEvent("node.progress", aguievents.WithValue(map[string]any{"p": 1})),
				base.Add(4*time.Millisecond)),
		},
	}
	tr := &sequenceTracker{first: initial, second: follow}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tr,
		flushInterval:                     time.Millisecond,
		timeout:                           50 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 50 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])

	tr.mu.Lock()
	calls := tr.calls
	tr.mu.Unlock()
	require.Equal(t, 1, calls)
}

func TestMessagesSnapshotFollowSkipsWhenInitialTrackEmpty(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{Track: track.TrackAGUI}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base),
		},
	}
	tr := &sequenceTracker{first: initial, second: follow}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tr,
		flushInterval:                     time.Millisecond,
		timeout:                           50 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 50 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Empty(t, snapshot.Messages)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])

	tr.mu.Lock()
	calls := tr.calls
	tr.mu.Unlock()
	require.Equal(t, 1, calls)
}

func TestMessagesSnapshotFollowStartsFromEmptyTrackWhenRunIsActive(t *testing.T) {
	base := time.Now().Add(-time.Second)
	key := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
	initial := &session.TrackEvents{Track: track.TrackAGUI}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewCustomEvent("node.progress", aguievents.WithValue(map[string]any{"p": 1})), base),
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(time.Millisecond)),
		},
	}
	tr := &sequenceTracker{first: initial, second: follow}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tr,
		running:                           map[session.Key]*sessionContext{key: {}},
		flushInterval:                     time.Millisecond,
		timeout:                           50 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 50 * time.Millisecond,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 4)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Empty(t, snapshot.Messages)
	require.IsType(t, (*aguievents.CustomEvent)(nil), collected[2])
	finished, ok := collected[3].(*aguievents.RunFinishedEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", finished.RunID())
	tr.mu.Lock()
	calls := tr.calls
	tr.mu.Unlock()
	require.Equal(t, 2, calls)
}

func TestMessagesSnapshotFollowAcrossRunnersAfterOwnerRunStarted(t *testing.T) {
	tests := []struct {
		name         string
		seedHistory  bool
		input        types.Message
		wantMessages int
	}{
		{
			name:         "empty history with user input",
			input:        types.Message{ID: "new-user", Role: types.RoleUser, Content: "new"},
			wantMessages: 1,
		},
		{
			name:         "previous terminal history with user input",
			seedHistory:  true,
			input:        types.Message{ID: "new-user", Role: types.RoleUser, Content: "new"},
			wantMessages: 2,
		},
		{
			name:        "previous terminal history with tool input",
			seedHistory: true,
			input: types.Message{
				ID: "tool-result", Role: types.RoleTool, Content: "result", ToolCallID: "tool-call",
			},
			wantMessages: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			svc := newFollowObservingSessionService()
			if tt.seedHistory {
				key := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
				sess, err := svc.CreateSession(ctx, key, session.StateMap{})
				require.NoError(t, err)
				base := time.Now().Add(-time.Hour)
				seed := []session.TrackEvent{
					newUserMessageTrackEventAt(t, "old-user", "old", base),
					newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "old-run"), base.Add(time.Millisecond)),
				}
				for i := range seed {
					require.NoError(t, svc.AppendTrackEvent(ctx, sess, &seed[i]))
				}
			}

			agentEvents := make(chan *event.Event)
			owner := New(
				&streamingWaitRunner{started: make(chan struct{}), events: agentEvents},
				WithAppName("demo"),
				WithSessionService(svc),
				WithFlushInterval(time.Hour),
				WithMessagesSnapshotFollowEnabled(true),
			).(*runner)
			ownerStream, err := owner.Run(ctx, &adapter.RunAgentInput{
				ThreadID: "thread",
				RunID:    "owner-run",
				Messages: []types.Message{tt.input},
			})
			require.NoError(t, err)
			ownerStarted, ok := nextAGUIEvent(t, ownerStream).(*aguievents.RunStartedEvent)
			require.True(t, ok)
			require.Equal(t, "owner-run", ownerStarted.RunID())
			ownerRest := make(chan []aguievents.Event, 1)
			go func() {
				var rest []aguievents.Event
				for evt := range ownerStream {
					rest = append(rest, evt)
				}
				ownerRest <- rest
			}()

			follower := New(
				noopBaseRunner{},
				WithAppName("demo"),
				WithSessionService(svc),
				WithFlushInterval(time.Millisecond),
				WithMessagesSnapshotFollowEnabled(true),
				WithMessagesSnapshotFollowMaxDuration(time.Second),
			).(*runner)
			followStream, err := follower.MessagesSnapshot(ctx, &adapter.RunAgentInput{
				ThreadID: "thread",
				RunID:    "follow-run",
			})
			require.NoError(t, err)
			require.IsType(t, (*aguievents.RunStartedEvent)(nil), nextAGUIEvent(t, followStream))
			snapshot, ok := nextAGUIEvent(t, followStream).(*aguievents.MessagesSnapshotEvent)
			require.True(t, ok)
			require.Len(t, snapshot.Messages, tt.wantMessages)

			select {
			case <-svc.followPolled:
			case <-time.After(time.Second):
				require.FailNow(t, "timeout waiting for cross-runner history follow")
			}

			go func() {
				agentEvents <- &event.Event{Response: &model.Response{
					Object: model.ObjectTypeRunnerCompletion,
					Done:   true,
				}}
				close(agentEvents)
			}()
			select {
			case <-ownerRest:
			case <-time.After(time.Second):
				require.FailNow(t, "timeout waiting for owner stream to finish")
			}
			followed := collectEvents(t, followStream)
			require.NotEmpty(t, followed)
			var followedOwnerStarted int
			for _, evt := range followed {
				if started, ok := evt.(*aguievents.RunStartedEvent); ok && started.RunID() == "owner-run" {
					followedOwnerStarted++
				}
			}
			require.Zero(t, followedOwnerStarted)
			persisted, err := svc.GetTrackEvents(ctx,
				session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}, track.TrackAGUI)
			require.NoError(t, err)
			persistedOwnerStarted := 0
			for _, trackEvent := range persisted.Events {
				evt, decodeErr := aguievents.EventFromJSON(trackEvent.Payload)
				if decodeErr == nil && evt.Type() == aguievents.EventTypeRunStarted && evt.RunID() == "owner-run" {
					persistedOwnerStarted++
				}
			}
			require.Equal(t, 1, persistedOwnerStarted)
			finished, ok := followed[len(followed)-1].(*aguievents.RunFinishedEvent)
			require.True(t, ok)
			require.Equal(t, "follow-run", finished.RunID())
		})
	}
}

func TestMessagesSnapshotFollowSkipsEmptyActiveRunWhenFlushDisabled(t *testing.T) {
	base := time.Now().Add(-time.Second)
	key := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
	initial := &session.TrackEvents{Track: track.TrackAGUI}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewCustomEvent("node.progress", aguievents.WithValue(map[string]any{"p": 1})), base),
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(time.Millisecond)),
		},
	}
	tr := &sequenceTracker{first: initial, second: follow}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tr,
		running:                           map[session.Key]*sessionContext{key: {}},
		flushInterval:                     0,
		timeout:                           50 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 50 * time.Millisecond,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Empty(t, snapshot.Messages)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
	tr.mu.Lock()
	calls := tr.calls
	tr.mu.Unlock()
	require.Equal(t, 1, calls)
}

func TestMessagesSnapshotFollowSkipsNonTerminalHistoryWhenFlushDisabled(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
		},
	}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewCustomEvent("node.progress", aguievents.WithValue(map[string]any{"p": 1})),
				base.Add(3*time.Millisecond)),
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(4*time.Millisecond)),
		},
	}
	tr := &sequenceTracker{first: initial, second: follow}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tr,
		flushInterval:                     0,
		timeout:                           time.Second,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: time.Second,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	snapshot, ok := collected[1].(*aguievents.MessagesSnapshotEvent)
	require.True(t, ok)
	require.Len(t, snapshot.Messages, 2)
	require.IsType(t, (*aguievents.RunFinishedEvent)(nil), collected[2])
	tr.mu.Lock()
	calls := tr.calls
	tr.mu.Unlock()
	require.Equal(t, 1, calls)
}

func TestMessagesSnapshotFollowEmitsRunErrorOnTerminalErrorEvent(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
		},
	}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewCustomEvent("node.progress", aguievents.WithValue(map[string]any{"p": 1})),
				base.Add(3*time.Millisecond)),
			newTrackEventAt(t, aguievents.NewRunErrorEvent("boom"), base.Add(4*time.Millisecond)),
		},
	}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           &sequenceTracker{first: initial, second: follow},
		flushInterval:                     time.Millisecond,
		timeout:                           100 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 100 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 4)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
	require.IsType(t, (*aguievents.CustomEvent)(nil), collected[2])
	errEvt, ok := collected[3].(*aguievents.RunErrorEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", errEvt.RunID())
	require.Equal(t, "boom", errEvt.Message)
}

func TestMessagesSnapshotFollowEmitsRunErrorOnFollowGetEventsError(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
		},
	}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           &errorAfterFirstTracker{first: initial, err: errors.New("boom")},
		flushInterval:                     time.Millisecond,
		timeout:                           100 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 100 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
	errEvt, ok := collected[2].(*aguievents.RunErrorEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", errEvt.RunID())
	require.Contains(t, errEvt.Message, "follow track events: boom")
}

func TestMessagesSnapshotFollowTreatsEmptyTrackAsNoUpdate(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
		},
	}
	terminal := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(3*time.Millisecond)),
		},
	}
	tracker := &emptyTrackThenTerminalTracker{initial: initial, terminal: terminal}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           tracker,
		flushInterval:                     time.Millisecond,
		timeout:                           100 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 100 * time.Millisecond,
	}
	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)
	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
	finished, ok := collected[2].(*aguievents.RunFinishedEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", finished.RunID())
	tracker.mu.Lock()
	calls := tracker.calls
	tracker.mu.Unlock()
	require.GreaterOrEqual(t, calls, 3)
}

func TestMessagesSnapshotFollowEmitsTimeoutWhenNoTerminalEvent(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
		},
	}
	empty := &session.TrackEvents{Track: track.TrackAGUI}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           &sequenceTracker{first: initial, second: empty},
		flushInterval:                     time.Millisecond,
		timeout:                           0,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 10 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
	errEvt, ok := collected[2].(*aguievents.RunErrorEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", errEvt.RunID())
	require.Equal(t, "messages snapshot follow timeout", errEvt.Message)
}

func TestMessagesSnapshotFollowSkipsInvalidAndNonIncrementalTrackEvents(t *testing.T) {
	base := time.Now().Add(-time.Second)
	initial := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEventAt(t, "user-1", "hi", base.Add(-time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageStartEvent("msg-1", aguievents.WithRole("assistant")), base),
			newTrackEventAt(t, aguievents.NewTextMessageContentEvent("msg-1", "hello"), base.Add(time.Millisecond)),
			newTrackEventAt(t, aguievents.NewTextMessageEndEvent("msg-1"), base.Add(2*time.Millisecond)),
		},
	}
	follow := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			// Same timestamp as the initial cursor should be ignored.
			{Track: track.TrackAGUI, Payload: []byte(`{"type":"CUSTOM","name":"ignored"}`), Timestamp: base.Add(2 * time.Millisecond)},
			// Invalid JSON should be skipped.
			{Track: track.TrackAGUI, Payload: []byte("{"), Timestamp: base.Add(3 * time.Millisecond)},
			// Empty payload should be skipped.
			{Track: track.TrackAGUI, Payload: nil, Timestamp: base.Add(4 * time.Millisecond)},
			newTrackEventAt(t, aguievents.NewRunFinishedEvent("thread", "real-run"), base.Add(5*time.Millisecond)),
		},
	}
	r := &runner{
		runner:                            noopBaseRunner{},
		userIDResolver:                    NewOptions().UserIDResolver,
		runAgentInputHook:                 NewOptions().RunAgentInputHook,
		appName:                           "demo",
		tracker:                           &sequenceTracker{first: initial, second: follow},
		flushInterval:                     time.Millisecond,
		timeout:                           100 * time.Millisecond,
		messagesSnapshotFollowEnabled:     true,
		messagesSnapshotFollowMaxDuration: 100 * time.Millisecond,
	}

	stream, err := r.MessagesSnapshot(context.Background(), &adapter.RunAgentInput{ThreadID: "thread", RunID: "req-run"})
	require.NoError(t, err)

	collected := collectAGUIEvents(t, stream)
	require.Len(t, collected, 3)
	require.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	require.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
	finished, ok := collected[2].(*aguievents.RunFinishedEvent)
	require.True(t, ok)
	require.Equal(t, "req-run", finished.RunID())
}

func collectAGUIEvents(t *testing.T, ch <-chan aguievents.Event) []aguievents.Event {
	t.Helper()
	var events []aguievents.Event
	for evt := range ch {
		events = append(events, evt)
	}
	return events
}

func nextAGUIEvent(t *testing.T, ch <-chan aguievents.Event) aguievents.Event {
	t.Helper()
	select {
	case evt, ok := <-ch:
		require.True(t, ok)
		return evt
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for AG-UI event")
		return nil
	}
}

func withSnapshotRawEvent(
	event aguievents.Event,
	raw any,
) aguievents.Event {
	event.GetBaseEvent().RawEvent = raw
	return event
}

func withSnapshotTimestamp(event aguievents.Event, timestamp time.Time) aguievents.Event {
	event.GetBaseEvent().SetTimestamp(timestamp.UnixMilli())
	return event
}

func assertSnapshotSourceMetadata(
	t *testing.T,
	want source.Metadata,
	got source.Metadata,
) {
	t.Helper()
	assert.Equal(t, want.EventID, got.EventID)
	assert.Equal(t, want.Author, got.Author)
	assert.Equal(t, want.InvocationID, got.InvocationID)
	assert.Equal(t, want.ParentInvocationID, got.ParentInvocationID)
	assert.Equal(t, want.Branch, got.Branch)
}

func assertSnapshotMetadataTimestamp(
	t *testing.T,
	got source.Metadata,
	wantTimestamp time.Time,
) {
	t.Helper()
	require.NotNil(t, got.Timestamp)
	assert.Equal(t, wantTimestamp.UnixMilli(), *got.Timestamp)
}

func newTrackEvent(t *testing.T, evt aguievents.Event) session.TrackEvent {
	t.Helper()
	payload, err := evt.ToJSON()
	require.NoError(t, err)
	return session.TrackEvent{
		Track:     track.TrackAGUI,
		Payload:   append([]byte(nil), payload...),
		Timestamp: time.Now(),
	}
}

func newUserMessageTrackEvent(t *testing.T, id, content string) session.TrackEvent {
	t.Helper()
	user := types.Message{ID: id, Role: types.RoleUser, Content: content}
	return newTrackEvent(t, aguievents.NewCustomEvent(
		multimodal.CustomEventNameUserMessage,
		aguievents.WithValue(user),
	))
}

func newUserMessageTrackEventAt(t *testing.T, id, content string, ts time.Time) session.TrackEvent {
	t.Helper()
	user := types.Message{ID: id, Role: types.RoleUser, Content: content}
	return newTrackEventAt(t, aguievents.NewCustomEvent(
		multimodal.CustomEventNameUserMessage,
		aguievents.WithValue(user),
	), ts)
}

func newTrackEventAt(t *testing.T, evt aguievents.Event, ts time.Time) session.TrackEvent {
	t.Helper()
	payload, err := evt.ToJSON()
	require.NoError(t, err)
	return session.TrackEvent{
		Track:     track.TrackAGUI,
		Payload:   append([]byte(nil), payload...),
		Timestamp: ts,
	}
}

type noopBaseRunner struct{}

func (noopBaseRunner) Run(ctx context.Context, userID, sessionID string, message model.Message,
	runOpts ...agent.RunOption) (<-chan *event.Event, error) {
	ch := make(chan *event.Event)
	close(ch)
	return ch, nil
}

func (noopBaseRunner) Close() error { return nil }

type reasoningWaitRunner struct{}

func (reasoningWaitRunner) Run(ctx context.Context, userID, sessionID string, message model.Message,
	runOpts ...agent.RunOption) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 1)
	ch <- &event.Event{
		Response: &model.Response{
			ID:        "reasoning-msg-1",
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices: []model.Choice{{
				Delta: model.Message{
					Role:             model.RoleAssistant,
					ReasoningContent: "thinking",
				},
			}},
		},
	}
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (reasoningWaitRunner) Close() error { return nil }

type streamingWaitRunner struct {
	started chan struct{}
	events  chan *event.Event
}

func (r *streamingWaitRunner) Run(ctx context.Context, userID, sessionID string, message model.Message,
	runOpts ...agent.RunOption) (<-chan *event.Event, error) {
	close(r.started)
	return r.events, nil
}

func (r *streamingWaitRunner) Close() error { return nil }

func waitForAGUIEventType(t *testing.T, ch <-chan aguievents.Event, want any) {
	t.Helper()
	wantType := reflect.TypeOf(want)
	timeout := time.After(time.Second)
	for {
		select {
		case evt, ok := <-ch:
			require.True(t, ok)
			if reflect.TypeOf(evt) == wantType {
				return
			}
		case <-timeout:
			require.FailNow(t, "timeout waiting for AG-UI event")
		}
	}
}

func waitForTextMessageContent(t *testing.T, ch <-chan aguievents.Event) *aguievents.TextMessageContentEvent {
	t.Helper()
	timeout := time.After(time.Second)
	for {
		select {
		case evt, ok := <-ch:
			require.True(t, ok)
			if content, ok := evt.(*aguievents.TextMessageContentEvent); ok {
				return content
			}
		case <-timeout:
			require.FailNow(t, "timeout waiting for text message content")
		}
	}
}

func waitForAGUIStreamClose(t *testing.T, ch <-chan aguievents.Event) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		for range ch {
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "timeout waiting for AG-UI stream close")
	}
}

type sequenceTracker struct {
	mu     sync.Mutex
	calls  int
	first  *session.TrackEvents
	second *session.TrackEvents
}

func (s *sequenceTracker) AppendEvent(ctx context.Context, key session.Key, event aguievents.Event) error {
	return nil
}

func (s *sequenceTracker) GetEvents(ctx context.Context, key session.Key, opts ...session.Option) (*session.TrackEvents, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.calls == 1 {
		return s.first, nil
	}
	return s.second, nil
}

func (s *sequenceTracker) Flush(ctx context.Context, key session.Key) error {
	return nil
}

func (s *sequenceTracker) Close(ctx context.Context, key session.Key) error {
	return nil
}

type blockingTracker struct {
	unblock <-chan struct{}
	events  *session.TrackEvents
}

func (b *blockingTracker) AppendEvent(ctx context.Context, key session.Key, event aguievents.Event) error {
	return nil
}

func (b *blockingTracker) GetEvents(ctx context.Context, key session.Key, opts ...session.Option) (*session.TrackEvents, error) {
	<-b.unblock
	return b.events, nil
}

func (b *blockingTracker) Flush(ctx context.Context, key session.Key) error {
	return nil
}

func (b *blockingTracker) Close(ctx context.Context, key session.Key) error {
	return nil
}

type errorAfterFirstTracker struct {
	mu    sync.Mutex
	calls int
	first *session.TrackEvents
	err   error
}

func (t *errorAfterFirstTracker) AppendEvent(ctx context.Context, key session.Key, event aguievents.Event) error {
	return nil
}

func (t *errorAfterFirstTracker) GetEvents(ctx context.Context, key session.Key, opts ...session.Option) (*session.TrackEvents, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	if t.calls == 1 {
		return t.first, nil
	}
	return nil, t.err
}

func (t *errorAfterFirstTracker) Flush(ctx context.Context, key session.Key) error {
	return nil
}

func (t *errorAfterFirstTracker) Close(ctx context.Context, key session.Key) error {
	return nil
}

type emptyTrackThenTerminalTracker struct {
	mu       sync.Mutex
	calls    int
	initial  *session.TrackEvents
	terminal *session.TrackEvents
}

func (t *emptyTrackThenTerminalTracker) AppendEvent(ctx context.Context, key session.Key, event aguievents.Event) error {
	return nil
}

func (t *emptyTrackThenTerminalTracker) GetEvents(ctx context.Context, key session.Key, opts ...session.Option) (*session.TrackEvents, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	if t.calls == 1 {
		return t.initial, nil
	}
	if t.calls == 2 {
		return nil, fmt.Errorf("get track events: %w", session.ErrTracksEmpty)
	}
	return t.terminal, nil
}

func (t *emptyTrackThenTerminalTracker) Flush(ctx context.Context, key session.Key) error {
	return nil
}

func (t *emptyTrackThenTerminalTracker) Close(ctx context.Context, key session.Key) error {
	return nil
}

type testSessionService struct {
	trackEvents   []session.TrackEvent
	getErr        error
	returnNil     bool
	lastGetKey    session.Key
	appendTrackFn func(ctx context.Context, sess *session.Session,
		evt *session.TrackEvent, opts ...session.Option) error
}

type followObservingSessionService struct {
	*inmemory.SessionService
	mu            sync.Mutex
	getTrackCalls int
	followOnce    sync.Once
	followPolled  chan struct{}
}

func newFollowObservingSessionService() *followObservingSessionService {
	return &followObservingSessionService{
		SessionService: inmemory.NewSessionService(),
		followPolled:   make(chan struct{}),
	}
}

func (s *followObservingSessionService) GetTrackEvents(
	ctx context.Context,
	key session.Key,
	trackName session.Track,
	opts ...session.Option,
) (*session.TrackEvents, error) {
	s.mu.Lock()
	s.getTrackCalls++
	call := s.getTrackCalls
	s.mu.Unlock()
	if call >= 2 {
		s.followOnce.Do(func() {
			close(s.followPolled)
		})
	}
	return s.SessionService.GetTrackEvents(ctx, key, trackName, opts...)
}

func (s *testSessionService) CreateSession(ctx context.Context, key session.Key, state session.StateMap,
	opts ...session.Option) (*session.Session, error) {
	return nil, nil
}

func (s *testSessionService) GetSession(ctx context.Context, key session.Key,
	opts ...session.Option) (*session.Session, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.returnNil {
		return nil, nil
	}
	s.lastGetKey = key
	sess := &session.Session{AppName: key.AppName, UserID: key.UserID, ID: key.SessionID}
	if len(s.trackEvents) > 0 {
		sess.Tracks = map[session.Track]*session.TrackEvents{
			track.TrackAGUI: {
				Track:  track.TrackAGUI,
				Events: append([]session.TrackEvent(nil), s.trackEvents...),
			},
		}
	}
	return sess, nil
}

func (s *testSessionService) ListSessions(ctx context.Context, key session.UserKey,
	opts ...session.Option) ([]*session.Session, error) {
	return nil, nil
}

func (s *testSessionService) DeleteSession(ctx context.Context, key session.Key, opts ...session.Option) error {
	return nil
}

func (s *testSessionService) UpdateAppState(ctx context.Context, app string, state session.StateMap) error {
	return nil
}

func (s *testSessionService) DeleteAppState(ctx context.Context, app string, key string) error {
	return nil
}

func (s *testSessionService) ListAppStates(ctx context.Context, app string) (session.StateMap, error) {
	return nil, nil
}

func (s *testSessionService) UpdateUserState(ctx context.Context, key session.UserKey, state session.StateMap) error {
	return nil
}

func (s *testSessionService) ListUserStates(ctx context.Context, key session.UserKey) (session.StateMap, error) {
	return nil, nil
}

func (s *testSessionService) DeleteUserState(ctx context.Context, key session.UserKey, stateKey string) error {
	return nil
}

func (s *testSessionService) UpdateSessionState(ctx context.Context, key session.Key, state session.StateMap) error {
	return nil
}

func (s *testSessionService) AppendEvent(ctx context.Context, sess *session.Session, evt *event.Event,
	opts ...session.Option) error {
	return nil
}

func (s *testSessionService) AppendTrackEvent(ctx context.Context, sess *session.Session,
	evt *session.TrackEvent, opts ...session.Option) error {
	if s.appendTrackFn != nil {
		return s.appendTrackFn(ctx, sess, evt, opts...)
	}
	if evt != nil {
		s.trackEvents = append(s.trackEvents, *evt)
	}
	return nil
}

func (s *testSessionService) CreateSessionSummary(ctx context.Context, sess *session.Session, summary string,
	force bool) error {
	return nil
}

func (s *testSessionService) EnqueueSummaryJob(ctx context.Context, sess *session.Session, summary string,
	force bool) error {
	return nil
}

func (s *testSessionService) GetSessionSummaryText(ctx context.Context, sess *session.Session, opts ...session.SummaryOption) (string, bool) {
	return "", false
}

func (s *testSessionService) Close() error { return nil }

func TestMessagesSnapshotStopsWhenContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	r := &runner{}
	sessionKey := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
	input := &runInput{key: sessionKey, threadID: "thread", runID: "run"}
	events := make(chan aguievents.Event)

	r.messagesSnapshot(ctx, input, events)

	_, ok := <-events
	assert.False(t, ok)
}

func TestMessagesSnapshotStopsWhenCanceledWhileLoadingHistory(t *testing.T) {
	unblock := make(chan struct{})
	trackEvents := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hi"),
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{
		appName: "demo",
		tracker: &blockingTracker{unblock: unblock, events: trackEvents},
	}
	sessionKey := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
	input := &runInput{key: sessionKey, threadID: "thread", runID: "run"}
	events := make(chan aguievents.Event)
	first := make(chan aguievents.Event, 1)
	done := make(chan struct{})

	go func() {
		r.messagesSnapshot(ctx, input, events)
		close(done)
	}()

	go func() {
		first <- <-events
		cancel()
		close(unblock)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for messages snapshot to exit")
	}

	evt := <-first
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), evt)

	_, ok := <-events
	assert.False(t, ok)
}

func TestMessagesSnapshotDropsRunFinishedWhenChannelFullAndContextDone(t *testing.T) {
	unblock := make(chan struct{})
	close(unblock)
	trackEvents := &session.TrackEvents{
		Track: track.TrackAGUI,
		Events: []session.TrackEvent{
			newUserMessageTrackEvent(t, "user-1", "hi"),
		},
	}
	snapshotSeen := make(chan struct{})
	releaseFinish := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{
		appName: "demo",
		tracker: &blockingTracker{unblock: unblock, events: trackEvents},
		translateCallbacks: translator.NewCallbacks().RegisterAfterTranslate(
			func(ctx context.Context, evt aguievents.Event) (aguievents.Event, error) {
				switch evt.(type) {
				case *aguievents.MessagesSnapshotEvent:
					close(snapshotSeen)
				case *aguievents.RunFinishedEvent:
					<-releaseFinish
				}
				return evt, nil
			},
		),
	}
	sessionKey := session.Key{AppName: "demo", UserID: "user", SessionID: "thread"}
	input := &runInput{key: sessionKey, threadID: "thread", runID: "run"}
	events := make(chan aguievents.Event, 2)
	done := make(chan struct{})

	go func() {
		r.messagesSnapshot(ctx, input, events)
		close(done)
	}()

	select {
	case <-snapshotSeen:
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for snapshot event")
	}

	assert.Eventually(t, func() bool {
		return len(events) == 2
	}, time.Second, 10*time.Millisecond)

	cancel()
	close(releaseFinish)

	select {
	case <-done:
	case <-time.After(time.Second):
		assert.FailNow(t, "timeout waiting for messages snapshot to exit")
	}

	collected := collectAGUIEvents(t, events)
	require.Len(t, collected, 2)
	assert.IsType(t, (*aguievents.RunStartedEvent)(nil), collected[0])
	assert.IsType(t, (*aguievents.MessagesSnapshotEvent)(nil), collected[1])
}

// A history reader can merge deltas before returning them to the runner.
// Once the old suffix has been joined to a new event, checking the timestamp
// in the runner alone cannot recover the new delta.
type mergingHistoryReader struct {
	*inmemory.SessionService
	after      []time.Time
	counts     []int
	fullCounts []int
	exclusive  []bool
}

func (s *mergingHistoryReader) GetTrackEvents(
	ctx context.Context, key session.Key, name session.Track, opts ...session.Option,
) (*session.TrackEvents, error) {
	var options session.Options
	for _, opt := range opts {
		opt(&options)
	}
	s.after = append(s.after, options.EventTime)
	s.exclusive = append(s.exclusive, options.TrackEventTimeExclusive)
	batch, err := s.SessionService.GetTrackEvents(ctx, key, name, opts...)
	if err != nil {
		return nil, err
	}
	// A second query on the same context must not inherit the follow boundary.
	full, err := s.SessionService.GetTrackEvents(ctx, key, name)
	if err != nil {
		return nil, err
	}
	s.fullCounts = append(s.fullCounts, len(full.Events))
	s.counts = append(s.counts, len(batch.Events))
	if len(batch.Events) < 2 {
		return batch, nil
	}
	var text string
	for _, row := range batch.Events {
		e, err := aguievents.EventFromJSON(row.Payload)
		if err != nil {
			return nil, err
		}
		text += e.(*aguievents.ReasoningMessageContentEvent).Delta
	}
	last := batch.Events[len(batch.Events)-1]
	last.Payload, err = aguievents.NewReasoningMessageContentEvent("r", text).ToJSON()
	batch.Events = []session.TrackEvent{last}
	return batch, err
}

func TestMessagesSnapshotFollowExcludesBoundaryBeforeProjection(t *testing.T) {
	ctx := context.Background()
	svc := inmemory.NewSessionService()
	defer svc.Close()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "thread"}
	sess, err := svc.CreateSession(ctx, key, session.StateMap{})
	require.NoError(t, err)
	// A timestamp index without a time zone needs the original offset.
	base := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.FixedZone("UTC+8", 8*60*60))
	next := base.Add(time.Nanosecond)
	for _, row := range []session.TrackEvent{
		newTrackEventAt(t, aguievents.NewReasoningMessageContentEvent("r", "old"), base),
		newTrackEventAt(t, aguievents.NewReasoningMessageContentEvent("r", "new"), next),
	} {
		require.NoError(t, svc.AppendTrackEvent(ctx, sess, &row))
	}
	reader := &mergingHistoryReader{SessionService: svc}
	tracker, err := track.New(reader)
	require.NoError(t, err)
	r := &runner{tracker: tracker}
	out := make(chan aguievents.Event, 4)
	cursor := base
	for range 2 {
		require.True(t, r.handleMessagesSnapshotFollowTick(ctx, &runInput{key: key}, out, &cursor))
	}
	require.Equal(t, []time.Time{base, next}, reader.after)
	require.Equal(t, []int{1, 0}, reader.counts)
	require.Equal(t, []bool{true, true}, reader.exclusive)
	require.Equal(t, []int{2, 2}, reader.fullCounts)
	require.Len(t, out, 1)
	require.Equal(t, "new", (<-out).(*aguievents.ReasoningMessageContentEvent).Delta)
	// The follow read must not change the stored events or normal reads.
	batch, err := svc.GetTrackEvents(ctx, key, track.TrackAGUI, session.WithEventTime(base))
	require.NoError(t, err)
	require.Len(t, batch.Events, 2)
}

func TestMessagesSnapshotFollowKeepsTiedEventsInSamePoll(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	next := base.Add(time.Second)
	batch := &session.TrackEvents{Events: []session.TrackEvent{
		newTrackEventAt(t, aguievents.NewTextMessageContentEvent("m", "old"), base),
		newTrackEventAt(t, aguievents.NewTextMessageContentEvent("m", "a"), next),
		newTrackEventAt(t, aguievents.NewTextMessageContentEvent("m", "b"), next),
	}}
	// A third-party tracker may return both endpoints on each poll.
	r := &runner{tracker: &sequenceTracker{first: batch, second: batch}}
	out := make(chan aguievents.Event, 6)
	cursor := base
	for range 2 {
		require.True(t, r.handleMessagesSnapshotFollowTick(context.Background(), &runInput{}, out, &cursor))
	}
	require.Equal(t, next, cursor)
	require.Len(t, out, 2)
	require.Equal(t, "a", (<-out).(*aguievents.TextMessageContentEvent).Delta)
	require.Equal(t, "b", (<-out).(*aguievents.TextMessageContentEvent).Delta)

	batch.Events[0], batch.Events[2] = batch.Events[2], batch.Events[0]
	require.Equal(t, next, lastTrackTimestamp(batch))
}
