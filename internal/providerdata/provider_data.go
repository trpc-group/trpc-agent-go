//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package providerdata checks provider data compatibility and isolates mutable
// message fields at callback and tool-execution boundaries.
package providerdata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// CandidateInfo checks that a routing wrapper can report one stable
// native producer identity. Heterogeneous legacy candidates remain supported.
func CandidateInfo(candidates []model.Model) (model.Info, error) {
	if len(candidates) == 0 {
		return model.Info{}, fmt.Errorf("provider data requires at least one candidate")
	}
	primary := candidates[0].Info()
	hasNative := false
	for _, candidate := range candidates {
		hasNative = hasNative || candidate.Info().ProviderDataProtocol != ""
	}
	if hasNative {
		for _, candidate := range candidates {
			info := candidate.Info()
			if info.Name != primary.Name || info.ProviderDataProtocol != primary.ProviderDataProtocol {
				return model.Info{}, fmt.Errorf("provider data requires candidates with the same protocol and configured model name")
			}
		}
	}
	return primary, nil
}

// MessagesHaveData reports whether any message carries provider data.
func MessagesHaveData(messages []model.Message) bool {
	for _, message := range messages {
		if message.ProviderData != nil {
			return true
		}
	}
	return false
}

// ResponseHasData reports whether any choice of response carries native
// provider data.
func ResponseHasData(response *model.Response) bool {
	if response == nil {
		return false
	}
	for _, choice := range response.Choices {
		if choice.Message.ProviderData != nil || choice.Delta.ProviderData != nil {
			return true
		}
	}
	return false
}

// ResponseRequestsActions reports whether response is a completed native
// response that asks the caller to complete provider actions before the next
// model step, as described by model.ProviderActionCompleter.
func ResponseRequestsActions(response *model.Response) bool {
	return response != nil && !response.IsPartial && !response.Done &&
		response.Error == nil && ResponseHasData(response)
}

// validateRecord checks structural invariants of a message's provider data record.
func validateRecord(message model.Message) error {
	data := message.ProviderData
	if data == nil {
		return nil
	}
	switch message.Role {
	case model.RoleAssistant:
	case model.RoleTool:
		if strings.TrimSpace(message.ToolID) == "" {
			return fmt.Errorf("provider data on a tool message requires a tool id")
		}
	default:
		return fmt.Errorf("provider data is only valid on assistant messages and tool messages")
	}
	if strings.TrimSpace(data.Protocol) == "" || strings.TrimSpace(data.Model) == "" {
		return fmt.Errorf("provider data requires a protocol and model identity")
	}
	payload := bytes.TrimSpace(data.Payload)
	if len(payload) == 0 || (payload[0] != '{' && payload[0] != '[') || !json.Valid(payload) {
		return fmt.Errorf("provider payload must be a valid JSON object or array")
	}
	return nil
}

// ValidateMessage checks a record against its exact producer identity.
func ValidateMessage(message model.Message, info model.Info) error {
	if err := validateRecord(message); err != nil || message.ProviderData == nil {
		return err
	}
	data := message.ProviderData
	if data.Protocol != info.ProviderDataProtocol || data.Model != info.Name {
		return fmt.Errorf("provider data belongs to protocol %q and model %q, not %q and %q",
			data.Protocol, data.Model, info.ProviderDataProtocol, info.Name)
	}
	return nil
}

// validateHistoryMessage checks whether message can be replayed by a model
// with identity info and optional ProviderHistoryConsumer capability.
func validateHistoryMessage(
	message model.Message,
	info model.Info,
	consumer model.ProviderHistoryConsumer,
) error {
	if message.ProviderData == nil {
		return nil
	}
	if consumer != nil && consumer.SupportsProviderHistory(message.ProviderData.Protocol) {
		return validateRecord(message)
	}
	return ValidateMessage(message, info)
}

// ValidateHistory checks incoming history against the selected adapter's
// replay capability. Producer validation and tool recovery use ValidateResponse.
func ValidateHistory(messages []model.Message, target model.Model) error {
	consumer, ok := target.(model.ProviderHistoryConsumer)
	if !ok {
		return ValidateMessages(messages, target.Info())
	}
	info := target.Info()
	for i, msg := range messages {
		if err := validateHistoryMessage(msg, info, consumer); err != nil {
			return fmt.Errorf("provider data message %d: %w", i, err)
		}
	}
	return nil
}

// CandidatesSupportHistory reports whether every route can replay the protocol.
func CandidatesSupportHistory(candidates []model.Model, protocol string) bool {
	for _, candidate := range candidates {
		consumer, ok := candidate.(model.ProviderHistoryConsumer)
		if !ok || !consumer.SupportsProviderHistory(protocol) {
			return false
		}
	}
	return len(candidates) > 0
}

// ValidateMessages checks every native record in messages against the
// producer or consumer identity in info. Messages without ProviderData are ignored,
// so legacy histories never fail this check.
func ValidateMessages(messages []model.Message, info model.Info) error {
	for index, message := range messages {
		if err := ValidateMessage(message, info); err != nil {
			return fmt.Errorf("provider data message %d: %w", index, err)
		}
	}
	return nil
}

// DegradeHistory rewrites messages so that every native record target cannot
// replay through model.ProviderHistoryConsumer or its own producer identity is
// degraded to ordinary history. See DegradeMessagesFor for the degradation
// rules and the unfinished native tool round caveat.
func DegradeHistory(messages []model.Message, target model.Model) ([]model.Message, int) {
	if target == nil {
		return messages, 0
	}
	consumer, ok := target.(model.ProviderHistoryConsumer)
	if !ok {
		return DegradeMessagesFor(messages, target.Info())
	}
	return degradeMessages(messages, target.Info(), consumer)
}

// DegradeMessagesFor rewrites messages so that every native record the
// consumer in info cannot replay natively is degraded to ordinary history.
// A degraded message keeps its projected text and tool calls while its
// native record, reasoning content and reasoning signature are cleared,
// following the same rule as withoutToolCalls in the content processor: a
// native record is indivisible from its native reasoning, so when the record
// cannot be replayed natively the remaining visible text becomes ordinary
// history and the reasoning is not replayed. Records that pass
// ValidateMessage for info are kept for native replay, and messages without
// a record are ignored, so legacy histories are unaffected. It returns the
// effective message slice and the number of degraded records.
//
// It exists for cross-model calls on persisted histories: sessions keep
// native records across turns, and a follow-up call that selects a different
// model would otherwise fail the whole request at validation time even
// though the projections beside each record are usable history. Without this
// degradation one native-capable turn permanently poisons that history for
// every other model. Degrading an unfinished native tool round preserves
// ToolCalls while clearing ProviderData, which may prevent native tool-round
// recovery; explicit resume still validates the pending native response
// against its original producer before executing tools.
//
// The input slice is never mutated: graph request messages can alias graph
// state, so the messages are copied only when degradation is actually
// needed and the input keeps its original records.
func DegradeMessagesFor(messages []model.Message, info model.Info) ([]model.Message, int) {
	return degradeMessages(messages, info, nil)
}

// degradeMessages clears ProviderData and native reasoning fields on messages
// that do not pass validateHistoryMessage for info and consumer, omitting
// degraded action-only assistant turns and any paired provider-action tool
// results so no orphaned tool results remain.
func degradeMessages(
	messages []model.Message,
	info model.Info,
	consumer model.ProviderHistoryConsumer,
) ([]model.Message, int) {
	out := messages
	degraded := 0
	var droppedActions map[string]struct{}
	droppedTurn := false
	for index, msg := range messages {
		if msg.Role != model.RoleTool {
			droppedTurn = false
		}
		if msg.ProviderData == nil || validateHistoryMessage(msg, info, consumer) == nil {
			if degraded > 0 && !isOrphanedActionToolResult(msg, droppedTurn, droppedActions) {
				out = append(out, msg)
			}
			continue
		}
		if degraded == 0 {
			out = make([]model.Message, 0, len(messages))
			out = append(out, messages[:index]...)
			droppedActions = make(map[string]struct{})
		}
		recordDroppedActions(msg, droppedActions)
		msg.ProviderData = nil
		msg.ReasoningContent = ""
		msg.ReasoningSignature = ""
		degraded++
		if hasTransferableProjection(msg) {
			out = append(out, msg)
		} else if msg.Role == model.RoleAssistant {
			droppedTurn = true
		}
	}
	return out, degraded
}

// hasTransferableProjection reports whether a degraded message still carries
// ordinary conversation content or tool calls. A RoleTool message carrying
// ProviderData is always a native provider-action result (never an ordinary
// ToolCall result), so degrading its record leaves no paired call.
func hasTransferableProjection(message model.Message) bool {
	switch message.Role {
	case model.RoleTool:
		return false
	case model.RoleAssistant:
		return message.Content != "" || len(message.ContentParts) > 0 || len(message.ToolCalls) > 0
	default:
		return true
	}
}

// isOrphanedActionToolResult reports whether a tool message answers a provider
// action that was dropped when degrading the preceding assistant turn.
func isOrphanedActionToolResult(
	message model.Message,
	droppedTurn bool,
	droppedActions map[string]struct{},
) bool {
	if message.Role != model.RoleTool {
		return false
	}
	if droppedTurn {
		return true
	}
	_, dropped := droppedActions[message.ToolID]
	return dropped
}

// recordDroppedActions records native action identifiers from a degraded
// assistant message that are not present in its projected ordinary ToolCalls.
func recordDroppedActions(message model.Message, dropped map[string]struct{}) {
	if message.Role != model.RoleAssistant || message.ProviderData == nil {
		return
	}
	kept := make(map[string]struct{}, len(message.ToolCalls))
	for _, call := range message.ToolCalls {
		if call.ID != "" {
			kept[call.ID] = struct{}{}
		}
	}
	var items []struct {
		CallID string `json:"call_id"`
		ID     string `json:"id"`
	}
	if err := json.Unmarshal(message.ProviderData.Payload, &items); err != nil {
		return
	}
	for _, item := range items {
		for _, id := range []string{item.CallID, item.ID} {
			if id != "" {
				if _, ok := kept[id]; !ok {
					dropped[id] = struct{}{}
				}
			}
		}
	}
}

// ValidateResponse checks the native records that remain in a model response
// before its messages are published or its tool calls are executed. Callbacks
// may edit message projections or replace responses; each final native record
// must match the configured producer identity and contain a valid payload.
func ValidateResponse(response *model.Response, producer model.Info) error {
	if response == nil {
		return nil
	}
	for _, choice := range response.Choices {
		if choice.Message.ProviderData == nil && choice.Delta.ProviderData == nil {
			continue
		}
		if err := ValidateMessages(
			[]model.Message{choice.Message, choice.Delta},
			producer,
		); err != nil {
			return fmt.Errorf("invalid model response: %w", err)
		}
	}
	return nil
}
