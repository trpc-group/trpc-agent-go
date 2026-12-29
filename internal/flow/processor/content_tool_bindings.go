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
	"slices"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// A result event may contain choices for several calls. Resolve ownership
// while all candidates in the visible timeline are present.
type toolBindings map[int][]matchedToolResponseEvent

type toolResultPosition struct{ event, choice, owner int }

type callSlot struct {
	index    int
	answered bool
}

// Each wire ID has its own timeline. A new call may reuse an ID after a
// previous call finished, even within one invocation.
type callHistory struct {
	calls        []*callSlot
	unidentified []int
}

type toolExecution struct{ invocation, request, id string }

func toolResponseMatchesByCallEvent(events []event.Event) toolBindings {
	return toolResponseMatchesByCallEventFiltered(events, nil)
}

func toolResponseMatchesByCallEventFiltered(
	events []event.Event, include func(int, event.Event) bool,
) toolBindings {
	byID := make(map[string]*callHistory)
	direct := make(map[toolExecution]*callSlot)
	native := make(map[string]int)
	var results []toolResultPosition
	for i, evt := range events {
		if include != nil && !include(i, evt) {
			continue
		}
		if source := providerActionCallSource(evt); source != "" {
			native[source] = i
		}
		if evt.IsToolCallResponse() {
			for _, id := range evt.GetToolCallIDs() {
				if byID[id] == nil {
					byID[id] = &callHistory{}
				}
				byID[id].add(i, toolExecution{evt.InvocationID, evt.RequestID, id}, direct)
			}
			continue
		}
		if !evt.IsToolResultResponse() {
			continue
		}
		source, resumed := toolresultround.ResumeSource(&events[i])
		for j, choice := range evt.Choices {
			id := toolResponseIDFromChoice(choice)
			if id == "" {
				continue
			}
			call, marked := providerActionCallIndex(evt, choice, native)
			if !marked {
				h := byID[id]
				if h == nil {
					continue
				}
				if resumed {
					call = h.claimResume(events, source)
				} else if slot, known := direct[toolExecution{evt.InvocationID, evt.RequestID, id}]; known {
					call = slot.claim()
				} else {
					h.unidentified = append(h.unidentified, len(results))
				}
			}
			results = append(results, toolResultPosition{i, j, call})
		}
	}
	// Collect choices in storage order, including external results whose
	// owner became clear only after a direct result arrived.
	for _, h := range byID {
		h.bindUnidentified(results)
	}
	bound := make(toolBindings)
	for _, pos := range results {
		if pos.owner >= 0 {
			bound[pos.owner] = appendToolResponseChoice(bound[pos.owner], pos.event, pos.choice)
		}
	}
	return bound
}

func (h *callHistory) add(index int, key toolExecution, direct map[toolExecution]*callSlot) {
	if n := len(h.calls); n > 0 && h.calls[n-1].index == index {
		return
	}
	slot := &callSlot{index: index}
	h.calls = append(h.calls, slot)
	if key.invocation == "" {
		return
	}
	// Model steps in one execution are sequential. Reusing an ID starts
	// a new direct-result slot even if the earlier output was never saved.
	// Keep the earlier slot in h.calls for explicitly sourced resumes.
	direct[key] = slot
}

// An answered slot remains in the execution index. A second attempt for
// the same call cannot fall through to a different invocation.
func (s *callSlot) claim() int {
	if s.answered {
		return -1
	}
	s.answered = true
	return s.index
}

func (h *callHistory) claimResume(events []event.Event, source string) int {
	for _, slot := range h.calls {
		call := events[slot.index]
		if source != "" && source == call.ID && !eventHasProviderData(call) {
			return slot.claim()
		}
	}
	return -1
}

// Older resumes and external submissions may have only a wire ID. Pair a
// unique remaining call with a unique result, respecting chronological order.
func (h *callHistory) bindUnidentified(results []toolResultPosition) {
	if len(h.unidentified) == 0 {
		return
	}
	calls := slices.DeleteFunc(h.calls, func(c *callSlot) bool { return c.answered })
	for i, result := range h.unidentified {
		at := results[result].event
		if len(calls) == 0 || calls[0].index >= at {
			continue
		}
		if len(calls) > 1 && calls[1].index < at {
			return
		}
		if i+1 < len(h.unidentified) {
			next := results[h.unidentified[i+1]]
			if len(calls) == 1 || calls[1].index >= next.event {
				return // Two competing results for one earlier call.
			}
		}
		results[result].owner = calls[0].index
		calls = calls[1:]
	}
}

// inputCall identifies the batch containing the tool result that started
// this step. Look it up before merging choices from different executions.
// A later step in the same invocation has its own continuation.
func (bound toolBindings) inputCall(events []event.Event, inv *agent.Invocation) *event.Event {
	if inv.Message.Role != model.RoleTool || inv.Message.ToolID == "" || inv.Message.ProviderData != nil {
		return nil
	}
	input := len(events) - 1
	for input >= 0 {
		e := &events[input]
		if e.InvocationID == inv.InvocationID && e.RequestID == inv.RunOptions.RequestID {
			break
		}
		input--
	}
	if input < 0 || !isStrictInvocationMessage(events[input], inv) {
		return nil
	}
	for call, group := range bound {
		for _, result := range group {
			if result.eventIndex != input || !slices.Contains(result.choiceIndices, 0) {
				continue
			}
			if !eventHasProviderData(events[call]) {
				return &events[call]
			}
		}
	}
	return nil
}

// Selection changes positions only. The new event positions are one-based,
// leaving zero for removed events. Choices are kept in their original order.
func (bound toolBindings) selected(positions []int, choices map[int][]int) toolBindings {
	out := make(toolBindings)
	for call, results := range bound {
		target := positions[call] - 1
		if target < 0 {
			continue
		}
		for _, result := range results {
			pos := positions[result.eventIndex] - 1
			if pos < 0 {
				continue
			}
			if kept, ok := choices[result.eventIndex]; ok {
				var indices []int
				for _, j := range result.choiceIndices {
					if index, found := slices.BinarySearch(kept, j); found {
						indices = append(indices, index)
					}
				}
				if len(indices) == 0 {
					continue
				}
				result.choiceIndices = indices
			}
			result.eventIndex = pos
			out[target] = append(out[target], result)
		}
	}
	return out
}

// In the immediate continuation of an AgentTool, the parent needs the
// returned value, not a second copy of the work done by the child. Keep
// results of other calls even when they arrived inside the same interval.
func completedToolChildren(events []event.Event, matches toolBindings) map[int]bool {
	last := len(events) - 1
	if last < 2 || !events[last].IsToolResultResponse() {
		return nil
	}
	for i := last - 1; i >= 0; i-- {
		if isUserTurnEvent(&events[i]) {
			break
		}
		group := matches[i]
		if len(group) == 0 || group[len(group)-1].eventIndex != last {
			continue
		}
		if eventHasProviderData(events[i]) {
			return nil
		}
		return childEvents(events, i, group)
	}
	return nil
}

func childEvents(events []event.Event, call int, group []matchedToolResponseEvent) map[int]bool {
	type trigger struct{ invocation, id string }
	finished := make(map[trigger]int)
	singleCall := len(events[call].GetToolCallIDs()) == 1
	for _, m := range group {
		r := events[m.eventIndex]
		for _, j := range m.choiceIndices {
			finished[trigger{r.InvocationID, toolResponseIDFromChoice(r.Choices[j])}] = m.eventIndex
		}
		if singleCall {
			finished[trigger{r.InvocationID, ""}] = m.eventIndex
		}
	}
	// The child can publish its input before the parent call is persisted.
	first := call
	for first > 0 && events[first-1].ParentInvocationID != "" {
		first--
	}
	hidden := make(map[int]bool)
	children := make(map[string]bool)
	for i := first; i < len(events)-1; i++ {
		e := &events[i]
		if e.ParentInvocationID != "" {
			k := trigger{invocation: e.ParentInvocationID}
			if meta := e.ParentMetadata; meta != nil {
				if meta.TriggerType != event.TriggerTypeToolCall && !children[e.ParentInvocationID] {
					continue
				}
				k.id = meta.TriggerID
			}
			if children[e.ParentInvocationID] || (i < finished[k] && (k.id != "" || i > call)) {
				children[e.InvocationID] = true
				hidden[i] = true
			}
			continue
		}
		// Older sessions may omit parent links on intermediate replies.
		if i > call && intermediateReply(e, &events[call]) {
			hidden[i] = true
		}
	}
	return hidden
}

func intermediateReply(e, call *event.Event) bool {
	if e.IsToolResultResponse() || eventHasProviderData(*e) ||
		len(e.Choices) == 0 || e.Choices[0].Message.Role != model.RoleAssistant {
		return false
	}
	if e.InvocationID == "" && call.InvocationID == "" {
		return e.RequestID == call.RequestID
	}
	return e.InvocationID == call.InvocationID || e.RequestID != "" && e.RequestID == call.RequestID
}
