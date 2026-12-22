//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/openai/openai-go/v3/responses"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
)

// WithReplayOnlyOutputTypes adds provider-specific output item types that need
// no client action. Use it only for records the provider accepts unchanged as
// input on subsequent turns. It does not declare tools or expose local calls.
// The names are copied and matched exactly. Repeated options are additive.
// Empty names and types reserved by the SDK cannot override protocol handling.
// Configure each Responses model that will read this history.
func WithReplayOnlyOutputTypes(types ...string) Option {
	names := slices.Clone(types)
	return func(o *options) {
		o.output.replayOnly = append(o.output.replayOnly, names...)
	}
}

// outputReader applies only to native Responses output and replay. Adapters
// translating history to a different protocol keep their own stricter reader.
type outputReader struct {
	replayOnly     []string
	inspectActions bool
}

// Protocol-level binding and projection callbacks have no model configuration.
// They inspect already validated records for known actions only. Neither initial
// projection nor outbound replay may use this path to admit an extension.
func readActionItems(payload json.RawMessage) ([]nativeItem, error) {
	return outputReader{inspectActions: true}.read(payload)
}

func (r outputReader) read(payload json.RawMessage) ([]nativeItem, error) {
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
	items := make([]nativeItem, len(raw))
	for i, encoded := range raw {
		item, err := r.item(encoded)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		items[i] = item
	}
	return items, nil
}

func (r outputReader) item(raw json.RawMessage) (nativeItem, error) {
	item, err := responseshistory.ReadCompletedItem(raw)
	if err != nil {
		// A provider record may have content, tools, or arguments with shapes
		// unrelated to a message or local call. Read only its envelope.
		var record struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Status    string `json:"status"`
			Execution string `json:"execution"`
		}
		if json.Unmarshal(raw, &record) != nil {
			return nativeItem{}, err
		}
		item = nativeItem{Type: record.Type, ID: record.ID, Status: record.Status, Execution: record.Execution}
	}
	switch item.Type {
	case "web_search_call", "file_search_call", "code_interpreter_call", "image_generation_call":
		// A provider can finish the response even when a hosted tool failed.
	case "compaction":
		var state struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if json.Unmarshal(raw, &state) != nil || strings.TrimSpace(state.EncryptedContent) == "" {
			return nativeItem{}, fmt.Errorf("compaction item has no encrypted content")
		}
	default:
		if err == nil {
			return item, nil
		}
		if reservedItemType(item.Type) {
			return nativeItem{}, err
		}
		if !r.inspectActions && !slices.Contains(r.replayOnly, item.Type) {
			return nativeItem{}, fmt.Errorf("unsupported native item type %q", item.Type)
		}
	}
	if item.Execution != "" && item.Execution != executionServer {
		return nativeItem{}, fmt.Errorf("%s item %q requires unsupported execution %q", item.Type, item.ID, item.Execution)
	}
	switch item.Status {
	case "", "completed", "failed", "incomplete":
		// Keep action identifiers and arguments out of the execution path.
		return nativeItem{Raw: raw, Type: item.Type, ID: item.ID, Status: item.Status}, nil
	default:
		return nativeItem{}, fmt.Errorf("%s item %q has nonterminal status %q", item.Type, item.ID, item.Status)
	}
}

// Keep validation of built-in items intact, including input-only items such
// as item_reference that must never be accepted as output extensions.
func reservedItemType(kind string) bool {
	return kind == "" || strings.TrimSpace(kind) != kind ||
		(responses.ResponseOutputItemUnion{Type: kind}).AsAny() != nil ||
		(responses.ResponseInputItemUnion{Type: kind}).AsAny() != nil
}
