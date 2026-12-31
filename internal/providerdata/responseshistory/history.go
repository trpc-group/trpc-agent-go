//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package responseshistory reads completed native Responses output without
// depending on an SDK or applying a target adapter's conversion rules.
package responseshistory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Protocol identifies Responses records stored in model.ProviderData.
const Protocol = "openai.responses"

// Native output item and content types supported by the adapters.
const (
	Message          = "message"
	FunctionCall     = "function_call"
	WebSearchCall    = "web_search_call"
	Reasoning        = "reasoning"
	ToolSearchCall   = "tool_search_call"
	ToolSearchOutput = "tool_search_output"
	OutputText       = "output_text"
	Refusal          = "refusal"
)

// Item exposes the fields used to interpret an output item. Raw retains the
// original JSON, including fields that are only meaningful to the producer.
// Tools excludes definitions from unfinished server search results. Array
// readers also check the status of the corresponding server search call.
type Item struct {
	Raw       json.RawMessage   `json:"-"`
	Type      string            `json:"type"`
	ID        string            `json:"id"`
	Status    string            `json:"status"`
	Role      string            `json:"role"`
	Phase     string            `json:"phase"`
	CallID    string            `json:"call_id"`
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Execution string            `json:"execution"`
	Tools     []json.RawMessage `json:"tools"`
	Arguments json.RawMessage   `json:"arguments"`
	Content   []Content         `json:"content"`
	Summary   []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

// Content contains a message's text or refusal and its original annotations.
type Content struct {
	Type        string          `json:"type"`
	Text        string          `json:"text"`
	Refusal     string          `json:"refusal"`
	Annotations json.RawMessage `json:"annotations"`
}

// ReadCompleted reads message, reasoning, function call, and web search items in order.
// Consumers must opt into tool search so they can handle paired search results.
func ReadCompleted(payload json.RawMessage) ([]Item, error) {
	return readCompleted(payload, false)
}

// ReadCompletedWithToolSearch also accepts native tool search calls and outputs.
// The consumer pairs items across messages according to its target protocol.
func ReadCompletedWithToolSearch(payload json.RawMessage) ([]Item, error) {
	return readCompleted(payload, true)
}

func readCompleted(payload json.RawMessage, toolSearch bool) ([]Item, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, fmt.Errorf("provider data payload is empty")
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("provider data payload must be an item array: %w", err)
	}
	if raw == nil {
		return nil, fmt.Errorf("provider data payload must be an item array")
	}
	items := make([]Item, len(raw))
	for i, encoded := range raw {
		item, err := ReadCompletedItem(encoded)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		if !toolSearch && (item.Type == ToolSearchCall || item.Type == ToolSearchOutput) {
			return nil, fmt.Errorf("item %d: unsupported native item type %q", i, item.Type)
		}
		items[i] = item
	}
	FilterHostedSearchTools(items)
	return items, nil
}

// ReadCompletedItem decodes and validates one item from a completed response.
// Its Raw field refers to encoded, which the caller must treat as read-only.
func ReadCompletedItem(encoded json.RawMessage) (Item, error) {
	var item Item
	if err := json.Unmarshal(encoded, &item); err != nil {
		return Item{}, fmt.Errorf("decode: %w", err)
	}
	item.Raw = encoded
	if err := item.validate(); err != nil {
		return Item{}, err
	}
	return item, nil
}

// completedOrOmitted distinguishes an omitted status from an explicit null
// or empty string, which also decode to the zero value of Status.
func (item *Item) completedOrOmitted() bool {
	if item.Status != "" {
		return item.Status == "completed"
	}
	var fields struct {
		Status json.RawMessage `json:"status"`
	}
	return json.Unmarshal(item.Raw, &fields) == nil && fields.Status == nil
}

// Tools historically accept omitted, null and empty statuses.
func (item *Item) hasUnfinishedStatus() bool {
	return item.Status != "" && item.Status != "completed"
}

func (item *Item) statusError() error {
	return fmt.Errorf("%s item %q has status %q, want completed", item.Type, item.ID, item.Status)
}

func (item *Item) validate() error {
	switch item.Type {
	case WebSearchCall, Reasoning:
		// Provider-owned item status does not determine response completion.
		return nil
	case Message:
		if !item.completedOrOmitted() {
			return item.statusError()
		}
		if item.Role != "assistant" {
			return fmt.Errorf("message item %q has role %q, want assistant", item.ID, item.Role)
		}
		for _, content := range item.Content {
			if content.Type != OutputText && content.Type != Refusal {
				return fmt.Errorf("message item %q has unsupported content type %q", item.ID, content.Type)
			}
		}
	case FunctionCall:
		if item.hasUnfinishedStatus() {
			return item.statusError()
		}
		if strings.TrimSpace(item.CallID) == "" {
			return fmt.Errorf("function_call item %q has an empty call_id", item.ID)
		}
		if strings.TrimSpace(item.Name) == "" {
			return fmt.Errorf("function_call item %q has an empty name", item.ID)
		}
		// The wire field is a string. Its contents are model output, not
		// part of the enclosing item's JSON or its call/result identity.
		if raw := bytes.TrimSpace(item.Arguments); len(raw) == 0 || raw[0] != '"' {
			return fmt.Errorf("function_call %q arguments must be a string", item.CallID)
		}
	case ToolSearchCall, ToolSearchOutput:
		return item.validateToolSearch()
	default:
		return fmt.Errorf("unsupported native item type %q", item.Type)
	}
	return nil
}

func (item *Item) validateToolSearch() error {
	switch item.Execution {
	case "server":
		// Replay the original record, but do not load partial definitions
		// or let them supersede an existing client tool binding.
		if item.Type == ToolSearchOutput && item.hasUnfinishedStatus() {
			item.Tools = nil
		}
	case "client":
		if item.hasUnfinishedStatus() {
			return item.statusError()
		}
		if strings.TrimSpace(item.CallID) == "" {
			return fmt.Errorf("client %s item %q has an empty call_id", item.Type, item.ID)
		}
		if item.Type == ToolSearchCall && !ValidArguments(item.SearchArguments()) {
			return fmt.Errorf("client tool_search_call item %q has invalid JSON arguments", item.ID)
		}
	default:
		return fmt.Errorf("%s item %q has unsupported execution %q", item.Type, item.ID, item.Execution)
	}
	return nil
}

// FilterHostedSearchTools clears Tools in place for results of unfinished
// server calls after the individual items of one response have been read.
// Raw records remain intact for replay.
// Exact call IDs take precedence. Without an exact match, repeated or
// out-of-order results cannot establish that a failed search succeeded.
func FilterHostedSearchTools(items []Item) {
	// Reserve exact matches before pairing records that omit a call ID.
	unfinished := make(map[string]bool)
	outputs := make(map[string]bool)
	var hasUnfinishedCall bool
	for i := range items {
		item := &items[i]
		if item.Execution != "server" {
			continue
		}
		switch item.Type {
		case ToolSearchCall:
			blocked := item.hasUnfinishedStatus()
			hasUnfinishedCall = hasUnfinishedCall || blocked
			if item.CallID != "" {
				unfinished[item.CallID] = unfinished[item.CallID] || blocked
			}
		case ToolSearchOutput:
			outputs[item.CallID] = true
		}
	}
	if hasUnfinishedCall {
		filterHostedResults(items, unfinished, outputs)
	}
}

func filterHostedResults(items []Item, unfinished, outputs map[string]bool) {
	// A repeated output must not consume another call. Keep the decision
	// separate from the raw items so replay retains their arrival order.
	calls := unmatchedHostedCalls(items, outputs)
	seen := make(map[hostedResultKey]bool)
	lastCall := -1
	for i := range items {
		item := &items[i]
		if item.Execution != "server" {
			continue
		}
		switch item.Type {
		case ToolSearchCall:
			if item.CallID == "" || !outputs[item.CallID] {
				lastCall = i
			}
		case ToolSearchOutput:
			blocked, exact := unfinished[item.CallID]
			if !exact {
				key := item.hostedResultKey(lastCall)
				if prior, repeated := seen[key]; repeated {
					blocked = prior
				} else if call := calls.takeBefore(i, item.CallID); call >= 0 {
					blocked = items[call].hasUnfinishedStatus()
					seen[key] = blocked
				} else {
					// An early result is unsafe if a compatible unfinished
					// call arrives later. Its own result may still arrive.
					blocked = calls.lastAnonymousFailure > i || item.CallID == "" && calls.lastFailure > i
				}
			}
			if blocked {
				item.Tools = nil
			}
		}
	}
}

type hostedCalls struct {
	named, anonymous                  []int
	lastFailure, lastAnonymousFailure int
}

func unmatchedHostedCalls(items []Item, outputs map[string]bool) hostedCalls {
	var calls hostedCalls
	for i := range items {
		item := &items[i]
		if item.Type != ToolSearchCall || item.Execution != "server" {
			continue
		}
		if item.CallID == "" {
			calls.anonymous = append(calls.anonymous, i)
			if item.hasUnfinishedStatus() {
				calls.lastAnonymousFailure = i
			}
		} else if !outputs[item.CallID] {
			calls.named = append(calls.named, i)
		} else {
			continue
		}
		if item.hasUnfinishedStatus() {
			calls.lastFailure = i
		}
	}
	return calls
}

// takeBefore consumes the earliest compatible preceding call, if any.
func (c *hostedCalls) takeBefore(i int, callID string) int {
	if callID == "" && len(c.named) > 0 && c.named[0] < i && (len(c.anonymous) == 0 || c.named[0] < c.anonymous[0]) {
		call := c.named[0]
		c.named = c.named[1:]
		return call
	}
	if len(c.anonymous) > 0 && c.anonymous[0] < i {
		call := c.anonymous[0]
		c.anonymous = c.anonymous[1:]
		return call
	}
	return -1
}

type hostedResultKey struct {
	callID, id, raw string
	after           int
}

func (item *Item) hostedResultKey(lastCall int) hostedResultKey {
	if item.CallID != "" {
		return hostedResultKey{callID: item.CallID}
	}
	if item.ID != "" {
		return hostedResultKey{id: item.ID}
	}
	// Without either ID, identical output may be fresh after a new call.
	return hostedResultKey{raw: string(item.Raw), after: lastCall}
}

// FunctionArguments decodes the JSON string carried by a native function call.
func (item Item) FunctionArguments() (string, error) {
	var arguments string
	err := json.Unmarshal(item.Arguments, &arguments)
	return arguments, err
}

// SearchArguments returns a client search's JSON arguments. Some providers
// encode the object as a JSON string.
func (item Item) SearchArguments() []byte {
	raw := bytes.TrimSpace(item.Arguments)
	if len(raw) > 0 && raw[0] == '"' {
		var decoded string
		if err := json.Unmarshal(raw, &decoded); err == nil {
			return []byte(decoded)
		}
	}
	return raw
}

// ValidArguments reports whether a function call contains a JSON object.
func ValidArguments(arguments []byte) bool {
	arguments = bytes.TrimSpace(arguments)
	return len(arguments) > 0 && arguments[0] == '{' && json.Valid(arguments)
}

// CheckLocalCallArguments checks a Responses call before a framework executor
// invokes a local tool. Other protocols retain their own argument contracts.
func CheckLocalCallArguments(protocol, name string, arguments []byte) error {
	if protocol != Protocol || ValidArguments(arguments) {
		return nil
	}
	return fmt.Errorf("tool %q was not executed: arguments must be a JSON object; send a corrected call", name)
}
