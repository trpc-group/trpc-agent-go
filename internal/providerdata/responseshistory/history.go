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
	Message             = "message"
	FunctionCall        = "function_call"
	WebSearchCall       = "web_search_call"
	Reasoning           = "reasoning"
	ToolSearchCall      = "tool_search_call"
	ToolSearchOutput    = "tool_search_output"
	VideoMetadataCall   = "video_metadata_call"
	VideoMetadataOutput = "video_metadata_call_output"
	VideoReadCall       = "video_read_call"
	VideoReadOutput     = "video_read_call_output"
	OutputText          = "output_text"
	Refusal             = "refusal"
)

// Item exposes the fields used to interpret an output item. Raw retains the
// original JSON, including fields that are only meaningful to the producer.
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
	VideoID   string            `json:"-"`
	FileID    string            `json:"-"`
	Tools     []json.RawMessage `json:"tools"`
	Arguments json.RawMessage   `json:"arguments"`
	Content   []Content         `json:"content"`
	Summary   []struct {
		Text string `json:"text"`
	} `json:"summary"`
	// MissingVideoMedia marks a hosted read result without replayable media or a diagnostic.
	MissingVideoMedia bool `json:"-"`
	// InlineMediaBytes counts data URLs in a read result, including their prefixes.
	InlineMediaBytes int64 `json:"-"`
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
	return readCompleted(payload, basicItems)
}

// ReadCompletedWithToolSearch also accepts native tool search calls and outputs.
// The consumer pairs items across messages according to its target protocol.
func ReadCompletedWithToolSearch(payload json.RawMessage) ([]Item, error) {
	return readCompleted(payload, searchItems)
}

// ReadCompletedWithActions also accepts video calls and outputs. Consumers
// must preserve video references and pair these records across messages.
func ReadCompletedWithActions(payload json.RawMessage) ([]Item, error) {
	return readCompleted(payload, actionItems)
}

type itemSupport int

const (
	basicItems itemSupport = iota
	searchItems
	actionItems
)

func readCompleted(payload json.RawMessage, support itemSupport) ([]Item, error) {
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
		item, err := readCompletedItem(encoded, support)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		items[i] = item
	}
	return items, nil
}

// ReadCompletedItem decodes and validates one item from a completed response.
// Its Raw field refers to encoded, which the caller must treat as read-only.
func ReadCompletedItem(encoded json.RawMessage) (Item, error) {
	return readCompletedItem(encoded, searchItems)
}

// ReadCompletedActionItem also accepts video actions. Raw retains encoded
// unless an implicit video execution mode must be made explicit for replay.
// Treat both buffers as read-only.
func ReadCompletedActionItem(encoded json.RawMessage) (Item, error) {
	return readCompletedItem(encoded, actionItems)
}

func readCompletedItem(encoded json.RawMessage, support itemSupport) (Item, error) {
	var item Item
	if err := json.Unmarshal(encoded, &item); err != nil {
		return Item{}, fmt.Errorf("decode: %w", err)
	}
	if (support < searchItems && (item.Type == ToolSearchCall || item.Type == ToolSearchOutput)) ||
		(support < actionItems && (item.IsVideoCall() || item.IsVideoOutput())) {
		return Item{}, fmt.Errorf("unsupported native item type %q", item.Type)
	}
	item.Raw = encoded
	if err := item.validate(); err != nil {
		return Item{}, err
	}
	return item, nil
}

func (item *Item) validate() error {
	switch item.Type {
	case WebSearchCall:
		// The provider owns the search lifecycle. Its status does not
		// determine whether the response is complete.
		return nil
	case Message, Reasoning, FunctionCall, ToolSearchCall, ToolSearchOutput:
	case VideoMetadataCall, VideoReadCall, VideoMetadataOutput, VideoReadOutput:
		return item.validateVideo()
	default:
		return fmt.Errorf("unsupported native item type %q", item.Type)
	}
	// Reasoning and message items require a native item ID.
	if (item.Type == Message || item.Type == Reasoning) && strings.TrimSpace(item.ID) == "" {
		return fmt.Errorf("%s item has an empty id", item.Type)
	}
	// Reasoning and function calls may omit status. Messages must be completed.
	if item.Status != "completed" && (item.Type == Message || item.Status != "") {
		return fmt.Errorf("%s item %q has status %q, want completed", item.Type, item.ID, item.Status)
	}
	switch item.Type {
	case Message:
		return item.validateMessage()
	case FunctionCall:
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
	}
	return nil
}

func (item *Item) validateMessage() error {
	if item.Role != "assistant" {
		return fmt.Errorf("message item %q has role %q, want assistant", item.ID, item.Role)
	}
	for _, content := range item.Content {
		if content.Type != OutputText && content.Type != Refusal {
			return fmt.Errorf("message item %q has unsupported content type %q", item.ID, content.Type)
		}
	}
	return nil
}

func (item *Item) validateToolSearch() error {
	switch item.Execution {
	case "server":
	case "client":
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
