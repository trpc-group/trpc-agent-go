//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package processor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestInterruptedOrdinaryResults(t *testing.T) {
	next := model.NewUserMessage("new question")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", testCallMessage(t, false, "", "a", "b", "c"), ""),
		toolTranscriptTestEvent("r1", "i1", model.NewToolMessage("c", "lookup", ""), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("r1", "i1", model.NewToolMessage("b", "lookup", "saved"), model.ObjectTypeToolResponse),
		toolTranscriptTestEvent("r2", "i2", next, ""),
		toolTranscriptTestEvent("r1", "i1", model.NewToolMessage("a", "lookup", "late"), model.ObjectTypeToolResponse),
	)
	events[0].LongRunningToolIDs = map[string]struct{}{"a": {}}
	events[3].Author = "user"
	for _, i := range []int{1, 2, 4} {
		toolresultround.Mark(&events[i], true)
	}
	p := NewContentRequestProcessor()
	for _, n := range []int{4, 5} {
		inv := testInvocation(events[:n], "i2", "r2", next)
		req := &model.Request{}
		p.ProcessRequest(context.Background(), inv, req, nil)
		require.Len(t, req.Messages, 5)
		require.Equal(t, events[0].Choices[0].Message, req.Messages[0])
		require.Equal(t, "a", req.Messages[1].ToolID)
		if n == 4 {
			require.Contains(t, req.Messages[1].Content, "may still be running")
		} else {
			require.Equal(t, "late", req.Messages[1].Content)
		}
		require.Equal(t, events[2].Choices[0].Message, req.Messages[2])
		require.Equal(t, events[1].Choices[0].Message, req.Messages[3])
		require.Equal(t, next, req.Messages[4])
	}
}

func TestInterruptedOrdinaryTurnBoundary(t *testing.T) {
	old := model.NewUserMessage("old")
	next := model.NewUserMessage("next")
	for _, tc := range []struct {
		name       string
		ids        []string
		input      model.Message
		wantResult bool
	}{
		{"delegated call", []string{"a"}, next, true},
		{"empty resume", []string{"a"}, model.Message{}, false},
		{"duplicate ID", []string{"a", "a"}, next, false},
		{"blank ID", []string{" "}, next, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := timedTestEvents(time.Now(),
				toolTranscriptTestEvent("r1", "root", old, ""),
				toolTranscriptTestEvent("r1", "parent", model.NewAssistantMessage("delegating"), ""),
				toolTranscriptTestEvent("r1", "child", testCallMessage(t, false, "", tc.ids...), ""),
			)
			events[0].Author = "user"
			events[1].ParentInvocationID = "root"
			events[2].ParentInvocationID = "parent"
			inv := testInvocation(events, "i2", "r2", tc.input)
			req := &model.Request{}
			NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)
			var results []model.Message
			for _, msg := range req.Messages {
				if msg.Role == model.RoleTool {
					results = append(results, msg)
				}
			}
			if tc.wantResult {
				require.Len(t, results, 1)
				require.Equal(t, "a", results[0].ToolID)
				require.Contains(t, results[0].Content, "outcome is unknown")
			} else {
				require.Empty(t, results)
			}
		})
	}
}

func TestInterruptedOrdinaryLateResultBoundary(t *testing.T) {
	next := model.NewUserMessage("new question")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", testCallMessage(t, false, "", "a", "b"), ""),
		toolTranscriptTestEvent("r2", "i2", next, ""),
		toolTranscriptTestEvent("r1", "i1", model.NewToolMessage("b", "lookup", "late"), model.ObjectTypeToolResponse),
	)
	events[1].Author = "user"
	toolresultround.Mark(&events[2], true)
	inv := testInvocation(events, "i2", "r2", next)
	p := NewContentRequestProcessor(WithMaxHistoryRuns(3))
	history := p.getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
	require.Len(t, history.messages, 4)
	require.Equal(t, "a", history.messages[1].ToolID)
	require.True(t, history.items[1].Boundary.IsZero())
	require.Equal(t, events[2].Choices[0].Message, history.messages[2])
	require.True(t, history.items[2].Boundary.IsZero())
	require.Equal(t, next, history.messages[3])
	require.Equal(t, events[1].ID, history.items[3].Boundary.EventID)
}

func TestInterruptedOrdinaryResultsStayWithTheirTurn(t *testing.T) {
	next := model.NewUserMessage("second request")
	events := timedTestEvents(time.Now(),
		toolTranscriptTestEvent("r1", "i1", testCallMessage(t, false, "", "id"), ""),
		toolTranscriptTestEvent("r2", "i2", next, ""),
		toolTranscriptTestEvent("r2", "i2", testCallMessage(t, false, "", "id"), ""),
		toolTranscriptTestEvent("r2", "i2", model.NewToolMessage("id", "lookup", "second result"), model.ObjectTypeToolResponse),
	)
	events[1].Author = "user"
	p := NewContentRequestProcessor()
	inv := testInvocation(events, "i2", "r2", next)
	req := &model.Request{}
	p.ProcessRequest(context.Background(), inv, req, nil)
	require.Len(t, req.Messages, 5)
	require.Contains(t, req.Messages[1].Content, "outcome is unknown")
	require.Equal(t, next, req.Messages[2])
	require.Equal(t, "second result", req.Messages[4].Content)
}
