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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarydiag"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	isummarycontext "trpc.group/trpc-go/trpc-agent-go/session/internal/summarycontext"
	isummaryscope "trpc.group/trpc-go/trpc-agent-go/session/internal/summaryscope"
)

func scopedToolProjectionFixture(t *testing.T, content string, later ...event.Event) (*session.Session, context.Context) {
	t.Helper()
	now := time.Unix(900, 0)
	events := []event.Event{
		newSummaryPrefixEvent("begin", "response-user", "user", model.RoleUser, "OLD_QUESTION", now),
		newSummaryPrefixEvent("call", "response-call", "root", model.RoleAssistant, "", now.Add(time.Second)),
		newSummaryPrefixEvent("result", "response-tool", "root", model.RoleTool, content, now.Add(2*time.Second)),
		newSummaryPrefixEvent("final", "response-final", "root", model.RoleAssistant, "FINAL_ANSWER", now.Add(3*time.Second)),
		newSummaryPrefixEvent("new", "response-new", "user", model.RoleUser, "LATEST_STAYS_RAW", now.Add(4*time.Second)),
	}
	events[1].Response.Choices[0].Message.ToolCalls = []model.ToolCall{{
		Type: "function", ID: "lookup-1", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{"q":"needle"}`)},
	}}
	events[2].Response.Choices[0].Message.ToolID = "lookup-1"
	events[2].Response.Choices[0].Message.ToolName = "lookup"
	if len(later) != 0 {
		latest := events[len(events)-1]
		latest.Timestamp = later[len(later)-1].Timestamp.Add(time.Second)
		events = append(append(events[:len(events)-1], later...), latest)
	}
	sess := session.NewSession("app", "test", "projection")
	items := make([]summaryview.Item, len(events))
	messages := make([]model.Message, len(events))
	for i := range events {
		events[i].FilterKey, events[i].Branch = "app", "root"
		messages[i] = events[i].Response.Choices[0].Message
		items[i] = summaryview.Item{Message: messages[i], EffectiveEvent: events[i], Boundary: summaryview.Boundary{
			EventID: events[i].ID, Timestamp: events[i].Timestamp,
		}}
	}
	sess.Events = events
	inv := agent.NewInvocation(agent.WithInvocationSession(sess), agent.WithInvocationBranch("root"))
	inv.AgentName = "root"
	summaryview.AttachProjection(inv, &summaryview.View{SessionID: sess.ID, FilterKey: "app", Items: items})
	summaryview.Finalize(inv, &model.Request{Messages: messages}, 8000)
	require.True(t, summaryview.CanRetainPreTailoring(inv))
	summaryview.RetainForAsyncRecovery(inv)
	summaryview.InvalidateBinding(inv)
	v, ok := summaryview.SnapshotForAsyncSummary(inv)
	require.True(t, ok)
	ctx := summaryview.ContextWithView(context.Background(), v)
	require.True(t, summaryview.IsPreTailoring(ctx))
	isummaryscope.SetScopeFilterKey(sess, "app")
	return sess, ctx
}

func TestPreTailoringToolProjectionInSummaryOnly(t *testing.T) {
	content := "TOOL_HEAD " + strings.Repeat("猫🐈雨 ", 9000) + " TOOL_TAIL"
	sess, ctx := scopedToolProjectionFixture(t, content)
	capture := &cacheSafeCaptureModel{response: "compacted", contextWindow: 100_000}
	s := NewSummarizer(capture, WithRequestInputTokenBudget(2000),
		WithPrompt("Conversation:\n{conversation_text}\n\nSummary:")).(*sessionSummarizer)
	raw, err := s.buildStandaloneSummaryRequest(summaryPromptInput{conversationText: s.extractConversationText(sess.Events[:4])})
	require.NoError(t, err)
	rawTokens, err := countSummaryRequestTokens(ctx, raw)
	require.NoError(t, err)
	require.Greater(t, rawTokens, 8000)
	got, err := s.Summarize(ctx, sess)
	require.NoError(t, err)
	require.Equal(t, "compacted", got)
	require.NotNil(t, capture.request)
	prompt := capture.request.Messages[0].Content
	require.Contains(t, prompt, "OLD_QUESTION")
	require.Contains(t, prompt, "lookup with args")
	require.Contains(t, prompt, "TOOL_HEAD")
	require.Contains(t, prompt, "TOOL_TAIL")
	require.Contains(t, prompt, summaryToolMiddleOmitted)
	require.Contains(t, prompt, "FINAL_ANSWER")
	require.NotContains(t, prompt, "LATEST_STAYS_RAW")
	require.True(t, utf8.ValidString(prompt))
	tokens, err := countSummaryRequestTokens(ctx, capture.request)
	require.NoError(t, err)
	require.LessOrEqual(t, tokens, 2000)
	require.Equal(t, "final", string(sess.State[lastIncludedEventIDKey]))
	require.Equal(t, content, sess.Events[2].Response.Choices[0].Message.Content)
}

func TestPreTailoringUsesAuthorizedSourceNotLaterCacheFork(t *testing.T) {
	sess, ctx := scopedToolProjectionFixture(t, "AUTHORIZED_TOOL_OUTPUT")
	parent := &model.Request{Messages: []model.Message{
		model.NewUserMessage("UNRELATED_FORK_TEXT"),
		model.NewAssistantMessage("later answer"),
		model.NewUserMessage("another later question"),
		model.NewAssistantMessage("another later answer"),
	}}
	ctx = ContextWithCacheSafeForkRequest(ctx, parent)
	capture := &cacheSafeCaptureModel{response: "summary", contextWindow: 100_000}
	s := NewSummarizer(capture, WithCacheSafeForking(true))
	_, err := s.Summarize(ctx, sess)
	require.NoError(t, err)
	require.Len(t, capture.request.Messages, 1)
	text := capture.request.Messages[0].Content
	require.Contains(t, text, "AUTHORIZED_TOOL_OUTPUT")
	require.NotContains(t, text, "UNRELATED_FORK_TEXT")
	require.Equal(t, "final", string(sess.State[lastIncludedEventIDKey]))
}

func TestPreTailoringToolProjectionExactBudgetAndImpossible(t *testing.T) {
	const markerBudgetHead = "word "
	sess, ctx := scopedToolProjectionFixture(t, strings.Repeat(markerBudgetHead, 8000))
	capture := &cacheSafeCaptureModel{response: "compacted", contextWindow: 100_000}
	opts := []Option{WithPrompt("Conversation:\n{conversation_text}\n\nSummary:")}
	s := NewSummarizer(capture, opts...).(*sessionSummarizer)
	// Calculate the exact marked request budget, then ensure a +1 overflow
	// consumes no marker-based progress when even the smallest pair can't fit.
	marked := sess.Events[2].Clone()
	marked.Response.Choices[0].Message.Content = summaryToolPayloadOmitted
	projected := append([]event.Event(nil), sess.Events[:3]...)
	projected[2] = *marked
	budget := summaryPrefixRequestTokens(t, s, projected)
	fixed, err := s.buildStandaloneSummaryRequest(summaryPromptInput{})
	require.NoError(t, err)
	fixedTokens, err := countSummaryRequestTokens(ctx, fixed)
	require.NoError(t, err)
	s = NewSummarizer(capture, append(opts, WithRequestInputTokenBudget(budget-1))...).(*sessionSummarizer)
	_, err = s.Summarize(ctx, sess)
	var input *summarydiag.PreTailoringInputError
	require.ErrorAs(t, err, &input)
	require.Equal(t, "minimum_projected_prefix_over_budget", input.Detail)
	require.Equal(t, budget-1, input.InputBudget)
	require.Equal(t, fixedTokens, input.FixedPromptTokens)
	require.Equal(t, budget, input.ProjectedGroupPromptTokens)
	require.Greater(t, input.MinGroupPromptTokens, budget)
	require.Nil(t, capture.request)
	require.Empty(t, sess.State[lastIncludedEventIDKey])
	s = NewSummarizer(capture, append(opts, WithRequestInputTokenBudget(budget))...).(*sessionSummarizer)
	_, err = s.Summarize(ctx, sess)
	require.NoError(t, err)
	require.NotNil(t, capture.request)
	tokens, err := countSummaryRequestTokens(ctx, capture.request)
	require.NoError(t, err)
	require.Equal(t, budget, tokens)
	require.Equal(t, "result", string(sess.State[lastIncludedEventIDKey]))
}

func TestPreTailoringToolProjectionNeverChangesNormalOrCustom(t *testing.T) {
	t.Run("plain input fits without edit", func(t *testing.T) {
		sess, ctx := scopedToolProjectionFixture(t, "SMALL_TOOL_RESULT")
		capture := &cacheSafeCaptureModel{response: "compacted", contextWindow: 100_000}
		s := NewSummarizer(capture, WithRequestInputTokenBudget(2000))
		_, err := s.Summarize(ctx, sess)
		require.NoError(t, err)
		prompt := capture.request.Messages[0].Content
		require.Contains(t, prompt, "SMALL_TOOL_RESULT")
		require.NotContains(t, prompt, summaryToolMiddleOmitted)
	})
	for _, tc := range []struct {
		name         string
		disableScope bool
		option       Option
	}{
		{name: "unmarked", disableScope: true},
		{name: "custom tool formatter", option: WithToolResultFormatter(defaultToolResultFormatter)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, ctx := scopedToolProjectionFixture(t, strings.Repeat("word ", 8000))
			capture := &cacheSafeCaptureModel{response: "compacted", contextWindow: 100_000}
			opts := []Option{WithRequestInputTokenBudget(2000)}
			if tc.disableScope {
				view, _ := summaryview.FromContext(ctx)
				ctx = summaryview.ContextWithView(context.Background(), &summaryview.View{
					SessionID: view.SessionID, FilterKey: view.FilterKey, Bound: true, Items: view.Items,
				})
			}
			if tc.option != nil {
				opts = append(opts, tc.option)
			}
			s := NewSummarizer(capture, opts...)
			_, err := s.Summarize(ctx, sess)
			require.Error(t, err)
			require.Nil(t, capture.request)
		})
	}
}

func TestPreTailoringMultipleMatchedToolResults(t *testing.T) {
	const huge = "head " // each physical payload has more than 2k estimated tokens
	sess, ctx := scopedToolProjectionFixture(t, "FIRST_HEAD "+strings.Repeat(huge, 8000)+" FIRST_TAIL")
	capture := &cacheSafeCaptureModel{response: "compacted", contextWindow: 100_000}
	s := NewSummarizer(capture, WithPrompt("Conversation:\n{conversation_text}\n\nSummary:")).(*sessionSummarizer)
	events := append([]event.Event(nil), sess.Events[:3]...)
	call, result, final := sess.Events[1].Clone(), sess.Events[2].Clone(), sess.Events[3].Clone()
	call.ID, result.ID, final.ID = "call-2", "result-2", "final-2"
	call.Timestamp, result.Timestamp, final.Timestamp = time.Unix(903, 0), time.Unix(904, 0), time.Unix(905, 0)
	call.Response.ID, result.Response.ID = "response-call-2", "response-tool-2"
	call.Response.Choices[0].Message.ToolCalls = []model.ToolCall{{Type: "function", ID: "lookup-2",
		Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{"q":"another"}`)}}}
	result.Response.Choices[0].Message = model.NewToolMessage("lookup-2", "lookup",
		"SECOND_HEAD "+strings.Repeat("tail ", 8000)+" SECOND_TAIL")
	events = append(events, *call, *result, *final)
	boundaries := make([]summaryview.Boundary, len(events))
	for i, event := range events {
		boundaries[i] = summaryview.Boundary{EventID: event.ID, Timestamp: event.Timestamp}
	}
	source := &summarySource{
		hasBoundary: true, boundary: boundaries[len(boundaries)-1], allowToolProjection: true,
		prefixEvents: events, prefixTexts: s.extractConversationEventTexts(events), prefixBoundaries: boundaries,
		input: summaryPromptInput{conversationText: s.extractConversationText(events)},
	}
	request, err := s.projectToolResults(ctx, source, 2000)
	require.NoError(t, err)
	require.NotNil(t, request)
	prompt := request.Messages[0].Content
	require.Equal(t, 2, strings.Count(prompt, summaryToolMiddleOmitted)+strings.Count(prompt, summaryToolPayloadOmitted))
	require.Contains(t, prompt, "needle")
	require.Contains(t, prompt, "another")
	require.True(t,
		(strings.Contains(prompt, "FIRST_HEAD") && strings.Contains(prompt, "FIRST_TAIL")) ||
			(strings.Contains(prompt, "SECOND_HEAD") && strings.Contains(prompt, "SECOND_TAIL")),
		"at least the last shortened payload should keep its useful head and tail")
	tokens, err := countSummaryRequestTokens(ctx, request)
	require.NoError(t, err)
	require.LessOrEqual(t, tokens, 2000)
	require.Contains(t, prompt, "FINAL_ANSWER")
	require.Equal(t, final.ID, source.boundary.EventID)
	require.NotContains(t, events[2].Response.Choices[0].Message.Content, summaryToolMiddleOmitted)
	require.NotContains(t, events[4].Response.Choices[0].Message.Content, summaryToolMiddleOmitted)
}

func TestPreTailoringPreSummaryHookRetriesPreparedText(t *testing.T) {
	sess, ctx := scopedToolProjectionFixture(t, "ORIGINAL_TOOL_RESULT")
	view, ok := summaryview.FromContext(ctx)
	require.True(t, ok)
	view.Items = view.Items[:4]
	view.PreviousSummary = strings.Repeat("previous ", 650)
	ctx = isummarycontext.WithPreviousSummary(summaryview.ContextWithView(ctx, view), view.PreviousSummary)
	ctx, budget := isummarycontext.WithModelCallBudget(ctx, 2)
	capture := &retrySummaryModel{contextWindow: 100_000, inputBudget: 2000, responses: []*model.Response{
		{Done: true, Error: &model.ResponseError{Type: "context_length_exceeded"}},
		{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("compacted")}}},
	}}
	hookCalls := 0
	s := NewSummarizer(capture, WithCacheSafeForking(true),
		WithPrompt("Previous: {previous_summary}\nConversation: {conversation_text}"),
		WithCacheSafeForkPrompt("Summarize the conversation above."),
		WithPreSummaryHook(func(in *PreSummaryHookContext) error {
			hookCalls++
			require.Contains(t, in.Text, "ORIGINAL_TOOL_RESULT")
			require.NotContains(t, in.Text, "LATEST_STAYS_RAW")
			in.Text = "PROCESSED_CONVERSATION"
			in.Ctx = ContextWithCacheSafeForkRequest(context.Background(), &model.Request{
				Messages: []model.Message{model.NewUserMessage("UNRELATED_PARENT")},
			})
			return nil
		}))

	got, err := s.Summarize(ctx, sess)
	require.NoError(t, err)
	require.Equal(t, "compacted", got)
	require.Equal(t, 1, hookCalls)
	require.Len(t, capture.requests, 2)
	require.Zero(t, budget.Remaining())
	for _, request := range capture.requests {
		require.Len(t, request.Messages, 1)
		text := request.Messages[0].Content
		require.Contains(t, text, "PROCESSED_CONVERSATION")
		require.NotContains(t, text, "ORIGINAL_TOOL_RESULT")
	}
	require.NotContains(t, capture.requests[0].Messages[0].Content, summaryPreviousOmitted)
	require.Contains(t, capture.requests[1].Messages[0].Content, summaryPreviousOmitted)
	require.Equal(t, "final", string(sess.State[lastIncludedEventIDKey]))
}

func TestPreTailoringPreSummaryHookCannotRebuildOriginalEvents(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		words, wantModelCalls int
	}{
		{name: "oversized before calling model", words: 3000},
		{name: "oversized for smaller retry budget", words: 560, wantModelCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, ctx := scopedToolProjectionFixture(t, strings.Repeat("ORIGINAL_RESULT ", 3000))
			capture := &retrySummaryModel{contextWindow: 100_000, inputBudget: 2000, responses: []*model.Response{
				{Done: true, Error: &model.ResponseError{Type: "context_length_exceeded"}},
				{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("must not write")}}},
			}}
			hookCalls := 0
			s := NewSummarizer(capture, WithPrompt("Conversation: {conversation_text}"),
				WithPreSummaryHook(func(in *PreSummaryHookContext) error {
					hookCalls++
					in.Text = strings.Repeat("processed ", tc.words)
					return nil
				}))
			sess.SetState(lastIncludedEventIDKey, []byte("previous"))
			_, err := s.Summarize(ctx, sess)
			require.ErrorContains(t, err, "refusing to omit unsummarized conversation")
			require.Equal(t, 1, hookCalls)
			require.Len(t, capture.requests, tc.wantModelCalls)
			require.Equal(t, "previous", string(sess.State[lastIncludedEventIDKey]))
		})
	}
}

func TestPreTailoringPreSummaryHookPreservesErrorPolicy(t *testing.T) {
	for _, mode := range []struct {
		name  string
		abort bool
	}{
		{name: "ignore by default"},
		{name: "abort when configured", abort: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			sess, ctx := scopedToolProjectionFixture(t, "ORIGINAL_TOOL_RESULT")
			capture := &cacheSafeCaptureModel{response: "compacted", contextWindow: 100_000}
			hookErr := errors.New("enrichment failed")
			opts := []Option{WithPreSummaryHook(func(in *PreSummaryHookContext) error {
				in.Text = "FAILED_REWRITE"
				return hookErr
			})}
			if mode.abort {
				opts = append(opts, WithSummaryHookAbortOnError(true))
			}
			got, err := NewSummarizer(capture, opts...).Summarize(ctx, sess)
			if mode.abort {
				require.ErrorIs(t, err, hookErr)
				require.Nil(t, capture.request)
				require.Empty(t, sess.State[lastIncludedEventIDKey])
				return
			}
			require.NoError(t, err)
			require.Equal(t, "compacted", got)
			require.Contains(t, capture.request.Messages[0].Content, "ORIGINAL_TOOL_RESULT")
			require.NotContains(t, capture.request.Messages[0].Content, "FAILED_REWRITE")
			require.Equal(t, "final", string(sess.State[lastIncludedEventIDKey]))
		})
	}
}

func TestPreTailoringBeforeModelStillChecksBudget(t *testing.T) {
	sess, ctx := scopedToolProjectionFixture(t, "SMALL_TOOL_RESULT")
	ctx, budget := isummarycontext.WithModelCallBudget(ctx, 2)
	capture := &cacheSafeCaptureModel{response: "must not write", contextWindow: 100_000}
	called := false
	callbacks := model.NewCallbacks().RegisterBeforeModel(
		func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			called = true
			args.Request.Messages = []model.Message{model.NewUserMessage(strings.Repeat("expanded ", 3000))}
			return &model.BeforeModelResult{Context: context.Background()}, nil
		},
	)
	s := NewSummarizer(capture, WithRequestInputTokenBudget(2000), WithModelCallbacks(callbacks))

	_, err := s.Summarize(ctx, sess)
	var input *summarydiag.PreTailoringInputError
	require.ErrorAs(t, err, &input)
	require.Equal(t, "validate_final_input", input.Detail)
	require.True(t, called)
	require.Nil(t, capture.request)
	require.Equal(t, 2, budget.Remaining())
	require.Empty(t, sess.State[lastIncludedEventIDKey])
}

func TestPreTailoringUsesUnchangedPrefixBeforeShorteningFirstGroup(t *testing.T) {
	const toolResult = "Short tool result with useful detail that should be preserved in full."
	for _, providerRetry := range []bool{false, true} {
		t.Run(fmt.Sprintf("providerRetry=%v", providerRetry), func(t *testing.T) {
			epoch := time.Unix(920, 0)
			sess, ctx := scopedToolProjectionFixture(t, toolResult,
				newSummaryPrefixEvent("user2", "response5", "user", model.RoleUser, "second question", epoch),
				newSummaryPrefixEvent("assistant2", "response6", "root", model.RoleAssistant, "SECOND_GROUP_RESULT", epoch.Add(time.Second)),
				newSummaryPrefixEvent("user3", "response7", "user", model.RoleUser, "third question", epoch.Add(2*time.Second)),
				newSummaryPrefixEvent("assistant3", "response8", "root", model.RoleAssistant, strings.Repeat("large tail ", 1000), epoch.Add(3*time.Second)),
			)
			capture := &retrySummaryModel{contextWindow: 100_000}
			prompt := WithPrompt("Conversation: {conversation_text}")
			sizer := NewSummarizer(capture, prompt).(*sessionSummarizer)
			budget := summaryPrefixRequestTokens(t, sizer, sess.Events[:6]) + 32
			wantCalls := 1
			if providerRetry {
				budget = summaryPrefixRequestTokens(t, sizer, sess.Events[:8])
				capture.responses = append(capture.responses, &model.Response{
					Done: true, Error: &model.ResponseError{Type: "context_length_exceeded"},
				})
				wantCalls++
			}
			capture.inputBudget = budget
			capture.responses = append(capture.responses, &model.Response{
				Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("compacted")}},
			})
			s := NewSummarizer(capture, prompt, WithRequestInputTokenBudget(budget))
			_, err := s.Summarize(ctx, sess)
			require.NoError(t, err)
			require.Len(t, capture.requests, wantCalls)
			text := capture.requests[wantCalls-1].Messages[0].Content
			require.Contains(t, text, toolResult)
			require.Contains(t, text, "SECOND_GROUP_RESULT")
			require.NotContains(t, text, summaryToolMiddleOmitted)
			require.NotContains(t, text, summaryToolPayloadOmitted)
			require.Equal(t, "assistant2", string(sess.State[lastIncludedEventIDKey]))
		})
	}
}

func TestPreTailoringKeepsFittingMappedPrefixVerbatim(t *testing.T) {
	for _, tc := range []struct {
		name            string
		protectedTail   bool
		providerRetry   bool
		previousSummary bool
	}{
		{name: "protected suffix", protectedTail: true},
		{name: "protected suffix on overflow retry", protectedTail: true, providerRetry: true},
		{name: "prefix must fit with the previous summary", protectedTail: true, previousSummary: true},
		{name: "full mapped input still benefits from projection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolResult := "Tool finding: " + strings.Repeat("useful data ", 15) + "full detail"
			const protectedText = "UNANSWERED_TAIL"
			now := time.Unix(920, 0)
			later := []event.Event{
				newSummaryPrefixEvent("user2", "response5", "user", model.RoleUser, "second question", now),
				newSummaryPrefixEvent("assistant2", "response6", "root", model.RoleAssistant, "SECOND_GROUP_RESULT", now.Add(time.Second)),
			}
			if tc.protectedTail {
				later = append(later, newSummaryPrefixEvent("unanswered", "response7", "user", model.RoleUser,
					protectedText+strings.Repeat(" pending context", 600), now.Add(2*time.Second)))
			}
			sess, ctx := scopedToolProjectionFixture(t, toolResult, later...)
			capture := &retrySummaryModel{contextWindow: 100_000}
			prompt := WithPrompt("Previous: {previous_summary}\nConversation: {conversation_text}")
			if tc.previousSummary {
				view, ok := summaryview.FromContext(ctx)
				require.True(t, ok)
				view.PreviousSummary = strings.Repeat("prior checkpoint detail ", 60)
				ctx = isummarycontext.WithPreviousSummary(summaryview.ContextWithView(ctx, view), view.PreviousSummary)
			}
			sizer := NewSummarizer(capture, prompt).(*sessionSummarizer)
			completeTokens := summaryPrefixRequestTokens(t, sizer, sess.Events[:6])
			budget := completeTokens - 15
			wantCalls := 1
			if tc.protectedTail {
				budget = completeTokens + 16
				fullTokens := summaryPrefixRequestTokens(t, sizer, sess.Events[:7])
				require.Greater(t, fullTokens, budget)
				if tc.providerRetry {
					budget = fullTokens
					require.Greater(t, budget/2, completeTokens)
					capture.responses = append(capture.responses, &model.Response{
						Done: true, Error: &model.ResponseError{Type: "context_length_exceeded"},
					})
					wantCalls++
				}
			}
			capture.inputBudget = budget
			capture.responses = append(capture.responses, &model.Response{
				Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("compacted")}},
			})
			_, err := NewSummarizer(capture, prompt, WithRequestInputTokenBudget(budget)).Summarize(ctx, sess)
			require.NoError(t, err)
			require.Len(t, capture.requests, wantCalls)
			text := capture.requests[wantCalls-1].Messages[0].Content
			require.Contains(t, text, "SECOND_GROUP_RESULT")
			require.NotContains(t, text, protectedText)
			require.Equal(t, "assistant2", string(sess.State[lastIncludedEventIDKey]))
			if tc.protectedTail && !tc.previousSummary {
				require.Contains(t, text, toolResult)
				require.NotContains(t, text, summaryToolMiddleOmitted)
				require.NotContains(t, text, summaryToolPayloadOmitted)
			} else {
				require.Contains(t, text, summaryToolMiddleOmitted)
			}
		})
	}
}

func TestPreTailoringReportsMeasuredSingleGroup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		providerRetry bool
	}{
		{name: "first build"},
		{name: "overflow retry build", providerRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, ctx := scopedToolProjectionFixture(t, strings.Repeat("word ", 160))
			view, ok := summaryview.FromContext(ctx)
			require.True(t, ok)
			view.Items = view.Items[:3] // The closed tool group is the whole authorized source.
			ctx = summaryview.ContextWithView(ctx, view)
			ctx, budget := isummarycontext.WithModelCallBudget(ctx, 2)
			capture := &retrySummaryModel{contextWindow: 100_000}
			// The fixed text makes the projected group larger than half the
			// original request even with the tool payload fully omitted.
			prompt := WithPrompt(strings.Repeat("fixed ", 500) + "Conversation: {conversation_text}")
			sizer := NewSummarizer(capture, prompt).(*sessionSummarizer)
			events := append([]event.Event(nil), sess.Events[:3]...)
			raw := summaryPrefixRequestTokens(t, sizer, events)
			marked := events[2].Clone()
			marked.Response.Choices[0].Message.Content = summaryToolPayloadOmitted
			events[2] = *marked
			minimum := summaryPrefixRequestTokens(t, sizer, events)
			requestBudget, wantBudget, wantCalls := minimum-1, minimum-1, 0
			if tc.providerRetry {
				requestBudget, wantBudget, wantCalls = raw, raw/2, 1
				require.Greater(t, minimum, wantBudget)
				capture.responses = []*model.Response{{
					Done: true, Error: &model.ResponseError{Type: "context_length_exceeded"},
				}}
			}
			capture.inputBudget = requestBudget
			s := NewSummarizer(capture, prompt, WithRequestInputTokenBudget(requestBudget))

			_, err := s.Summarize(ctx, sess)
			var input *summarydiag.PreTailoringInputError
			require.ErrorAs(t, err, &input)
			require.Equal(t, "minimum_projected_prefix_over_budget", input.Detail)
			require.Equal(t, wantBudget, input.InputBudget)
			require.Equal(t, minimum, input.ProjectedGroupPromptTokens)
			require.Len(t, capture.requests, wantCalls)
			require.Equal(t, 2-wantCalls, budget.Remaining())
			require.Empty(t, sess.State[lastIncludedEventIDKey])
		})
	}
}

func TestPreTailoringInputDiagnosticsFixedBudget(t *testing.T) {
	sess, ctx := scopedToolProjectionFixture(t, strings.Repeat("word ", 8000))
	m := &cacheSafeCaptureModel{response: "not used", contextWindow: 100_000}
	s := NewSummarizer(m, WithRequestInputTokenBudget(1)).(*sessionSummarizer)
	_, err := s.Summarize(ctx, sess)
	var input *summarydiag.PreTailoringInputError
	require.ErrorAs(t, err, &input)
	require.Equal(t, "fixed_prompt_over_budget", input.Detail)
	require.Greater(t, input.FixedPromptTokens, input.InputBudget)
	require.Nil(t, m.request)
	require.Empty(t, sess.State[lastIncludedEventIDKey])
}

func TestPreTailoringDoesNotCallModelForPreviousSummaryOnly(t *testing.T) {
	sess, ctx := scopedToolProjectionFixture(t, "existing result")
	view, ok := summaryview.FromContext(ctx)
	require.True(t, ok)
	view.PreviousSummary = "stored checkpoint"
	ctx = isummarycontext.WithPreviousSummary(summaryview.ContextWithView(ctx, view), view.PreviousSummary)
	capture := &cacheSafeCaptureModel{response: "must not be called", contextWindow: 100_000}
	s := NewSummarizer(capture, WithPrompt("Before: {previous_summary} After: {conversation_text}"),
		WithSkipRecentContext(func(_ context.Context, events []event.Event) int { return len(events) }))

	_, err := s.Summarize(ctx, sess)
	var failure *summarydiag.PreTailoringInputError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "no_persisted_anchor", failure.Detail)
	require.Nil(t, capture.request)
}

func TestPreTailoringWideToolGroupProgress(t *testing.T) {
	const results = 72
	ctx := context.Background()
	now := time.Unix(2000, 0)
	user := newSummaryPrefixEvent("user", "user", "user", model.RoleUser, "old question", now)
	call := newSummaryPrefixEvent("call", "call", "root", model.RoleAssistant, "", now.Add(time.Second))
	events := []event.Event{user, call}
	boundaries := []summaryview.Boundary{{EventID: user.ID, Timestamp: user.Timestamp}, {EventID: call.ID, Timestamp: call.Timestamp}}
	for i := 0; i < results; i++ {
		id := fmt.Sprintf("lookup-%02d", i)
		call.Choices[0].Message.ToolCalls = append(call.Choices[0].Message.ToolCalls, model.ToolCall{
			ID: id, Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(fmt.Sprintf(`{"id":%d}`, i))},
		})
		content := fmt.Sprintf("HEAD-%02d %s TAIL-%02d", i, strings.Repeat("词🐈 ", 800), i)
		if i == results-1 {
			content = "short result"
		}
		e := newSummaryPrefixEvent("results", "results", "root", model.RoleTool, content, now.Add(2*time.Second))
		e.Choices[0].Message.ToolID, e.Choices[0].Message.ToolName = id, "lookup"
		events = append(events, e)
		boundaries = append(boundaries, summaryview.Boundary{})
	}
	boundary := summaryview.Boundary{EventID: "results", Timestamp: now.Add(2 * time.Second)}
	boundaries[len(boundaries)-1] = boundary
	s := NewSummarizer(nil, WithPrompt("Conversation:\n{conversation_text}\nSummary:")).(*sessionSummarizer)
	texts := s.extractConversationEventTexts(events)
	newSource := func() *summarySource {
		return &summarySource{
			input:        summaryPromptInput{conversationText: joinSummaryEventTexts(texts)},
			prefixEvents: events, prefixTexts: append([]string(nil), texts...), prefixBoundaries: boundaries,
			boundary: boundary, hasBoundary: true, allowPrefix: true, allowToolProjection: true,
		}
	}
	minTexts := append([]string(nil), texts...)
	for _, c := range summaryToolProjections(newSource()) {
		minTexts[c.index] = s.renderToolProjection(newSource(), c, 0)
	}
	minRequest, err := s.buildStandaloneSummaryRequest(summaryPromptInput{conversationText: joinSummaryEventTexts(minTexts)})
	require.NoError(t, err)
	minBudget, err := countSummaryRequestTokens(ctx, minRequest)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		budget int
	}{
		{name: "retain both ends", budget: 15000},
		{name: "marker alone is progress", budget: minBudget},
		{name: "no local fit", budget: minBudget - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := newSource()
			legacy, err := s.projectToolResults(ctx, source, tc.budget)
			require.NoError(t, err)
			require.Nil(t, legacy)
			request, selected, err := s.buildSummaryProgressRequest(ctx, source, tc.budget)
			require.NoError(t, err)
			require.Equal(t, tc.budget >= minBudget, selected)
			require.Equal(t, boundary, source.boundary)
			require.Equal(t, texts, s.extractConversationEventTexts(events), "original result bodies and calls remain unchanged")
			if !selected {
				require.Nil(t, request)
				require.Equal(t, minBudget, source.projectedMinTokens)
				require.Equal(t, texts, source.prefixTexts)
				return
			}
			require.Len(t, source.prefixEvents, results+2)
			count, err := countSummaryRequestTokens(ctx, request)
			require.NoError(t, err)
			require.LessOrEqual(t, count, tc.budget)
			prompt := request.Messages[0].Content
			require.Equal(t, results, strings.Count(prompt, "lookup with args:"))
			require.Equal(t, results, strings.Count(prompt, "lookup returned:"))
			require.Contains(t, prompt, "short result")
			require.True(t, utf8.ValidString(prompt))
			if tc.budget == minBudget {
				require.Equal(t, results-1, strings.Count(prompt, summaryToolPayloadOmitted))
				require.NotContains(t, prompt, "HEAD-00")
			} else {
				require.NotContains(t, prompt, summaryToolPayloadOmitted)
				for i := 0; i < results-1; i++ {
					require.Contains(t, prompt, fmt.Sprintf("HEAD-%02d", i))
					require.Contains(t, prompt, fmt.Sprintf("TAIL-%02d", i))
				}
				// Rebuilding for a smaller budget must not restore payloads
				// that were omitted when the prior request was prepared.
				request, err = s.projectMinimumToolGroup(ctx, source, minBudget)
				require.NoError(t, err)
				require.Equal(t, minRequest.Messages[0].Content, request.Messages[0].Content)
			}
		})
	}
}
