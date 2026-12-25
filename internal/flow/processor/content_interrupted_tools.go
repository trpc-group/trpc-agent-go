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
	"fmt"
	"slices"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// Among native records, only Responses supports request-only unknown outputs.
// A matching protocol and model name alone do not define how another adapter
// represents a missing result.
const responsesHistoryProtocol = "openai.responses"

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

// Bind the last native assistant reply of each superseded invocation if it
// contains function calls. The detached snapshot uses wire IDs for result
// matching and summary boundaries. Keep the stored display for projection.
func (p *ContentRequestProcessor) bindNativeToolRounds(
	inv *agent.Invocation, filter string, events []event.Event, project projectNativeCalls,
) nativeToolRoundBindings {
	if project == nil {
		return nil
	}
	// Only a Runner user turn can supersede a pending round. In particular,
	// an AgentTool's input is not evidence that its parent was interrupted.
	root := inv
	for root.GetParentInvocation() != nil {
		root = root.GetParentInvocation()
	}
	latestUserIndex, latestUserInvocation, userInvocations := p.visibleUserTurns(inv, filter, events)
	if latestUserInvocation == "" {
		return nil
	}
	rounds := make(nativeToolRoundBindings)
	seenNativeReply := make(map[string]bool)
	for i := len(events) - 1; i >= 0; i-- {
		evt := &events[i]
		if !p.canMatchToolRound(*evt, inv, filter) {
			continue
		}
		if evt.ID == "" || evt.InvocationID == "" || evt.ParentInvocationID != "" || evt.InvocationID == root.InvocationID ||
			evt.InvocationID == latestUserInvocation || seenNativeReply[evt.InvocationID] {
			continue
		}
		// A call can arrive after a newer user message. Its own user turn
		// must be visible to identify it as an earlier invocation in that case.
		if i > latestUserIndex && !userInvocations[evt.InvocationID] {
			continue
		}
		msg := responsesAssistantMessage(evt)
		if msg == nil {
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
	return rounds
}

// A completed Responses record is a single assistant choice. Native tool
// results can also carry provider data and must not hide the preceding call.
func responsesAssistantMessage(evt *event.Event) *model.Message {
	if evt.Response == nil || len(evt.Choices) != 1 {
		return nil
	}
	msg := &evt.Choices[0].Message
	if msg.Role != model.RoleAssistant || msg.ProviderData == nil || msg.ProviderData.Protocol != responsesHistoryProtocol {
		return nil
	}
	return msg
}

func (p *ContentRequestProcessor) visibleUserTurns(
	inv *agent.Invocation, filter string, events []event.Event,
) (int, string, map[string]bool) {
	last := -1
	seen := make(map[string]bool)
	for i := range events {
		evt := &events[i]
		if isUserTurnEvent(evt) && p.canMatchToolRound(*evt, inv, filter) {
			seen[evt.InvocationID] = true
			last = i
		}
	}
	// Runner may provide its new input before it appears in the snapshot.
	if inv.GetParentInvocation() == nil && inv.Message.Role == model.RoleUser && model.HasPayload(inv.Message) && !seen[inv.InvocationID] {
		return len(events), inv.InvocationID, seen
	}
	if last >= 0 {
		return last, events[last].InvocationID, seen
	}
	return -1, "", seen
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

// A tool result submitted as input has to follow its original call on the
// wire. If that moves it ahead of later turns, signal its arrival once at
// the end of the request without duplicating the payload or advancing a summary.
func (h projectedHistory) windowWithToolInput(start int, source *event.Event, toolID string) projectedHistory {
	if len(h.items) != len(h.messages) {
		h.messages = h.messages[start:]
		return h
	}
	call, end := h.inputBatch(source, toolID)
	if end > 0 {
		moved := end < len(h.messages)
		// Keep the active batch even when the history limit excludes it.
		// Intervening history outside the window stays excluded.
		if start > end {
			h.messages = slices.Delete(h.messages, end, start)
			h.items = slices.Delete(h.items, end, start)
		}
		start = min(start, call)
		if moved {
			notice := model.NewUserMessage(fmt.Sprintf(
				"The result for tool call %q has just arrived. It appears alongside the earlier call.", toolID))
			appendProjectedHistory(&h, event.Event{}, summaryview.Boundary{}, []model.Message{notice}, false)
		}
	}
	h.messages = h.messages[start:]
	h.items = h.items[start:]
	return h
}

// Confirm that projection retained both the call and the real input.
func (h projectedHistory) inputBatch(source *event.Event, toolID string) (int, int) {
	if source == nil {
		return 0, 0
	}
	for i, item := range h.items {
		if item.EffectiveEvent.ID != source.ID || !slices.ContainsFunc(h.messages[i].ToolCalls,
			func(c model.ToolCall) bool { return c.ID == toolID }) {
			continue
		}
		// Without a stored event ID, require a unique projected call
		// from the same execution before retaining its batch.
		if source.ID == "" && (!sameToolResultRound(*source, item.EffectiveEvent) ||
			uniqueToolCallPositions(h.messages)[toolID] != i) {
			return 0, 0
		}
		end := i + 1
		found := false
		for end < len(h.messages) && h.messages[end].Role == model.RoleTool {
			found = found || h.messages[end].ToolID == toolID
			end++
		}
		if found {
			return i, end
		}
	}
	return 0, 0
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
			if history.fillOrdinaryBatch(&out, start, i, next) {
				start = next
			}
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

const missingResult = "No result is available for this tool call. " +
	"The previous run may have been interrupted before the result was recorded. " +
	"The tool may already have run, and its outcome is unknown."

func missingResponsesToolResults(calls []model.ToolCall, callIndex int, results map[string]int) []model.Message {
	var missing []model.Message
	for _, call := range calls {
		if index, ok := results[call.ID]; !ok || index <= callIndex {
			missing = append(missing, model.NewToolMessage(call.ID, call.Function.Name, missingResult))
		}
	}
	return missing
}

// Only the last visible assistant reply of a superseded turn can need
// repair. A child agent's input or an empty resume does not start a turn.
func (p *ContentRequestProcessor) interruptedCalls(
	events []event.Event, inv *agent.Invocation, filter string,
) map[string]bool {
	last, latest, users := p.visibleUserTurns(inv, filter, events)
	if latest == "" {
		return nil
	}
	root := inv
	for root.GetParentInvocation() != nil {
		root = root.GetParentInvocation()
	}
	parents := make(map[string]string)
	for i := range events {
		if e := &events[i]; e.ParentInvocationID != "" {
			parents[e.InvocationID] = e.ParentInvocationID
		}
	}
	calls := make(map[string]bool)
	seen := make(map[string]bool)
	for i := len(events) - 1; i >= 0; i-- {
		e := &events[i]
		if e.InvocationID == "" || seen[e.InvocationID] || !p.canMatchToolRound(*e, inv, filter) ||
			p.omitsSyntheticErrorEvent(e) || len(e.Choices) != 1 || e.Choices[0].Message.Role != model.RoleAssistant {
			continue
		}
		seen[e.InvocationID] = true
		if e.ID == "" || eventHasProviderData(*e) || !ordinaryBatch(e.Choices[0].Message) {
			continue
		}
		owner := rootOfTurn(e.InvocationID, parents)
		if owner != "" && owner != root.InvocationID && owner != latest && (i < last || users[owner]) {
			calls[e.ID] = true
		}
	}
	return calls
}

func rootOfTurn(id string, parents map[string]string) string {
	for depth := 0; parents[id] != ""; depth++ {
		if depth >= len(parents) {
			return "" // Invalid cycle in a saved parent chain.
		}
		id = parents[id]
	}
	return id
}

func ordinaryBatch(msg model.Message) bool {
	if msg.Role != model.RoleAssistant || msg.ProviderData != nil || len(msg.ToolCalls) == 0 {
		return false
	}
	ids := make(map[string]bool)
	for _, call := range msg.ToolCalls {
		if strings.TrimSpace(call.ID) == "" || ids[call.ID] {
			return false
		}
		ids[call.ID] = true
	}
	return true
}

// Real messages retain their summary metadata. An unknown output has
// neither a stored event nor a summary boundary.
func (h projectedHistory) fillOrdinaryBatch(out *projectedHistory, start, call, end int) bool {
	msg := h.messages[call]
	if end-call-1 >= len(msg.ToolCalls) || !ordinaryBatch(msg) {
		return false
	}
	positions := make(map[string]int)
	for _, tc := range msg.ToolCalls {
		positions[tc.ID] = -1
	}
	for j := call + 1; j < end; j++ {
		result := h.messages[j]
		if n, ok := positions[result.ToolID]; !ok || n >= 0 || result.ProviderData != nil {
			return false
		}
		positions[result.ToolID] = j
	}
	out.messages = append(out.messages, h.messages[start:call+1]...)
	out.items = append(out.items, h.items[start:call+1]...)
	for _, tc := range msg.ToolCalls {
		if j := positions[tc.ID]; j >= 0 {
			out.messages = append(out.messages, h.messages[j])
			out.items = append(out.items, h.items[j])
			continue
		}
		content := missingResult
		if _, running := h.items[call].EffectiveEvent.LongRunningToolIDs[tc.ID]; running {
			content = "No result is available yet. The tool may still be running, and its outcome is unknown."
		}
		placeholder := model.NewToolMessage(tc.ID, tc.Function.Name, content)
		appendProjectedHistory(out, event.Event{}, summaryview.Boundary{}, []model.Message{placeholder}, false)
	}
	return true
}
