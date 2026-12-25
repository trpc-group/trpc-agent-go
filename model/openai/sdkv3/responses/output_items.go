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
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// readOutputItems is for same-protocol replay and local action discovery.
// Adapters translating history to another protocol still use the strict reader.
func readOutputItems(payload json.RawMessage) ([]nativeItem, error) {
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
		item, err := readOutputItem(encoded)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		items[i] = item
	}
	return items, nil
}

// outputItemType reads the top-level discriminator before any struct decoding
// can fold case or a map can collapse duplicate keys. Nested fields are opaque.
func outputItemType(raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return "", fmt.Errorf("decode: output item must be an object")
	}
	var typ string
	var seen bool
	var value json.RawMessage
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return "", err
		}
		key, _ := token.(string)
		if err := dec.Decode(&value); err != nil {
			return "", err
		}
		if !strings.EqualFold(key, "type") {
			continue
		}
		if seen || key != "type" {
			return "", fmt.Errorf("ambiguous output item type: expected exactly one lowercase type field")
		}
		seen = true
		if err := json.Unmarshal(value, &typ); err != nil {
			return "", fmt.Errorf("decode: output item type: %w", err)
		}
	}
	if strings.TrimSpace(typ) == "" {
		return "", fmt.Errorf("output item has an empty type")
	}
	return typ, nil
}

// readOutputItem interprets only items the adapter acts on. An unknown
// record can use fields like content, status or arguments for unrelated data.
func readOutputItem(raw json.RawMessage) (nativeItem, error) {
	typ, err := outputItemType(raw)
	if err != nil {
		return nativeItem{}, err
	}
	switch typ {
	case outputTypeMessage, outputTypeReasoning, outputTypeFunctionCall,
		outputTypeToolSearchCall, outputTypeToolSearchOutput,
		responseshistory.VideoMetadataCall, responseshistory.VideoMetadataOutput,
		responseshistory.VideoReadCall, responseshistory.VideoReadOutput:
		return responseshistory.ReadCompletedActionItem(raw)
	case "function_call_output", "mcp_approval_response":
		// Local function results and MCP approval decisions belong to the application.
		return nativeItem{}, fmt.Errorf("unsupported native item type %q", typ)
	}
	return nativeItem{Type: typ, Raw: raw}, nil
}

// historyDeclaresTools checks the validated input only when removing top-level
// tools. Keep provider records intact and disable their use for this request.
func historyDeclaresTools(messages []model.Message) bool {
	for _, msg := range messages {
		if msg.ProviderData == nil {
			continue
		}
		var items []struct {
			Type  string          `json:"type"`
			Tools json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal(msg.ProviderData.Payload, &items); err != nil {
			continue
		}
		for _, item := range items {
			switch item.Type {
			case "additional_tools", outputTypeToolSearchOutput:
				var tools []json.RawMessage
				if json.Unmarshal(item.Tools, &tools) == nil && len(tools) > 0 {
					return true
				}
			case "configuration_update":
				var update struct {
					Add     []json.RawMessage `json:"add"`
					Replace []json.RawMessage `json:"replace"`
				}
				if json.Unmarshal(item.Tools, &update) == nil && (len(update.Add) > 0 || len(update.Replace) > 0) {
					return true
				}
			}
		}
	}
	return false
}
