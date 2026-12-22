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

// readOutputItem interprets only items the adapter acts on. An unknown
// record can use fields like content, status or arguments for unrelated data.
func readOutputItem(raw json.RawMessage) (nativeItem, error) {
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return nativeItem{}, fmt.Errorf("decode: %w", err)
	}
	switch header.Type {
	case outputTypeMessage, outputTypeReasoning, outputTypeFunctionCall,
		outputTypeToolSearchCall, outputTypeToolSearchOutput:
		return responseshistory.ReadCompletedItem(raw)
	case "function_call_output", "mcp_approval_response", "item_reference":
		// Model output cannot supply the application's tool result, approval,
		// or reference to a stored item on its behalf.
		return nativeItem{}, fmt.Errorf("unsupported native item type %q", header.Type)
	}
	if strings.TrimSpace(header.Type) == "" {
		return nativeItem{}, fmt.Errorf("output item has an empty type")
	}
	return nativeItem{Type: header.Type, Raw: raw}, nil
}
