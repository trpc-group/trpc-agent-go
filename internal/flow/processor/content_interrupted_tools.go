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
	"bytes"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// Among provider-native records, only Responses supports missing outputs.
// A matching protocol and model name alone do not define how another adapter
// represents a missing result.
const (
	responsesHistoryProtocol = "openai.responses"

	interruptedToolMissingResult = "No result is available for this tool call. " +
		"The previous run may have been interrupted before the result was recorded. " +
		"The tool may already have run, and its outcome is unknown."

	longRunningToolMissingResult = "No result is available for this long-running tool call yet. " +
		"The tool may still be running, and its outcome is unknown."
)

type projectNativeCalls func(*model.ProviderData) (model.Message, error)

func responsesHistoryProjector(m model.Model, req *model.Request) projectNativeCalls {
	projector, ok := m.(model.ProviderDataProjector)
	if !ok || m.Info().ProviderDataProtocol != responsesHistoryProtocol {
		return nil
	}
	if projector, ok := m.(model.ProviderDataRequestProjector); ok && req != nil {
		return func(data *model.ProviderData) (model.Message, error) {
			return projector.ProjectProviderDataWithRequest(req, data)
		}
	}
	return projector.ProjectProviderData
}

type nativeToolRoundBinding struct {
	source  *model.ProviderData
	display []model.ToolCall
	native  []model.ToolCall
}

type nativeToolRoundBindings map[string]nativeToolRoundBinding

// Only the last assistant reply of an older invocation can be interrupted.
// Ordinary calls already carry their wire IDs. For Responses, bind the native
// calls on the detached snapshot and keep the display for projection.
func (p *ContentRequestProcessor) bindToolRounds(
	inv *agent.Invocation, filter string, events []event.Event, project projectNativeCalls,
) (nativeToolRoundBindings, map[string]bool) {
	turns := p.visibleUserTurns(inv, filter, events)
	if turns.latestID == "" {
		return nil, nil
	}
	ordinary := make(map[string]bool)
	seenReply := make(map[string]bool)
	rounds := make(nativeToolRoundBindings)
	seenNativeReply := make(map[string]bool)
	for i := len(events) - 1; i >= 0; i-- {
		evt := &events[i]
		if !p.canMatchToolRound(*evt, inv, filter) || !turns.supersedes(evt, i) {
			continue
		}
		if len(evt.Choices) != 1 || p.omitsSyntheticErrorEvent(evt) {
			continue
		}
		msg := &evt.Choices[0].Message
		if msg.Role != model.RoleAssistant {
			continue
		}
		if !seenReply[evt.InvocationID] && evt.Choices[0].Delta.ProviderData == nil &&
			ordinaryResultIndexes(msg, nil) != nil {
			ordinary[evt.ID] = true
		}
		seenReply[evt.InvocationID] = true
		if project == nil || evt.ParentInvocationID != "" || seenNativeReply[evt.InvocationID] ||
			msg.ProviderData == nil || msg.ProviderData.Protocol != responsesHistoryProtocol {
			continue
		}
		seenNativeReply[evt.InvocationID] = true
		native, err := project(msg.ProviderData)
		if err != nil {
			log.Debugf("Interrupted tool history projection failed: stage=bind event_id=%q protocol=%q", evt.ID, msg.ProviderData.Protocol)
			continue
		}
		if len(native.ToolCalls) == 0 {
			continue
		}
		rounds[evt.ID] = nativeToolRoundBinding{source: msg.ProviderData, display: msg.ToolCalls, native: native.ToolCalls}
		msg.ToolCalls = native.ToolCalls
	}
	return rounds, ordinary
}

// The async matcher places real results next to their call. Match only
// within that batch because IDs can be reused in later turns. Leave an
// ambiguous batch or a projector's unmatched output to the usual sanitizer.
func ordinaryResultIndexes(msg *model.Message, results []model.Message) map[string]int {
	if msg.Role != model.RoleAssistant || msg.ProviderData != nil ||
		len(msg.ToolCalls) == 0 || len(results) > len(msg.ToolCalls) {
		return nil
	}
	if len(results) == len(msg.ToolCalls) {
		ordered := true
		for i, result := range results {
			if result.ToolID != msg.ToolCalls[i].ID {
				ordered = false
				break
			}
		}
		if ordered {
			return nil
		}
	}
	indexes := make(map[string]int, len(msg.ToolCalls))
	for _, call := range msg.ToolCalls {
		if _, duplicate := indexes[call.ID]; duplicate || strings.TrimSpace(call.ID) == "" {
			return nil
		}
		indexes[call.ID] = -1
	}
	for i, result := range results {
		if index, ok := indexes[result.ToolID]; !ok || index >= 0 || result.ProviderData != nil {
			return nil
		}
		indexes[result.ToolID] = i
	}
	return indexes
}

// Only a top-level user turn can supersede a pending round. AgentTool
// input and an empty resume must leave the active root's calls pending.
type userTurnIndex struct {
	activeID    string
	latestID    string
	latestIndex int
	users       map[string]bool
	parents     map[string]string
}

func (p *ContentRequestProcessor) visibleUserTurns(
	inv *agent.Invocation, filter string, events []event.Event,
) userTurnIndex {
	root := inv
	for root.GetParentInvocation() != nil {
		root = root.GetParentInvocation()
	}
	turns := userTurnIndex{
		activeID: root.InvocationID,
		users:    make(map[string]bool),
		parents:  make(map[string]string),
	}
	for i := range events {
		evt := &events[i]
		if evt.ParentInvocationID != "" {
			turns.parents[evt.InvocationID] = evt.ParentInvocationID
		}
		if isUserTurnEvent(evt) && p.canMatchToolRound(*evt, inv, filter) {
			turns.users[evt.InvocationID] = true
			turns.latestID, turns.latestIndex = evt.InvocationID, i
		}
	}
	// Runner may provide its new input before it appears in the snapshot.
	if root == inv && inv.Message.Role == model.RoleUser && model.HasPayload(inv.Message) && !turns.users[inv.InvocationID] {
		turns.latestID, turns.latestIndex = inv.InvocationID, len(events)
	}
	return turns
}

func (turns userTurnIndex) supersedes(evt *event.Event, index int) bool {
	if evt.ID == "" || evt.InvocationID == "" {
		return false
	}
	// Bound the walk even if a stored parent chain contains a cycle.
	owner := evt.InvocationID
	for depth := 0; turns.parents[owner] != ""; depth++ {
		if depth >= len(turns.parents) {
			return false
		}
		owner = turns.parents[owner]
	}
	// A call recorded after the newer input needs a visible older turn.
	return owner != turns.activeID && owner != turns.latestID &&
		(index < turns.latestIndex || turns.users[owner])
}

func (rounds nativeToolRoundBindings) restoreDisplayCalls(events []event.Event) {
	if len(rounds) == 0 {
		return
	}
	for i := range events {
		evt := &events[i]
		if round, ok := rounds[evt.ID]; ok && eventHasProviderData(*evt) {
			evt.Choices[0].Message.ToolCalls = round.display
		}
	}
}

// The window and result matcher use the wire IDs. The items retain the
// projected display, which is restored before returning the request.
func (rounds nativeToolRoundBindings) useNativeCalls(history projectedHistory, project projectNativeCalls) {
	if len(rounds) == 0 || len(history.messages) != len(history.items) {
		return
	}
	for i, item := range history.items {
		id := item.EffectiveEvent.ID
		round, ok := rounds[id]
		if !ok {
			continue
		}
		data := item.Message.ProviderData
		if data == nil || data.Protocol != round.source.Protocol {
			delete(rounds, id)
			continue
		}
		calls := round.native
		if data != round.source && (data.Model != round.source.Model || !bytes.Equal(data.Payload, round.source.Payload)) {
			msg, err := project(data)
			if err != nil {
				log.Debugf("Interrupted tool history projection failed: stage=reproject event_id=%q protocol=%q", id, data.Protocol)
				delete(rounds, id)
				continue
			}
			calls = msg.ToolCalls
		}
		history.messages[i].ToolCalls = calls
	}
}

func isUserTurnEvent(evt *event.Event) bool {
	return evt.ParentInvocationID == "" && evt.InvocationID != "" && evt.Author == "user" && evt.IsUserMessage()
}

// A result persisted after the next user turn would otherwise be downgraded
// to an orphan by the tool-history sanitizer. Move just that result in the
// request. Normal native rounds retain their original event order.
func (history projectedHistory) withLateToolResults(rounds nativeToolRoundBindings) projectedHistory {
	if len(rounds) == 0 || len(history.items) != len(history.messages) {
		return history
	}
	callSites := uniqueToolCallPositions(history.messages)
	insertAfter := make(map[int][]int)
	moved := make(map[int]bool)
	lastUser := -1
	for i := range history.items {
		item := &history.items[i]
		if isUserTurnEvent(&item.EffectiveEvent) {
			lastUser = i
		}
		msg := item.Message
		if msg.Role != model.RoleTool || msg.ProviderData != nil {
			continue
		}
		call, ok := callSites[msg.ToolID]
		if !ok || call < 0 {
			continue
		}
		delete(callSites, msg.ToolID)
		owner := history.items[call].EffectiveEvent
		if _, superseded := rounds[owner.ID]; !superseded || lastUser <= call || history.items[lastUser].EffectiveEvent.InvocationID == owner.InvocationID {
			continue
		}
		end := call
		for end+1 < len(history.items) && history.messages[end+1].Role == model.RoleTool {
			end++
		}
		insertAfter[end] = append(insertAfter[end], i)
		moved[i] = true
	}
	if len(moved) == 0 {
		return history
	}
	var ordered projectedHistory
	for i, item := range history.items {
		if !moved[i] {
			ordered.messages = append(ordered.messages, history.messages[i])
			ordered.items = append(ordered.items, item)
		}
		for _, index := range insertAfter[i] {
			result := history.items[index]
			// A moved result cannot advance the summary past intervening turns.
			result.Boundary = summaryview.Boundary{}
			ordered.messages = append(ordered.messages, result.Message)
			ordered.items = append(ordered.items, result)
		}
	}
	return ordered
}

func uniqueToolCallPositions(messages []model.Message) map[string]int {
	// The wire call ID also identifies results persisted by a later resume
	// invocation. Ambiguous IDs stay subject to native history validation.
	callSites := make(map[string]int)
	for i, msg := range messages {
		for _, call := range msg.ToolCalls {
			if _, exists := callSites[call.ID]; exists {
				callSites[call.ID] = -1
			} else {
				callSites[call.ID] = i
			}
		}
	}
	return callSites
}

// Add missing outputs only to the selected request history, after windowing and
// compaction. They must neither evict a real message nor be reported as
// compacted successful results.
func (history projectedHistory) withInterruptedToolResults(
	rounds nativeToolRoundBindings, ordinary map[string]bool,
) projectedHistory {
	if (len(rounds) == 0 && len(ordinary) == 0) || len(history.items) != len(history.messages) {
		return history
	}
	// Native histories can contain nested messages between a call and its
	// output. An existing output anywhere after the call answers it, even
	// when the content is empty.
	results := make(map[string]int)
	if len(rounds) > 0 {
		for i, msg := range history.messages {
			if msg.Role == model.RoleTool && msg.ProviderData == nil {
				results[msg.ToolID] = i
			}
		}
	}
	var out projectedHistory
	start := 0
	for i, item := range history.items {
		id := item.EffectiveEvent.ID
		if _, ok := rounds[id]; !ok && !ordinary[id] {
			continue
		}
		next := i + 1
		for next < len(history.items) && history.items[next].Message.Role == model.RoleTool {
			next++
		}
		if ordinary[id] {
			indexes := ordinaryResultIndexes(&history.messages[i], history.messages[i+1:next])
			if indexes == nil {
				continue
			}
			out.messages = append(out.messages, history.messages[start:i+1]...)
			out.items = append(out.items, history.items[start:i+1]...)
			history.appendOrdinaryResults(&out, i, indexes)
			start = next
			continue
		}
		missing := missingResponsesToolResults(history.messages[i].ToolCalls, i, results)
		if len(missing) == 0 {
			continue
		}
		out.messages = append(out.messages, history.messages[start:next]...)
		out.items = append(out.items, history.items[start:next]...)
		// No stored event or summary cutoff corresponds to these outputs.
		appendProjectedHistory(&out, event.Event{}, summaryview.Boundary{}, missing, false)
		start = next
	}
	if start == 0 {
		return history
	}
	out.messages = append(out.messages, history.messages[start:]...)
	out.items = append(out.items, history.items[start:]...)
	return out
}

func missingResponsesToolResults(calls []model.ToolCall, callIndex int, results map[string]int) []model.Message {
	var missing []model.Message
	for _, call := range calls {
		if index, ok := results[call.ID]; !ok || index <= callIndex {
			missing = append(missing, model.NewToolMessage(call.ID, call.Function.Name, interruptedToolMissingResult))
		}
	}
	return missing
}

// Keep the call order for adapters that pair results by position. Real
// results retain their event metadata, even when their payload is empty.
func (history projectedHistory) appendOrdinaryResults(out *projectedHistory, i int, indexes map[string]int) {
	for _, call := range history.messages[i].ToolCalls {
		if offset := indexes[call.ID]; offset >= 0 {
			j := i + 1 + offset
			out.messages = append(out.messages, history.messages[j])
			out.items = append(out.items, history.items[j])
			continue
		}
		content := interruptedToolMissingResult
		if _, ok := history.items[i].EffectiveEvent.LongRunningToolIDs[call.ID]; ok {
			content = longRunningToolMissingResult
		}
		msg := model.NewToolMessage(call.ID, call.Function.Name, content)
		appendProjectedHistory(out, event.Event{}, summaryview.Boundary{}, []model.Message{msg}, false)
	}
}
