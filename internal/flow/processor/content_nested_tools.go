//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// An AgentTool can run more than once in parallel, including calls to the
// same agent. The trigger ID distinguishes siblings in the executing run.
type agentToolBranch struct {
	parent  string
	trigger string
}

type toolExecutionWindow struct {
	start, result int
}

// Hide nested work only for the immediate model request after a tool
// returns. Later turns keep their configured branch history.
func latestToolChildren(
	events []event.Event, matches toolMatches,
) map[string]bool {
	tail := latestToolBoundary(events)
	if tail < 0 {
		return nil
	}
	branches, first := completedToolBranches(events, matches, tail)
	if len(branches) == 0 {
		return nil
	}
	children := make(map[string][]string)
	hidden := make(map[string]bool)
	var queue []string
	for i := first; i < len(events)-1; i++ {
		e := &events[i]
		if e.ParentInvocationID == "" || e.InvocationID == "" || hidden[e.InvocationID] {
			continue
		}
		children[e.ParentInvocationID] = append(children[e.ParentInvocationID], e.InvocationID)
		key := agentToolBranch{parent: e.ParentInvocationID}
		if meta := e.ParentMetadata; meta != nil {
			if meta.TriggerType != event.TriggerTypeToolCall {
				continue
			}
			key.trigger = meta.TriggerID
		}
		if w, ok := branches[key]; ok && w.start <= i && i < w.result {
			hidden[e.InvocationID] = true
			queue = append(queue, e.InvocationID)
		}
	}
	// Build links before walking them. Parallel children can be persisted
	// out of order. Mark visited invocations to bound even cyclic histories.
	for len(queue) > 0 {
		for _, id := range children[queue[0]] {
			if !hidden[id] {
				hidden[id] = true
				queue = append(queue, id)
			}
		}
		queue = queue[1:]
	}
	return hidden
}

// Legacy transcripts can lack parent metadata on a nested call. Preserve
// suppression of intermediate assistant messages in that request only when
// the final result is actually bound to a call in the current user turn.
func legacyToolTail(events []event.Event, matches toolMatches) int {
	last := len(events) - 1
	if last < 2 || !events[last].IsToolResultResponse() {
		return -1
	}
	if _, marked := toolresultround.Source(&events[last]); marked {
		return -1
	}
	for i := last - 1; i >= 0; i-- {
		e := &events[i]
		if isUserTurnEvent(e) {
			break
		}
		group := matches[i]
		if len(group) > 0 && group[len(group)-1].eventIndex == last {
			if e.ParentInvocationID == "" && !eventHasProviderData(*e) && sameLegacyToolScope(e, &events[last]) {
				return i
			}
			break
		}
	}
	return -1
}

func isLegacyToolIntermediate(evt, call event.Event) bool {
	if evt.ParentInvocationID != "" || evt.IsToolResultResponse() || eventHasProviderData(evt) ||
		len(evt.Choices) == 0 || evt.Choices[0].Message.Role != model.RoleAssistant {
		return false
	}
	return sameLegacyToolScope(&evt, &call)
}

func sameLegacyToolScope(a, b *event.Event) bool {
	if a.InvocationID == "" && b.InvocationID == "" {
		return a.RequestID == b.RequestID
	}
	return a.InvocationID == b.InvocationID || a.RequestID != "" && a.RequestID == b.RequestID
}

// Only the immediate continuation of an ordinary tool round may hide
// completed branches. A new top-level input bounds the search.
func latestToolBoundary(events []event.Event) int {
	last := len(events) - 1
	if last < 2 || !events[last].IsToolResultResponse() {
		return -1
	}
	for i := last; i >= 0; i-- {
		e := &events[i]
		if isUserTurnEvent(e) || (e.ParentInvocationID == "" && e.IsToolCallResponse()) {
			if !eventHasProviderData(*e) {
				return i
			}
			break
		}
	}
	return -1
}

func completedToolBranches(
	events []event.Event, matches toolMatches, tail int,
) (map[agentToolBranch]toolExecutionWindow, int) {
	branches := make(map[agentToolBranch]toolExecutionWindow)
	// A child can start before Runner persists the parent call. Never
	// search past the preceding top-level event for these early inputs.
	early := tail
	for early > 0 && events[early-1].ParentInvocationID != "" {
		early--
	}
	first := tail
	for callIndex, group := range matches {
		for _, match := range group {
			if match.eventIndex <= tail {
				continue
			}
			call, result := &events[callIndex], &events[match.eventIndex]
			if result.InvocationID == "" || eventHasProviderData(*call) {
				continue
			}
			// A late resumed result may cross a newer user turn. An ordinary
			// result in the same tail can also complete the current call.
			w := toolExecutionWindow{callIndex + 1, match.eventIndex}
			if callIndex == tail && sameToolResultRound(call, result) {
				// Direct executions can start a child before persisting the call.
				w.start = early
			} else if _, marked := toolresultround.Source(result); !marked && callIndex != tail {
				continue
			}
			first = min(first, w.start)
			for _, choice := range match.choiceIndices {
				id := toolResponseIDFromChoice(result.Choices[choice])
				branches[agentToolBranch{result.InvocationID, id}] = w
			}
			// Without trigger metadata only a single-call batch is unambiguous.
			if len(group) == 1 && len(call.GetToolCallIDs()) == 1 {
				branches[agentToolBranch{parent: result.InvocationID}] = toolExecutionWindow{
					start: callIndex + 1, result: match.eventIndex,
				}
			}
		}
	}
	return branches, first
}
