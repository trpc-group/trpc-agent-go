//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const (
	testProviderDataProvider = "openai.responses"
	testProviderDataModel    = "test-model"
)

func bindTestProviderData(t *testing.T, msg *model.Message) {
	t.Helper()
	msg.ProviderData = &model.ProviderData{
		Protocol: testProviderDataProvider,
		Model:    testProviderDataModel,
		Payload:  json.RawMessage(`[{"type":"reasoning","id":"r1","encrypted_content":"opaque"}]`),
	}
}

func testToolCalls(ids ...string) []model.ToolCall {
	calls := make([]model.ToolCall, 0, len(ids))
	for _, id := range ids {
		calls = append(calls, model.ToolCall{
			Type: "function",
			ID:   id,
			Function: model.FunctionDefinitionParam{
				Name:      "lookup",
				Arguments: []byte(`{"q":"` + id + `"}`),
			},
		})
	}
	return calls
}

// testCallMessage returns an assistant tool-call message. A native message
// carries ProviderData; the legacy twin has the same visible projection without it.
func testCallMessage(t *testing.T, native bool, reasoning string, ids ...string) model.Message {
	msg := model.Message{
		Role:             model.RoleAssistant,
		ReasoningContent: reasoning,
		ToolCalls:        testToolCalls(ids...),
	}
	if native {
		bindTestProviderData(t, &msg)
	}
	return msg
}

func testTextMessage(t *testing.T, native bool, content string) model.Message {
	msg := model.NewAssistantMessage(content)
	if native {
		bindTestProviderData(t, &msg)
	}
	return msg
}

func timedTestEvents(base time.Time, events ...event.Event) []event.Event {
	for i := range events {
		events[i].ID = fmt.Sprintf("event-%d", i)
		events[i].Timestamp = base.Add(time.Duration(i+1) * time.Second)
	}
	return events
}

// persistTestEvents round-trips events through their JSON persistence form.
func persistTestEvents(t *testing.T, events []event.Event) []event.Event {
	t.Helper()
	data, err := json.Marshal(events)
	require.NoError(t, err)
	var restored []event.Event
	require.NoError(t, json.Unmarshal(data, &restored))
	return restored
}

func testInvocation(
	events []event.Event,
	invocationID string,
	requestID string,
	message model.Message,
) *agent.Invocation {
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{Events: events}),
		agent.WithInvocationID(invocationID),
		agent.WithInvocationMessage(message),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: requestID}),
	)
	inv.AgentName = "test-agent"
	return inv
}

func requireTestProviderData(t *testing.T, msg model.Message) {
	t.Helper()
	require.NotNil(t, msg.ProviderData)
	require.NotNil(t, msg.ProviderData)
	payload := msg.ProviderData.Payload
	require.NotEmpty(t, payload)
}

// withoutProviderData clears native records so a native projection can be compared
// with the projection of the same legacy history.
func withoutProviderData(messages []model.Message) []model.Message {
	out := make([]model.Message, len(messages))
	for i, msg := range messages {
		msg.ProviderData = nil
		out[i] = msg
	}
	return out
}

func toolCallIDOccurrences(messages []model.Message) map[string]int {
	counts := make(map[string]int)
	for _, msg := range messages {
		for _, call := range msg.ToolCalls {
			counts[call.ID]++
		}
	}
	return counts
}

func TestContentRequestProcessor_NativeRecordProjectionIsEditable(t *testing.T) {
	textMessage := testTextMessage(t, true, "checking")
	textMessage.ReasoningContent = "opaque reasoning"
	textMessage.ReasoningSignature = "signature"
	bindTestProviderData(t, &textMessage)

	processor := NewContentRequestProcessor(
		WithReasoningContentMode(ReasoningContentModeDiscardAll),
	)
	got := processor.processReasoningContent(textMessage, "old", "new", false)
	require.Empty(t, got.ReasoningContent)
	require.Empty(t, got.ReasoningSignature)
	requireTestProviderData(t, got)

	projector := NewContentRequestProcessor(
		WithEventMessageProjector(func(
			_ *agent.Invocation,
			_ event.Event,
			msg model.Message,
		) model.Message {
			msg.Content = "rewritten"
			return msg
		}),
	)
	projected := projector.projectEventMessage(nil, event.Event{}, textMessage)
	require.Equal(t, "rewritten", projected.Content)
	requireTestProviderData(t, projected)

	clearingProjector := NewContentRequestProcessor(
		WithEventMessageProjector(func(
			_ *agent.Invocation,
			_ event.Event,
			msg model.Message,
		) model.Message {
			msg.ProviderData = nil
			return msg
		}),
	)
	cleared := clearingProjector.projectEventMessage(nil, event.Event{}, textMessage)
	require.Nil(t, cleared.ProviderData, "a projector may deliberately clear native replay")
	requireTestProviderData(t, textMessage)

	const replacement = `{"version":1,"provider":"openai.responses","model":"test-model","payload":[{"type":"message","content":"replacement"}]}`
	rebindingProjector := NewContentRequestProcessor(
		WithEventMessageProjector(func(
			_ *agent.Invocation,
			_ event.Event,
			msg model.Message,
		) model.Message {
			if err := json.Unmarshal([]byte(replacement), msg.ProviderData); err != nil {
				t.Fatal(err)
			}
			return msg
		}),
	)
	rebound := rebindingProjector.projectEventMessage(nil, event.Event{}, textMessage)
	require.NotNil(t, rebound.ProviderData)
	reboundPayload := rebound.ProviderData.Payload
	require.JSONEq(t, `[{"type":"message","content":"replacement"}]`, string(reboundPayload))
	requireTestProviderData(t, textMessage)

	replayOnly := testTextMessage(t, true, "")
	inv := agent.NewInvocation(agent.WithInvocationID("inv1"))
	inv.AgentName = "test-agent"
	projectedMessages := processor.projectMessagesForEvent(
		inv,
		toolTranscriptTestEvent("req1", "inv1", replayOnly, ""),
		"req2",
		nil,
	)
	require.Len(t, projectedMessages, 1)
	requireTestProviderData(t, projectedMessages[0])

	_, ok := mergeProjectedAssistantToolCallMessages(
		[]model.Message{textMessage},
		[]model.Message{toolTranscriptTestCall("call_1", "")},
	)
	require.False(t, ok, "native output records must keep their message boundary")
}

func TestContentRequestProcessor_ForeignNativeEventBecomesNewUserContext(t *testing.T) {
	native := testTextMessage(t, true, "native answer")
	native.ReasoningContent = "opaque reasoning"
	bindTestProviderData(t, &native)
	foreign := toolTranscriptTestEvent("req1", "inv1", native, "")
	foreign.Author = "native-agent"

	converted := NewContentRequestProcessor().convertForeignEvent(&foreign)
	require.Len(t, converted.Response.Choices, 1)
	quoted := converted.Response.Choices[0].Message
	require.Equal(t, model.RoleUser, quoted.Role)
	require.Nil(t, quoted.ProviderData)
	require.Contains(t, quoted.Content, "native answer")
	require.NotContains(t, quoted.Content, "opaque reasoning")

	legacyMessage := native
	legacyMessage.ProviderData = nil
	legacy := toolTranscriptTestEvent("req1", "inv1", legacyMessage, "")
	legacy.Author = "native-agent"
	legacyConverted := NewContentRequestProcessor().convertForeignEvent(&legacy)
	require.Equal(t, legacyConverted.Response.Choices[0].Message, quoted,
		"a quotation of a native record must match the legacy quotation")
}

func TestContentRequestProcessor_ToolTranscriptModeRebasesCompletedNativeRound(t *testing.T) {
	callMessage := testCallMessage(t, true, "opaque reasoning", "call_1")
	callMessage.Content = "checked status"
	callMessage.ReasoningSignature = "signature"
	bindTestProviderData(t, &callMessage)
	silentCall := testCallMessage(t, true, "silent reasoning", "call_2")
	pendingCall := testCallMessage(t, true, "pending reasoning", "call_3")
	events := []event.Event{
		toolTranscriptTestEvent("req1", "inv1", callMessage, ""),
		toolTranscriptTestEvent("req1", "inv1",
			model.NewToolMessage("call_1", "lookup", "result"), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("req1", "inv1", silentCall, ""),
		toolTranscriptTestEvent("req1", "inv1",
			model.NewToolMessage("call_2", "lookup", "result"), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("req2", "inv2", pendingCall, ""),
		toolTranscriptTestEvent("req2", "inv2",
			model.NewToolMessage("call_3", "lookup", "result"), model.ObjectTypeToolResponse),
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)

	got, _ := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).omitCompletedToolRounds(events, inv, toolResponseMatchesByCallEvent(events))

	require.Len(t, got, 3)
	rebased := got[0].Response.Choices[0].Message
	require.Equal(t, "checked status", rebased.Content)
	require.Empty(t, rebased.ToolCalls)
	require.Nil(t, rebased.ProviderData,
		"a completed previous native round is rebased to its visible text")
	require.Empty(t, rebased.ReasoningContent)
	require.Empty(t, rebased.ReasoningSignature)

	current := got[1].Response.Choices[0].Message
	require.Len(t, current.ToolCalls, 1)
	require.Equal(t, "call_3", current.ToolCalls[0].ID)
	require.Equal(t, "pending reasoning", current.ReasoningContent)
	requireTestProviderData(t, current)
	require.Equal(t, "call_3", got[2].Response.Choices[0].Message.ToolID)
}

// nativeLongInvocationEvents builds one invocation with two completed tool
// rounds followed by the pending round the model is currently answering.
func nativeLongInvocationEvents(t *testing.T, base time.Time, native bool) []event.Event {
	user := model.NewUserMessage("run every lookup")
	return timedTestEvents(base,
		toolTranscriptTestEvent("req1", "inv1", user, ""),
		toolTranscriptTestEvent("req1", "inv1",
			testCallMessage(t, native, "first reasoning", "call_1"), ""),
		toolTranscriptTestEvent("req1", "inv1",
			model.NewToolMessage("call_1", "lookup", "one"), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("req1", "inv1",
			testCallMessage(t, native, "second reasoning", "call_2"), ""),
		toolTranscriptTestEvent("req1", "inv1",
			model.NewToolMessage("call_2", "lookup", "two"), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("req1", "inv1",
			testCallMessage(t, native, "pending reasoning", "call_3", "call_4"), ""),
		toolTranscriptTestEvent("req1", "inv1",
			model.NewToolMessage("call_3", "lookup", "three"), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("req1", "inv1",
			model.NewToolMessage("call_4", "lookup", "four"), model.ObjectTypeToolResponse),
	)
}

func TestContentRequestProcessor_SummaryCutoffSummarizesCompletedNativePrefix(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	user := model.NewUserMessage("run every lookup")
	// The summary covers both completed rounds; the pending round follows it.
	cutoff := summaryHistoryCutoffFromTime(base.Add(5500 * time.Millisecond))
	project := func(native bool) []model.Message {
		events := persistTestEvents(t, nativeLongInvocationEvents(t, base, native))
		inv := testInvocation(events, "inv1", "req1", user)
		return NewContentRequestProcessor().getIncrementMessagesAfterCutoff(inv, nil, cutoff)
	}

	native := project(true)
	require.Equal(t, project(false), withoutProviderData(native),
		"a cutoff outside native rounds must keep the legacy projection")

	counts := toolCallIDOccurrences(native)
	require.Zero(t, counts["call_1"], "the summarized prefix must not be replayed")
	require.LessOrEqual(t, counts["call_2"], 1)
	var pending *model.Message
	for i := range native {
		if len(native[i].ToolCalls) == 2 {
			pending = &native[i]
		}
	}
	require.NotNil(t, pending, "the pending native round must stay in the request")
	require.Equal(t, "pending reasoning", pending.ReasoningContent)
	require.Equal(t, []string{"call_3", "call_4"},
		[]string{pending.ToolCalls[0].ID, pending.ToolCalls[1].ID})
	requireTestProviderData(t, *pending)
	last := native[len(native)-2:]
	require.Equal(t, "call_3", last[0].ToolID)
	require.Equal(t, "call_4", last[1].ToolID)
}

func TestContentRequestProcessor_SummaryCutoffRestoresOriginalNativeRecord(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	user := model.NewUserMessage("run both lookups")
	history := func(native bool) []event.Event {
		return timedTestEvents(base,
			toolTranscriptTestEvent("req1", "inv1", user, ""),
			toolTranscriptTestEvent("req1", "inv1",
				testCallMessage(t, native, "pending reasoning", "call_1", "call_2"), ""),
			toolTranscriptTestEvent("req1", "inv1",
				model.NewToolMessage("call_1", "lookup", "first result"), model.ObjectTypeToolResponse),
			toolTranscriptTestEvent("req1", "inv1",
				model.NewToolMessage("call_2", "lookup", "second result"), model.ObjectTypeToolResponse),
		)
	}
	project := func(native bool, cutoff time.Duration) []model.Message {
		events := persistTestEvents(t, history(native))
		inv := testInvocation(events, "inv1", "req1", user)
		return NewContentRequestProcessor().getIncrementMessagesAfterCutoff(
			inv, nil, summaryHistoryCutoffFromTime(base.Add(cutoff)),
		)
	}

	t.Run("cutoff after the call", func(t *testing.T) {
		legacy := project(false, 2500*time.Millisecond)
		require.Len(t, legacy, 4)
		require.Len(t, legacy[1].ToolCalls, 2)
		require.Empty(t, legacy[1].ReasoningContent,
			"legacy history restores the call without its reasoning")

		requireNativeRoundIntact(t, project(true, 2500*time.Millisecond))
	})

	t.Run("cutoff inside the results", func(t *testing.T) {
		legacy := project(false, 3500*time.Millisecond)
		require.Len(t, legacy, 3, "legacy history restores a minimal call")
		require.Len(t, legacy[1].ToolCalls, 1)
		require.Equal(t, "call_2", legacy[1].ToolCalls[0].ID)

		native := project(true, 3500*time.Millisecond)
		requireNativeRoundIntact(t, native)
	})
}

// A restored native batch and the latest covered round can own different
// choices of the same stored event. Neither selection may overwrite the other.
func TestSummaryRestoresSharedNativeAndOrdinaryResults(t *testing.T) {
	base := time.Unix(1700000000, 0)
	user := model.NewUserMessage("run lookups")
	result := func(id string) event.Event {
		return toolTranscriptTestEvent("req", "inv",
			model.NewToolMessage(id, "lookup", id), model.ObjectTypeToolResponse)
	}
	shared := result("ordinary")
	shared.Choices = append(shared.Choices, result("native-one").Choices[0])
	events := timedTestEvents(base,
		toolTranscriptTestEvent("req", "inv", user, ""),
		toolTranscriptTestEvent("req", "inv", testCallMessage(t, true, "", "native-one", "native-two"), ""),
		toolTranscriptTestEvent("req", "inv", testCallMessage(t, false, "", "ordinary"), ""),
		shared, result("native-two"),
	)
	inv := testInvocation(persistTestEvents(t, events), "inv", "req", user)
	cutoff := summaryHistoryCutoffFromTime(events[4].Timestamp)
	msgs := NewContentRequestProcessor().getIncrementMessagesAfterCutoff(inv, nil, cutoff)
	var results []string
	for _, msg := range msgs {
		if msg.Role == model.RoleTool {
			results = append(results, msg.Content)
		}
	}
	require.Equal(t, []string{"ordinary", "native-one", "native-two"}, results)
}

// requireNativeRoundIntact checks that the original two-call native record is
// followed by both of its results.
func requireNativeRoundIntact(t *testing.T, messages []model.Message) {
	t.Helper()
	require.Len(t, messages, 4)
	require.Equal(t, model.RoleUser, messages[0].Role)
	record := messages[1]
	require.Len(t, record.ToolCalls, 2)
	require.Equal(t, "call_1", record.ToolCalls[0].ID)
	require.Equal(t, "call_2", record.ToolCalls[1].ID)
	require.Equal(t, "pending reasoning", record.ReasoningContent)
	requireTestProviderData(t, record)
	require.Equal(t, "call_1", messages[2].ToolID)
	require.Equal(t, "first result", messages[2].Content)
	require.Equal(t, "call_2", messages[3].ToolID)
	require.Equal(t, "second result", messages[3].Content)
}

func TestPendingNativeToolRoundStart(t *testing.T) {
	native := testCallMessage(t, true, "reasoning", "call_1", "call_2")
	legacy := testCallMessage(t, false, "reasoning", "call_1", "call_2")
	result1 := model.NewToolMessage("call_1", "lookup", "one")
	result2 := model.NewToolMessage("call_2", "lookup", "two")
	user := model.NewUserMessage("question")

	pending := []model.Message{user, native, result1, result2}
	require.Equal(t, 1, pendingNativeToolRoundStart(pending, 3),
		"a limit inside the pending native round keeps the whole record")
	require.Equal(t, 1, pendingNativeToolRoundStart(pending, 4),
		"a limit after skipped orphan results keeps the pending record")
	require.Equal(t, 0, pendingNativeToolRoundStart(pending, 0))

	legacyPending := []model.Message{user, legacy, result1, result2}
	require.Equal(t, 3, pendingNativeToolRoundStart(legacyPending, 3),
		"legacy history keeps the ordinary limit")

	completed := []model.Message{user, native, result1, result2, model.NewAssistantMessage("done")}
	require.Equal(t, 3, pendingNativeToolRoundStart(completed, 3),
		"a completed native round stays subject to the ordinary limit")

	require.Equal(t, 1, pendingNativeToolRoundStart([]model.Message{user, native}, 2),
		"a native call without results yet is still pending")
	require.Equal(t, 1, pendingNativeToolRoundStart([]model.Message{result1}, 1))
	require.Zero(t, pendingNativeToolRoundStart(nil, 0))
}

func TestContentRequestProcessor_MaxHistoryRunsBoundsCompletedNativeRounds(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var events []event.Event
	for i := 1; i <= 20; i++ {
		requestID := fmt.Sprintf("req%d", i)
		invocationID := fmt.Sprintf("inv%d", i)
		callID := fmt.Sprintf("call_%d", i)
		events = append(events,
			toolTranscriptTestEvent(requestID, invocationID,
				model.NewUserMessage(fmt.Sprintf("question %d", i)), ""),
			toolTranscriptTestEvent(requestID, invocationID,
				testCallMessage(t, true, "reasoning", callID), ""),
			toolTranscriptTestEvent(requestID, invocationID,
				model.NewToolMessage(callID, "lookup", "result"), model.ObjectTypeToolResponse),
			toolTranscriptTestEvent(requestID, invocationID,
				testTextMessage(t, true, fmt.Sprintf("answer %d", i)), ""),
		)
	}
	current := model.NewUserMessage("question 21")
	events = append(events,
		toolTranscriptTestEvent("req21", "inv21", current, ""),
		toolTranscriptTestEvent("req21", "inv21",
			testCallMessage(t, true, "pending reasoning", "call_21a", "call_21b"), ""),
		toolTranscriptTestEvent("req21", "inv21",
			model.NewToolMessage("call_21a", "lookup", "a"), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("req21", "inv21",
			model.NewToolMessage("call_21b", "lookup", "b"), model.ObjectTypeToolResponse),
	)
	events = timedTestEvents(base, events...)

	for _, maxRuns := range []int{1, 2, 3, 6} {
		t.Run(fmt.Sprintf("max %d", maxRuns), func(t *testing.T) {
			processor := NewContentRequestProcessor(WithMaxHistoryRuns(maxRuns))
			inv := testInvocation(events, "inv21", "req21", current)
			got := processor.getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})

			require.LessOrEqual(t, len(got), max(maxRuns, 3),
				"only the pending native round may extend the limit")
			pendingIndex := len(got) - 3
			record := got[pendingIndex]
			require.Len(t, record.ToolCalls, 2)
			require.Equal(t, "pending reasoning", record.ReasoningContent)
			requireTestProviderData(t, record)
			require.Equal(t, "call_21a", got[pendingIndex+1].ToolID)
			require.Equal(t, "call_21b", got[pendingIndex+2].ToolID)
			for _, msg := range got[:pendingIndex] {
				require.NotEqual(t, model.RoleTool, msg.Role,
					"completed rounds must not leave orphaned results")
			}
		})
	}
}

type interruptedRoundModel struct {
	mockModel
}

func (*interruptedRoundModel) Info() model.Info {
	return model.Info{Name: testProviderDataModel, ProviderDataProtocol: testProviderDataProvider}
}

func (*interruptedRoundModel) ProjectProviderData(data *model.ProviderData) (model.Message, error) {
	msg := model.NewAssistantMessage("")
	err := json.Unmarshal(data.Payload, &msg.ToolCalls)
	return msg, err
}

func interruptedTestCall(t *testing.T, ids ...string) model.Message {
	t.Helper()
	msg := testCallMessage(t, true, "", ids...)
	raw, err := json.Marshal(msg.ToolCalls)
	require.NoError(t, err)
	msg.ProviderData.Payload = raw
	return msg
}

func TestNativeLateToolResultKeepsNewUserTurn(t *testing.T) {
	next := model.NewUserMessage("new question")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", interruptedTestCall(t, "a", "b"), ""),
		toolTranscriptTestEvent("r2", "i2", next, ""),
		// A recovery worker may save the original call ID under a new invocation.
		toolTranscriptTestEvent("worker", "late-writer", model.NewToolMessage("b", "lookup", "late result"), model.ObjectTypeToolResponse),
	)
	events[0].Choices[0].Message.ToolCalls = nil // Wire IDs remain in the native record.
	events[1].Author = "user"
	inv := testInvocation(events, "i2", "r2", next)
	inv.Model = &interruptedRoundModel{}
	processor := NewContentRequestProcessor(WithMaxHistoryRuns(3))
	history := processor.getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Len(t, history.messages, 4)
	require.Equal(t, events[0].Choices[0].Message, history.messages[0])
	require.Equal(t, events[2].Choices[0].Message, history.messages[1])
	require.Equal(t, events[2].ID, history.items[1].EffectiveEvent.ID)
	require.True(t, history.items[1].Boundary.IsZero(), "moving a real result must not summarize the intervening user input")
	require.Equal(t, "a", history.messages[2].ToolID)
	require.Contains(t, history.messages[2].Content, "unknown")
	require.True(t, history.items[2].Boundary.IsZero(), "a placeholder cannot advance the stored summary cutoff")
	require.Equal(t, next, history.messages[3])

	processor = NewContentRequestProcessor(WithMaxHistoryRuns(2))
	trimmed := processor.getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Equal(t, []model.Message{next}, trimmed.messages, "a truncated call must take its real result with it")
}

func TestInterruptedToolResultsExtendRetainedWindow(t *testing.T) {
	call := interruptedTestCall(t, "a", "b", "c")
	result := model.NewToolMessage("a", "lookup", "real result")
	next := model.NewUserMessage("follow up")
	events := timedTestEvents(time.Now().UTC(),
		toolTranscriptTestEvent("r1", "i1", model.NewUserMessage("first question"), ""),
		toolTranscriptTestEvent("r1", "i1", call, ""),
		toolTranscriptTestEvent("r1", "i1", result, model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("r2", "i2", next, ""),
	)
	events[0].Author, events[3].Author = "user", "user"
	before := persistTestEvents(t, events)
	inv := testInvocation(events, "i2", "r2", next)
	inv.Model = &interruptedRoundModel{}
	p := NewContentRequestProcessor(WithMaxHistoryRuns(3))
	got := p.getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Len(t, got, 5)
	require.Equal(t, []model.Message{call, result}, got[:2])
	for i, id := range []string{"b", "c"} {
		require.Equal(t, model.RoleTool, got[i+2].Role)
		require.Equal(t, id, got[i+2].ToolID)
		require.Contains(t, got[i+2].Content, "unknown")
	}
	require.Equal(t, next, got[4])
	require.Equal(t, before, inv.Session.Events)
}

func TestInterruptedToolProjectionFailure(t *testing.T) {
	for _, stage := range []string{"bind", "reproject"} {
		t.Run(stage, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			previous := log.Default
			log.Default = zap.New(core).Sugar()
			t.Cleanup(func() { log.Default = previous })
			call := interruptedTestCall(t, "original")
			invalid := *call.ProviderData
			invalid.Payload = json.RawMessage(`{"private_tool_argument":true}`)
			var opts []ContentOption
			if stage == "bind" {
				call.ProviderData = &invalid
			} else {
				opts = append(opts, WithEventMessageProjector(func(_ *agent.Invocation, _ event.Event, msg model.Message) model.Message {
					if msg.ProviderData != nil {
						msg.ProviderData = &invalid
					}
					return msg
				}))
			}
			events := timedTestEvents(time.Now().UTC(), toolTranscriptTestEvent("r1", "i1", call, ""))
			next := model.NewUserMessage("follow up")
			inv := testInvocation(events, "i2", "r2", next)
			inv.Model = &interruptedRoundModel{}
			got := NewContentRequestProcessor(opts...).getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
			require.Len(t, got, 2)
			require.Equal(t, &invalid, got[0].ProviderData)
			require.Equal(t, next, got[1])
			entries := logs.FilterMessageSnippet("Interrupted tool history projection failed").All()
			require.Len(t, entries, 1)
			require.Equal(t, fmt.Sprintf("Interrupted tool history projection failed: stage=%s event_id=%q protocol=%q",
				stage, events[0].ID, testProviderDataProvider), entries[0].Message)
		})
	}
}

func TestLateResultsFromTwoSupersededRounds(t *testing.T) {
	callA, callB := interruptedTestCall(t, "a"), interruptedTestCall(t, "b")
	resultA, resultB := model.NewToolMessage("a", "lookup", "one"), model.NewToolMessage("b", "lookup", "two")
	userB, userC := model.NewUserMessage("second question"), model.NewUserMessage("third question")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", callA, ""),
		toolTranscriptTestEvent("r2", "i2", userB, ""),
		toolTranscriptTestEvent("r2", "i2", callB, ""),
		toolTranscriptTestEvent("r1", "i1", resultA, model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("r3", "i3", userC, ""),
		toolTranscriptTestEvent("r2", "i2", resultB, model.ObjectTypeToolResponse),
	)
	events[1].Author, events[4].Author = "user", "user"
	inv := testInvocation(events, "i3", "r3", userC)
	inv.Model = &interruptedRoundModel{}
	got := NewContentRequestProcessor().getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Equal(t, []model.Message{callA, resultA, userB, callB, resultB, userC}, got)
}

func TestCompleteResponsesRoundPreservesBothResultEvents(t *testing.T) {
	results := []model.Message{model.NewToolMessage("b", "lookup", ""), model.NewToolMessage("a", "lookup", "value")}
	next := model.NewUserMessage("continue")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", interruptedTestCall(t, "a", "b"), ""),
		toolTranscriptTestEvent("r1", "i1", results[0], model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("r1", "i1", results[1], model.ObjectTypeToolResponse),
	)
	inv := testInvocation(events, "i2", "r2", next)
	inv.Model = &interruptedRoundModel{}
	history := NewContentRequestProcessor().getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Len(t, history.messages, 4)
	require.Equal(t, results, history.messages[1:3])
	for i := 1; i <= 2; i++ {
		require.Equal(t, events[i].ID, history.items[i].EffectiveEvent.ID)
		require.Equal(t, events[i].ID, history.items[i].Boundary.EventID)
	}
}

func TestInterruptedNativeReplyWithoutDisplayToolCalls(t *testing.T) {
	// AfterModel may clear the display calls before the event is saved. The
	// native record still owns the IDs that the next request has to answer.
	call := interruptedTestCall(t, "a", "b")
	call.ToolCalls = nil
	next := model.NewUserMessage("continue")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", call, ""),
		toolTranscriptTestEvent("r2", "i2", next, ""),
	)
	events[1].Author = "user"
	inv := testInvocation(events, "i2", "r2", next)
	inv.Model = &interruptedRoundModel{}
	msgs := NewContentRequestProcessor().getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Len(t, msgs, 4)
	require.Empty(t, msgs[0].ToolCalls)
	require.Equal(t, "a", msgs[1].ToolID)
	require.Equal(t, "b", msgs[2].ToolID)
	require.Equal(t, next, msgs[3])
}

func TestLateNativeCallFromSupersededUserTurn(t *testing.T) {
	first := model.NewUserMessage("first question")
	next := model.NewUserMessage("new question")
	oldCall := interruptedTestCall(t, "old-call")
	currentCall := interruptedTestCall(t, "current-call")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", first, ""),
		toolTranscriptTestEvent("r2", "i2", next, ""),
		toolTranscriptTestEvent("r1", "i1", oldCall, ""),
		toolTranscriptTestEvent("r2", "i2", currentCall, ""),
	)
	events[0].Author = "user"
	events[1].Author = "user"
	inv := testInvocation(events, "i2", "r2", next)
	inv.Model = &interruptedRoundModel{}
	got := NewContentRequestProcessor().getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Len(t, got, 5)
	require.Equal(t, []model.Message{first, next, oldCall}, got[:3])
	require.Equal(t, "old-call", got[3].ToolID)
	require.Contains(t, got[3].Content, "unknown")
	require.Equal(t, currentCall, got[4], "the active call must stay pending")
}

func TestEmptyResumeInputKeepsNativeTailPending(t *testing.T) {
	user := toolTranscriptTestEvent("r1", "i1", model.NewUserMessage("earlier question"), "")
	user.Author = "user"
	call := interruptedTestCall(t, "pending")
	tail := toolTranscriptTestEvent("r2", "i2", call, "")
	for _, events := range [][]event.Event{{tail}, {user, tail}} {
		inv := testInvocation(timedTestEvents(time.Now(), events...), "i3", "r3", model.NewUserMessage(""))
		inv.RunOptions.Resume = true
		inv.Model = &interruptedRoundModel{}
		got := NewContentRequestProcessor().getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
		require.Len(t, got, len(events))
		require.Equal(t, call, got[len(got)-1])
	}
}

func TestNestedInputKeepsParentCallPending(t *testing.T) {
	user := toolTranscriptTestEvent("shared", "parent", model.NewUserMessage("start"), "")
	user.Author = "user"
	call := interruptedTestCall(t, "delegate")
	parentCall := toolTranscriptTestEvent("shared", "parent", call, "")
	childInput := toolTranscriptTestEvent("shared", "child", model.NewUserMessage("delegated task"), "")
	childInput.Author, childInput.ParentInvocationID = "user", "parent"
	events := timedTestEvents(time.Now(), user, parentCall, childInput)
	p := NewContentRequestProcessor()
	parent := testInvocation(events, "parent", "shared", user.Choices[0].Message)
	child := parent.Clone(agent.WithInvocationID("child"), agent.WithInvocationMessage(childInput.Choices[0].Message))
	resume := testInvocation(events, "resume", "new-request", model.Message{})
	resume.RunOptions.Resume = true
	for _, inv := range []*agent.Invocation{child, resume} {
		inv.Model = &interruptedRoundModel{}
		got := p.getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
		require.Contains(t, got, call)
		for _, msg := range got {
			require.NotEqual(t, model.RoleTool, msg.Role, "a delegated input cannot supersede the parent call")
		}
	}

	next := testInvocation(events, "new-user-turn", "shared", model.NewUserMessage("continue"))
	next.Model = &interruptedRoundModel{}
	got := p.getIncrementMessagesAfterCutoff(next, nil, summaryHistoryCutoff{})
	require.Equal(t, "delegate", got[2].ToolID, "a new user turn can reuse an application-supplied request ID")
	require.Contains(t, got[2].Content, "unknown")
}

func TestInterruptedToolOutputsFollowProjectedNativePayload(t *testing.T) {
	next := model.NewUserMessage("follow up")
	call := interruptedTestCall(t, "original")
	events := timedTestEvents(time.Now(), toolTranscriptTestEvent("r1", "i1", call, ""))
	inv := testInvocation(events, "i2", "r2", next)
	inv.Model = &interruptedRoundModel{}
	edited := interruptedTestCall(t, "edited")
	processor := NewContentRequestProcessor(WithEventMessageProjector(func(_ *agent.Invocation, _ event.Event, msg model.Message) model.Message {
		if msg.ProviderData != nil {
			msg.ProviderData = edited.ProviderData
		}
		return msg
	}))
	got := processor.getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Len(t, got.messages, 3)
	require.Equal(t, "edited", got.messages[1].ToolID)
	require.Contains(t, got.messages[1].Content, "unknown")
	require.Equal(t, next, got.messages[2])
}

func TestInterruptedNativeWindowUsesProjectedCalls(t *testing.T) {
	call := interruptedTestCall(t, "original")
	result := model.NewToolMessage("original", "lookup", "result")
	next := model.NewUserMessage("follow up")
	events := timedTestEvents(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		toolTranscriptTestEvent("r1", "i1", call, ""),
		toolTranscriptTestEvent("r1", "i1", result, model.ObjectTypeToolResponse),
	)
	before := persistTestEvents(t, events)
	inv := testInvocation(events, "i2", "r2", next)
	inv.Model = &interruptedRoundModel{}
	edited := interruptedTestCall(t, "edited")
	processor := NewContentRequestProcessor(
		WithMaxHistoryRuns(2),
		WithEventMessageProjector(func(_ *agent.Invocation, _ event.Event, msg model.Message) model.Message {
			if msg.ProviderData != nil {
				msg.ProviderData = edited.ProviderData
			}
			if msg.Role == model.RoleTool {
				msg.ToolID = "edited"
			}
			return msg
		}),
	)

	got := processor.getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Equal(t, []model.Message{next}, got.messages,
		"trimming a projected call must also trim its projected result")
	require.Equal(t, before, inv.Session.Events, "projection must not change the session")
}

func TestInterruptedNativeOutputPairingUsesIDs(t *testing.T) {
	calls := testToolCalls("kept", "pending")
	results := map[string]int{"kept": 1, "different": 2}
	missing := missingResponsesToolResults(calls, 0, results)
	require.Len(t, missing, 1)
	require.Equal(t, "pending", missing[0].ToolID)
	require.Contains(t, missing[0].Content, "unknown")
}

func TestContentRequestProcessor_IncompletePerCallNativeRoundStaysIntact(t *testing.T) {
	newEvents := func(native bool) []event.Event {
		call := toolTranscriptTestEvent("req1", "inv1",
			testCallMessage(t, native, "reasoning", "call_1", "call_2"), "")
		result := toolTranscriptTestEvent("req1", "inv1",
			model.NewToolMessage("call_1", "lookup", "one"), model.ObjectTypeToolResponse)
		toolresultround.Mark(&result, true)
		return []event.Event{call, result}
	}
	processor := NewContentRequestProcessor()

	legacy := processor.rearrangeAsyncFuncRespHist(newEvents(false))
	for _, evt := range legacy {
		require.Empty(t, evt.Response.Choices[0].Message.ToolCalls,
			"legacy history strips an incomplete per-call round")
	}

	native := processor.rearrangeAsyncFuncRespHist(newEvents(true))
	require.Len(t, native, 2)
	record := native[0].Response.Choices[0].Message
	require.Len(t, record.ToolCalls, 2,
		"a native record keeps every call so the adapter can reject the gap")
	requireTestProviderData(t, record)
	require.Equal(t, "call_1", native[1].Response.Choices[0].Message.ToolID)
}

func TestContentRequestProcessor_NativeHistoryKeepsLegacyCompaction(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	large := strings.Repeat("large tool output ", 200)
	history := func(native bool) []event.Event {
		return timedTestEvents(base,
			toolTranscriptTestEvent("req1", "inv1", model.NewUserMessage("first"), ""),
			toolTranscriptTestEvent("req1", "inv1",
				testCallMessage(t, native, "first reasoning", "call_1"), ""),
			toolTranscriptTestEvent("req1", "inv1",
				model.NewToolMessage("call_1", "lookup", large), model.ObjectTypeToolResponse),
			toolTranscriptTestEvent("req1", "inv1", testTextMessage(t, native, "first answer"), ""),
			toolTranscriptTestEvent("req2", "inv2", model.NewUserMessage("second"), ""),
			toolTranscriptTestEvent("req2", "inv2",
				testCallMessage(t, native, "second reasoning", "call_2"), ""),
			toolTranscriptTestEvent("req2", "inv2",
				model.NewToolMessage("call_2", "lookup", large), model.ObjectTypeToolResponse),
		)
	}
	project := func(native bool) []model.Message {
		processor := NewContentRequestProcessor(
			WithEnableContextCompaction(true),
			WithContextCompactionKeepRecentRequests(0),
			WithContextCompactionToolResultMaxTokens(10),
			WithContextCompactionOversizedToolResultMaxTokens(50),
		)
		inv := testInvocation(history(native), "inv2", "req2", model.NewUserMessage("second"))
		return processor.getIncrementMessagesAfterCutoff(inv, nil, summaryHistoryCutoff{})
	}

	legacy := project(false)
	native := project(true)
	require.Equal(t, legacy, withoutProviderData(native))
	var compacted int
	for _, msg := range native {
		if msg.Role == model.RoleTool && msg.Content != large {
			compacted++
		}
		if msg.Role == model.RoleAssistant {
			requireTestProviderData(t, msg)
		}
	}
	require.Positive(t, compacted, "native histories must still compact tool results")
}

func TestCompactResumeToolRoundKeepsNativeArguments(t *testing.T) {
	arguments := []byte(`{"q":"` + strings.Repeat("argument ", 200) + `"}`)
	native := testCallMessage(t, true, "reasoning", "call_1")
	native.ToolCalls[0].Function.Arguments = arguments
	bindTestProviderData(t, &native)
	legacy := testCallMessage(t, false, "reasoning", "call_1")
	legacy.ToolCalls[0].Function.Arguments = arguments
	large := strings.Repeat("large tool output ", 200)
	tail := func(call model.Message) map[int]event.Event {
		return map[int]event.Event{
			0: toolTranscriptTestEvent("req1", "inv1", call, ""),
			1: toolTranscriptTestEvent("req1", "inv1",
				model.NewToolMessage("call_1", "lookup", large), model.ObjectTypeToolResponse),
		}
	}
	cfg := normalizeContextCompactionConfig(ContextCompactionConfig{
		Enabled:             true,
		ToolResultMaxTokens: 10,
	})

	legacyTail := compactResumeToolRound(context.Background(), tail(legacy), cfg)
	require.NotEqual(t, arguments,
		[]byte(legacyTail[0].Response.Choices[0].Message.ToolCalls[0].Function.Arguments),
		"legacy resume tails compact oversized arguments")

	nativeTail := compactResumeToolRound(context.Background(), tail(native), cfg)
	record := nativeTail[0].Response.Choices[0].Message
	require.Equal(t, arguments, []byte(record.ToolCalls[0].Function.Arguments))
	requireTestProviderData(t, record)
	require.NotEqual(t, large, nativeTail[1].Response.Choices[0].Message.Content,
		"native resume tails still compact tool results")
}
