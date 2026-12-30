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

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

func videoEvent(id string, msg model.Message) event.Event {
	e := event.New("turn", string(msg.Role))
	e.ID, e.FilterKey, e.Timestamp = id, "app", time.Unix(10, 0)
	e.Response = &model.Response{Choices: []model.Choice{{Message: msg}}}
	return *e
}

func videoRequestContext(t *testing.T, s *session.Session, opts ...processor.ContentOption) context.Context {
	t.Helper()
	return videoBranchRequestContext(t, s, "app", opts...)
}

func videoBranchRequestContext(
	t *testing.T, s *session.Session, filter string, opts ...processor.ContentOption,
) context.Context {
	t.Helper()
	inv := agent.NewInvocation(agent.WithInvocationSession(s),
		agent.WithInvocationEventFilterKey(filter),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "current"}))
	inv.AgentName = "app"
	req := &model.Request{}
	p := processor.NewContentRequestProcessor(append(opts, processor.WithAddSessionSummary(true))...)
	p.ProcessRequest(context.Background(), inv, req, nil)
	summaryview.Finalize(inv, req, 10)
	ctx := summaryview.ContextForAsyncSummary(context.Background(), inv)
	view, ok := summaryview.FromContext(ctx)
	require.True(t, ok)
	require.True(t, view.Bound)
	return ctx
}

func TestVideoSummaryDistinguishesFilteredTailFromNewResult(t *testing.T) {
	// All events share a timestamp. The filtered attachment belongs to the
	// request snapshot even though the final request ends at the user prompt.
	prompt := videoEvent("prompt", model.NewUserMessage("generate"))
	prompt.RequestID = "current"
	hidden := model.NewUserMessage("earlier request")
	hidden.AddVideoFileID("file-hidden")
	s := &session.Session{ID: "s", Events: []event.Event{prompt, videoEvent("hidden", hidden)}}
	ctx := videoRequestContext(t, s, processor.WithTimelineFilterMode(processor.TimelineFilterCurrentRequest))
	view, _ := summaryview.FromContext(ctx)
	require.Len(t, view.Items, 1)
	require.Equal(t, "prompt", view.Items[0].Boundary.EventID)

	result := model.NewToolMessage("call", "render", "ready")
	result.AddVideoAssetID("new")
	s.Events = append(s.Events, videoEvent("result", result))
	updated, err := SummarizeSession(ctx, &mockSummarizerWithTs{}, s, "app", false)
	require.NoError(t, err)
	require.True(t, updated)
	require.Equal(t, "result", s.Summaries["app"].Boundary.LastEventID)
	require.Equal(t, []session.VideoReference{{AssetID: "new"}}, s.Summaries["app"].VideoRefs)
}

func TestVideoSummaryAfterCoveredRequest(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		advance, changeSnapshot, changeCutoff bool
	}{
		{name: "request ends at previous cutoff"},
		{name: "request ends before previous cutoff", advance: true},
		{name: "snapshot timestamp changed", advance: true, changeSnapshot: true},
		{name: "cutoff timestamp changed", advance: true, changeCutoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := model.NewUserMessage("make another version")
			first.AddVideoAssetID("v1")
			s := &session.Session{ID: "s", Events: []event.Event{videoEvent("prompt", first)}}
			ctx := videoRequestContext(t, s)
			if tc.advance {
				s.Events = append(s.Events, videoEvent("reply", model.NewAssistantMessage("ready")))
			}
			sm := &mockSummarizerWithTs{}
			updated, err := SummarizeSession(ctx, sm, s, "app", false)
			require.NoError(t, err)
			require.True(t, updated)
			require.Equal(t, []session.VideoReference{{AssetID: "v1"}}, s.Summaries["app"].VideoRefs)

			// Both markers are outside the next delta. Only the stored order
			// of the original, matching events proves when the result arrived.
			if tc.changeSnapshot {
				s.Events[0].Timestamp = s.Events[0].Timestamp.Add(-time.Second)
			}
			if tc.changeCutoff {
				s.Events[1].Timestamp = s.Events[1].Timestamp.Add(time.Second)
			}
			result := model.NewToolMessage("call", "render", "ready")
			result.AddVideoAssetID("v2")
			s.Events = append(s.Events, videoEvent("result", result))
			updated, err = SummarizeSession(ctx, sm, s, "app", false)
			require.NoError(t, err)
			require.True(t, updated)
			want := []session.VideoReference{{AssetID: "v1"}}
			if !tc.changeSnapshot && !tc.changeCutoff {
				want = append(want, session.VideoReference{AssetID: "v2"})
			}
			require.Equal(t, want, s.Summaries["app"].VideoRefs)
		})
	}
}

func TestVideoSummaryRequiresProofOfNewSource(t *testing.T) {
	prompt := videoEvent("prompt", model.NewUserMessage("render"))
	msg := model.NewToolMessage("c", "render", "ready")
	msg.AddVideoAssetID("new")
	result := videoEvent("result", msg)
	s := &session.Session{ID: "s", Events: []event.Event{prompt}}
	ctx := videoRequestContext(t, s)
	s.Events = append(s.Events, result)
	end := session.NewSummaryBoundaryWithEventID("app", result.Timestamp, result.ID)
	collect := func(ctx context.Context) []session.VideoReference {
		in := summaryInput{ctx: ctx, session: s, hasDelta: true}
		return in.result(s.ID, "summary", end, previousSummary{}).VideoRefs
	}
	require.Equal(t, []session.VideoReference{{AssetID: "new"}}, collect(ctx))
	view, _ := summaryview.FromContext(ctx)
	view.Bound = false
	require.Empty(t, collect(summaryview.ContextWithView(ctx, view)))
	view.Bound = true
	view.SessionID = "other"
	require.Empty(t, collect(summaryview.ContextWithView(ctx, view)))
	end.FilterKey = "other"
	require.Empty(t, collect(ctx))
	end.FilterKey = "app"
	s.Events[0].Timestamp = prompt.Timestamp.Add(time.Nanosecond)
	require.Empty(t, collect(ctx))
	s.Events = s.Events[1:]
	require.Empty(t, collect(ctx))
}

func TestFullVideoSummaryMayEndBeforeRequestSnapshot(t *testing.T) {
	other := model.NewUserMessage("other branch")
	other.AddVideoFileID("file-sibling")
	recent := model.NewUserMessage("keep this turn")
	recent.AddVideoAssetID("recent")
	s := &session.Session{ID: "s", Events: []event.Event{
		videoEvent("other", other), videoEvent("recent", recent),
	}}
	s.Events[0].FilterKey = "sibling"
	ctx := videoRequestContext(t, s, processor.WithBranchFilterMode(processor.BranchFilterModeExact))
	// The full summary skips the latest turn, which also anchors the request.
	in := summaryInput{ctx: ctx, session: s, hasDelta: true}
	end := session.NewSummaryBoundaryWithEventID("", s.Events[0].Timestamp, "other")
	got := in.result("s", "summary", end, previousSummary{})
	require.Equal(t, []session.VideoReference{{FileID: "file-sibling"}}, got.VideoRefs)
}

func TestVideoSummaryCascadeKeepsExcludedBranchesOnlyInFullSummary(t *testing.T) {
	const active = "app/sub"
	for _, mode := range []string{processor.BranchFilterModeExact, processor.BranchFilterModeSubtree} {
		t.Run(mode, func(t *testing.T) {
			parent := model.NewUserMessage("parent clip")
			parent.AddVideoAssetID("parent")
			child := model.NewUserMessage("child clip")
			child.AddVideoAssetID("child")
			s := &session.Session{ID: "s", Events: []event.Event{
				// An unrelated branch makes the full summary run separately.
				videoEvent("other", model.NewUserMessage("other branch")),
				videoEvent("parent", parent), videoEvent("child", child),
				videoEvent("current", model.NewUserMessage("next")),
			}}
			for i, key := range []string{"other", "app", "app/sub/leaf", active} {
				s.Events[i].FilterKey = key
			}
			ctx := videoBranchRequestContext(t, s, active, processor.WithBranchFilterMode(mode))
			// A parent event is still outside the branch if it arrives
			// after the request snapshot.
			late := model.NewUserMessage("late parent clip")
			late.AddVideoAssetID("late")
			s.Events = append(s.Events, videoEvent("late", late))
			recorder := &contentPartsSummaryModel{}
			sm := summary.NewSummarizer(recorder, summary.WithChecksAny(summary.CheckEventThreshold(0)))
			err := CreateSessionSummaryWithCascade(ctx, s, active, false, NewSummaryDispatchPolicy(nil, true),
				func(ctx context.Context, s *session.Session, key string, force bool) error {
					_, err := SummarizeSession(ctx, sm, s, key, force)
					return err
				})
			require.NoError(t, err)
			require.Len(t, recorder.prompts, 2)
			require.NotContains(t, recorder.prompts[0], "parent clip")
			require.Contains(t, recorder.prompts[1], "parent clip")
			require.Contains(t, recorder.prompts[1], "child clip")
			if mode == processor.BranchFilterModeExact {
				require.Empty(t, s.Summaries[active].VideoRefs)
			} else {
				require.Equal(t, []session.VideoReference{{AssetID: "child"}}, s.Summaries[active].VideoRefs)
			}
			require.Equal(t, []session.VideoReference{
				{AssetID: "parent"}, {AssetID: "child"}, {AssetID: "late"},
			}, s.Summaries[""].VideoRefs)
		})
	}
}

func TestVideoSummaryFiltersLegacyEventsAfterRequest(t *testing.T) {
	const active = "app/sub"
	legacyClip := func(id, branch string) event.Event {
		msg := model.NewUserMessage("clip")
		msg.AddVideoAssetID(id)
		e := videoEvent(id, msg)
		e.Version, e.Branch, e.FilterKey = event.InitVersion, branch, branch
		return e
	}
	own := session.VideoReference{AssetID: "own"}
	child := session.VideoReference{AssetID: "child"}
	parent := session.VideoReference{AssetID: "parent"}
	for _, tc := range []struct {
		mode string
		want []session.VideoReference
	}{
		{processor.BranchFilterModeExact, []session.VideoReference{own}},
		{processor.BranchFilterModeSubtree, []session.VideoReference{own, child}},
		{processor.BranchFilterModePrefix, []session.VideoReference{own, child, parent}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			prompt := videoEvent("prompt", model.NewUserMessage("render"))
			prompt.FilterKey = active
			s := &session.Session{ID: "s", Events: []event.Event{prompt}}
			ctx := videoBranchRequestContext(t, s, active, processor.WithBranchFilterMode(tc.mode))
			// A custom summarizer can advance past the request snapshot.
			s.Events = append(s.Events, legacyClip("own", active),
				legacyClip("child", active+"/leaf"), legacyClip("parent", "app"))
			updated, err := SummarizeSession(ctx, &mockSummarizerWithTs{}, s, active, false)
			require.NoError(t, err)
			require.True(t, updated)
			require.Equal(t, tc.want, s.Summaries[active].VideoRefs)
		})
	}
}

func TestVideoSummaryCascadeRespectsForceClean(t *testing.T) {
	for _, tc := range []struct {
		name   string
		recent int
		want   []session.VideoReference
	}{
		{name: "cleaned"},
		{name: "protected", recent: 1, want: []session.VideoReference{{AssetID: "draft"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := model.NewUserMessage("sibling video")
			other.AddVideoFileID("file-sibling")
			call := model.NewAssistantMessage("")
			call.ToolCalls = []model.ToolCall{{ID: "c", Type: "function",
				Function: model.FunctionDefinitionParam{Name: "render", Arguments: []byte("{}")}}}
			result := model.NewToolMessage("c", "render", "ready")
			result.AddVideoAssetID("draft")
			s := &session.Session{ID: "s", AppName: "app", UserID: "user", Events: []event.Event{
				videoEvent("other", other), videoEvent("prompt", model.NewUserMessage("render")),
				videoEvent("call", call), videoEvent("result", result),
				videoEvent("answer", model.NewAssistantMessage("done")),
				videoEvent("next", model.NewUserMessage("continue")),
			}}
			for i := range s.Events {
				e := &s.Events[i]
				e.Done, e.RequestID = true, "previous"
				if e.Author != "user" {
					e.Author = "app"
				}
			}
			s.Events[0].FilterKey = "sibling"
			s.Events[3].Object = model.ObjectTypeToolResponse
			s.Events[5].RequestID = "current"
			ctx := videoRequestContext(t, s,
				processor.WithBranchFilterMode(processor.BranchFilterModeExact),
				processor.WithEnableContextCompaction(true),
				processor.WithContextCompactionForceCleanToolNames("render"),
				processor.WithContextCompactionKeepRecentRequests(tc.recent))
			recorder := &contentPartsSummaryModel{}
			sm := summary.NewSummarizer(recorder, summary.WithChecksAny(summary.CheckEventThreshold(0)))
			err := CreateSessionSummaryWithCascade(ctx, s, "app", false, NewSummaryDispatchPolicy(nil, true),
				func(ctx context.Context, s *session.Session, key string, force bool) error {
					_, err := SummarizeSession(ctx, sm, s, key, force)
					return err
				})
			require.NoError(t, err)
			require.Len(t, recorder.prompts, 2)
			require.NotContains(t, recorder.prompts[0], "sibling video")
			require.Contains(t, recorder.prompts[1], "sibling video")
			require.Equal(t, tc.want, s.Summaries["app"].VideoRefs)
			full := append([]session.VideoReference{{FileID: "file-sibling"}}, tc.want...)
			require.Equal(t, full, s.Summaries[""].VideoRefs)
		})
	}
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
