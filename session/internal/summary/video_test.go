//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summary

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func videoEvent(id string, msg model.Message) event.Event {
	e := event.New("turn", string(msg.Role))
	e.ID, e.FilterKey, e.Timestamp = id, "app", time.Unix(10, 0)
	e.Response = &model.Response{Choices: []model.Choice{{Message: msg}}}
	return *e
}

func TestVideoSummaryUsesCoveredEffectiveSources(t *testing.T) {
	user := model.NewUserMessage("v1, hidden and transient")
	user.AddVideoAssetID("v1")
	tool := model.NewToolMessage("render", "render", "log")
	tool.AddVideoAssetID("hidden")
	file := model.NewUserMessage("file")
	file.AddVideoFileID("file-1")
	tail := model.NewUserMessage("later")
	tail.AddVideoAssetID("later")
	// Equal timestamps force exact event-order selection, including when
	// the summary intentionally leaves the last event in the live tail.
	events := []event.Event{videoEvent("u", user), videoEvent("t", tool), videoEvent("f", file), videoEvent("later", tail)}
	end := session.NewSummaryBoundaryWithEventID("app", events[2].Timestamp, "f")
	prev := previousSummary{videoRefs: []session.VideoReference{{AssetID: "prior"}, {AssetID: "v1"}}}
	input := summaryInput{session: &session.Session{ID: "s:app", Events: events}, ctx: context.Background(), hasDelta: true}
	want := []session.VideoReference{{AssetID: "prior"}, {AssetID: "v1"}, {AssetID: "hidden"}, {FileID: "file-1"}}
	// Manual summaries consume stored events.
	got := input.result("s", "manual", end, prev)
	require.Equal(t, want, got.VideoRefs)
	view := &summaryview.View{SessionID: "s", FilterKey: "app", Bound: true}
	for _, e := range events {
		view.Items = append(view.Items, summaryview.Item{Message: e.Choices[0].Message, EffectiveEvent: e})
	}
	view.Items[1].Message = model.NewToolMessage("render", "render", "omitted")
	view.Items[1].Message.AddVideoAssetID("transient")
	// Even an identical selector on another event is not a match.
	view.Items[3].Message.AddVideoAssetID("hidden")
	input.ctx = summaryview.ContextWithView(context.Background(), view)
	got = input.result("s", "automatic", end, prev)
	require.Equal(t, []session.VideoReference{{AssetID: "prior"}, {AssetID: "v1"}, {FileID: "file-1"}}, got.VideoRefs)
	view.Bound = false
	input.ctx = summaryview.ContextWithView(context.Background(), view)
	require.Equal(t, prev.videoRefs, input.result("s", "unbound", end, prev).VideoRefs)
	view.Bound = true
	view.SessionID = "different"
	input.ctx = summaryview.ContextWithView(context.Background(), view)
	require.Equal(t, prev.videoRefs, input.result("s", "different", end, prev).VideoRefs)
	input.ctx = context.Background()
	end.LastEventID = "unknown"
	require.Equal(t, prev.videoRefs, input.result("s", "unknown", end, prev).VideoRefs)
	end.LastEventID = ""
	require.Equal(t, prev.videoRefs, input.result("s", "ambiguous timestamp", end, prev).VideoRefs)
}

func TestVideoSummaryRollsOnlyItsFilter(t *testing.T) {
	user := model.NewUserMessage("video")
	user.AddVideoAssetID("first")
	other := model.NewUserMessage("other")
	other.AddVideoAssetID("unrelated")
	base := &session.Session{ID: "s", Events: []event.Event{videoEvent("1", user), videoEvent("2", other)}}
	base.Events[1].FilterKey = "sibling"
	run := func(want ...session.VideoReference) {
		updated, err := SummarizeSession(context.Background(), &mockSummarizerWithTs{}, base, "app", false)
		require.NoError(t, err)
		require.True(t, updated)
		require.Equal(t, want, base.Summaries["app"].VideoRefs)
	}
	run(session.VideoReference{AssetID: "first"})
	next := model.NewToolMessage("id", "render", "ok")
	next.AddVideoAssetID("first")
	next.AddVideoAssetID("second")
	base.Events = append(base.Events, videoEvent("3", next))
	run(session.VideoReference{AssetID: "first"}, session.VideoReference{AssetID: "second"})
	updated, err := SummarizeSession(context.Background(), &mockSummarizerWithTs{}, base, "app", false)
	require.NoError(t, err)
	require.False(t, updated)
	require.True(t, copySummaryToKey(base, "app", ""))
	base.Summaries[""].VideoRefs[0].AssetID = "changed"
	require.Equal(t, "first", base.Summaries["app"].VideoRefs[0].AssetID)
}

func TestPreTailoringSummaryCarriesOnlyApprovedVideoPrefix(t *testing.T) {
	job, view := asyncApprovedJob(t)
	for _, i := range []int{0, 2} {
		item := &view.Items[i]
		item.Message.AddVideoAssetID(item.Boundary.EventID)
		item.EffectiveEvent.Choices[0].Message = item.Message
	}
	job.ctx = summaryview.ContextWithView(job.ctx, view)
	updated, err := SummarizeSession(job.ctx, &mockSummarizerWithTs{}, job.session, job.filterKey, true)
	require.NoError(t, err)
	require.True(t, updated)
	require.Equal(t, []session.VideoReference{{AssetID: view.Items[0].Boundary.EventID}, {AssetID: view.Items[2].Boundary.EventID}},
		job.session.Summaries[job.filterKey].VideoRefs)
}
