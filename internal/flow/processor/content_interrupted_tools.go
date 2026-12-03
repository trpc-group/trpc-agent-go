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

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// Request-only unknown outputs apply to:
//   - native ProviderData function calls for openai.responses (projected via
//     ProviderDataProjector so wire IDs are matched accurately); and
//   - ordinary (ProviderData == nil) assistant tool-call rounds across all
//     model adapters, since standard RoleAssistant/RoleTool messages are the
//     framework's protocol-agnostic representation.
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

type supersededToolRound struct {
	// source != nil for native ProviderData rounds (currently openai.responses).
	// source == nil for ordinary non-native tool rounds across all model adapters.
	source  *model.ProviderData
	display []model.ToolCall
	native  []model.ToolCall
}

func (r supersededToolRound) isNative() bool {
	return r.source != nil
}

type supersededToolRounds map[string]supersededToolRound

// bindSupersededToolRounds binds the last assistant reply of each superseded
// invocation when it contains tool calls:
//   - For native openai.responses records, the detached snapshot temporarily
//     uses wire IDs for result matching and summary boundaries while keeping
//     the stored display for final projection.
//   - For ordinary non-native records (ProviderData == nil), the event ID is
//     recorded so incomplete per-call rounds keep completed siblings and
//     unanswered calls receive request-only role=tool placeholders.
//
// Only a newer Runner user turn supersedes an earlier root invocation.
// Explicit empty-message resume leaves the latest pending round untouched,
// and Session.Events is never mutated.
func (p *ContentRequestProcessor) bindSupersededToolRounds(
	inv *agent.Invocation, filter string, events []event.Event, project projectNativeCalls,
) supersededToolRounds {
	if inv == nil {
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
	parents := invocationParents(inv, events)
	var rounds supersededToolRounds
	seenAssistantReply := make(map[string]bool)
	for i := len(events) - 1; i >= 0; i-- {
		evt := &events[i]
		if !p.canMatchToolRound(*evt, inv, filter) {
			continue
		}
		if evt.ID == "" || evt.InvocationID == "" || seenAssistantReply[evt.InvocationID] {
			continue
		}
		evtRoot := rootInvocationID(evt.InvocationID, parents)
		if evtRoot == root.InvocationID || evtRoot == latestUserInvocation {
			continue
		}
		// A call can arrive after a newer user message. Its own root user turn
		// must be visible to identify it as an earlier invocation in that case.
		if i > latestUserIndex && !userInvocations[evtRoot] {
			continue
		}
		if msg := responsesAssistantMessage(evt); msg != nil {
			seenAssistantReply[evt.InvocationID] = true
			if project == nil || evt.ParentInvocationID != "" {
				continue
			}
			native, err := project(msg.ProviderData)
			if err != nil {
				log.Debugf("Interrupted tool history projection failed: stage=bind event_id=%q protocol=%q", evt.ID, msg.ProviderData.Protocol)
				continue
			}
			if len(native.ToolCalls) == 0 {
				continue
			}
			if rounds == nil {
				rounds = make(supersededToolRounds)
			}
			rounds[evt.ID] = supersededToolRound{
				source:  msg.ProviderData,
				display: msg.ToolCalls,
				native:  native.ToolCalls,
			}
			msg.ToolCalls = native.ToolCalls
			continue
		}
		msg := ordinaryAssistantMessage(evt)
		if msg == nil {
			continue
		}
		seenAssistantReply[evt.InvocationID] = true
		if len(msg.ToolCalls) == 0 {
			continue
		}
		if rounds == nil {
			rounds = make(supersededToolRounds)
		}
		rounds[evt.ID] = supersededToolRound{}
	}
	return rounds
}

func invocationParents(inv *agent.Invocation, events []event.Event) map[string]string {
	var parents map[string]string
	setParent := func(childID, parentID string) {
		if childID == "" || parentID == "" || childID == parentID {
			return
		}
		if parents == nil {
			parents = make(map[string]string)
		}
		parents[childID] = parentID
	}
	for cur := inv; cur != nil; cur = cur.GetParentInvocation() {
		if parent := cur.GetParentInvocation(); parent != nil {
			setParent(cur.InvocationID, parent.InvocationID)
		}
	}
	for i := range events {
		setParent(events[i].InvocationID, events[i].ParentInvocationID)
	}
	return parents
}

func rootInvocationID(invID string, parents map[string]string) string {
	cur := invID
	for steps := 0; steps < len(parents); steps++ {
		parent, ok := parents[cur]
		if !ok || parent == "" || parent == cur {
			break
		}
		cur = parent
	}
	return cur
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

func ordinaryAssistantMessage(evt *event.Event) *model.Message {
	if evt == nil || evt.Response == nil || len(evt.Choices) == 0 {
		return nil
	}
	msg := &evt.Choices[0].Message
	if msg.Role != model.RoleAssistant || msg.ProviderData != nil {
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

func (rounds supersededToolRounds) isSupersededOrdinary(eventID string) bool {
	if eventID == "" || len(rounds) == 0 {
		return false
	}
	round, ok := rounds[eventID]
	return ok && !round.isNative()
}

func (rounds supersededToolRounds) isNativeRound(eventID string) bool {
	if eventID == "" || len(rounds) == 0 {
		return false
	}
	round, ok := rounds[eventID]
	return ok && round.isNative()
}

func (rounds supersededToolRounds) restoreDisplayCalls(events []event.Event) {
	if len(rounds) == 0 {
		return
	}
	for i := range events {
		evt := &events[i]
		if round, ok := rounds[evt.ID]; ok && round.isNative() && eventHasProviderData(*evt) {
			evt.Choices[0].Message.ToolCalls = round.display
		}
	}
}

// The window and result matcher use the wire IDs for native rounds. The items
// retain the projected display, which is restored before returning the request.
func (rounds supersededToolRounds) useNativeCalls(history projectedHistory, project projectNativeCalls) {
	if len(rounds) == 0 || len(history.messages) != len(history.items) {
		return
	}
	for i, item := range history.items {
		id := item.EffectiveEvent.ID
		round, ok := rounds[id]
		if !ok || !round.isNative() {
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
func (history projectedHistory) withLateToolResults(rounds supersededToolRounds) projectedHistory {
	if len(rounds) == 0 || len(history.items) != len(history.messages) {
		return history
	}
	hasNative := false
	for _, round := range rounds {
		if round.isNative() {
			hasNative = true
			break
		}
	}
	if !hasNative {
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
		if !rounds.isNativeRound(owner.ID) || lastUser <= call || history.items[lastUser].EffectiveEvent.InvocationID == owner.InvocationID {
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
	rounds supersededToolRounds,
) projectedHistory {
	if len(rounds) == 0 || len(history.items) != len(history.messages) {
		return history
	}
	// Native histories can contain nested messages between a call and its
	// output. An existing output anywhere after the call answers it, even
	// when the content is empty.
	var nativeResults map[string]int
	for _, round := range rounds {
		if round.isNative() {
			nativeResults = make(map[string]int)
			for i, msg := range history.messages {
				if msg.Role == model.RoleTool && msg.ProviderData == nil {
					nativeResults[msg.ToolID] = i
				}
			}
			break
		}
	}
	var out projectedHistory
	start := 0
	for i, item := range history.items {
		round, ok := rounds[item.EffectiveEvent.ID]
		if !ok {
			continue
		}
		if round.isNative() {
			next := i + 1
			for next < len(history.items) && history.items[next].Message.Role == model.RoleTool {
				next++
			}
			missing := missingResponsesToolResults(history.messages[i].ToolCalls, i, nativeResults)
			if len(missing) == 0 {
				continue
			}
			out.messages = append(out.messages, history.messages[start:next]...)
			out.items = append(out.items, history.items[start:next]...)
			// No stored event or summary cutoff corresponds to these outputs.
			appendProjectedHistory(&out, event.Event{}, summaryview.Boundary{}, missing, false)
			start = next
			continue
		}

		msg := history.messages[i]
		if msg.Role != model.RoleAssistant || msg.ProviderData != nil || len(msg.ToolCalls) == 0 {
			continue
		}
		next := i + 1
		for next < len(history.messages) && history.messages[next].Role == model.RoleTool {
			next++
		}
		if !hasMissingOrdinaryToolResult(msg.ToolCalls, history.messages[i+1:next]) {
			continue
		}
		out.messages = append(out.messages, history.messages[start:i+1]...)
		out.items = append(out.items, history.items[start:i+1]...)
		appendOrderedOrdinaryToolResults(
			&out,
			msg.ToolCalls,
			item.EffectiveEvent.LongRunningToolIDs,
			history.messages[i+1:next],
			history.items[i+1:next],
		)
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

func hasMissingOrdinaryToolResult(calls []model.ToolCall, existing []model.Message) bool {
	if len(calls) == 0 {
		return false
	}
	answered := make(map[string]struct{}, len(existing))
	for _, msg := range existing {
		if msg.ToolID != "" {
			answered[msg.ToolID] = struct{}{}
		}
	}
	for _, call := range calls {
		if call.ID == "" {
			continue
		}
		if _, ok := answered[call.ID]; !ok {
			return true
		}
	}
	return false
}

// appendOrderedOrdinaryToolResults merges real persisted tool results with
// request-only placeholders in the assistant's ToolCalls declaration order so
// both ID-matched adapters (OpenAI, Anthropic, Bedrock) and position-matched
// adapters (Gemini) receive an aligned tool-result sequence.
func appendOrderedOrdinaryToolResults(
	out *projectedHistory,
	calls []model.ToolCall,
	longRunningIDs map[string]struct{},
	existingMsgs []model.Message,
	existingItems []summaryview.Item,
) {
	byID := make(map[string][]int, len(existingMsgs))
	used := make([]bool, len(existingMsgs))
	for idx, msg := range existingMsgs {
		if msg.ToolID != "" {
			byID[msg.ToolID] = append(byID[msg.ToolID], idx)
		}
	}
	for _, call := range calls {
		if call.ID == "" {
			continue
		}
		if indices := byID[call.ID]; len(indices) > 0 {
			for _, idx := range indices {
				if used[idx] {
					continue
				}
				used[idx] = true
				out.messages = append(out.messages, existingMsgs[idx])
				out.items = append(out.items, existingItems[idx])
			}
			continue
		}
		content := interruptedToolMissingResult
		if _, isLongRunning := longRunningIDs[call.ID]; isLongRunning {
			content = longRunningToolMissingResult
		}
		// No stored event or summary cutoff corresponds to these request-only outputs.
		appendProjectedHistory(
			out,
			event.Event{},
			summaryview.Boundary{},
			[]model.Message{model.NewToolMessage(call.ID, call.Function.Name, content)},
			false,
		)
	}
	for idx := range existingMsgs {
		if used[idx] {
			continue
		}
		out.messages = append(out.messages, existingMsgs[idx])
		out.items = append(out.items, existingItems[idx])
	}
}
