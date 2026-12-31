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
	"strings"

	"github.com/openai/openai-go/v3/responses"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// Keep only identities for this stream. Neither arguments nor partial calls
// contribute to the completed items used for execution and replay.
type toolCallPreviews struct {
	byID    map[string]*toolCallPreview
	byIndex map[int64]*toolCallPreview
	next    int
}

type toolCallPreview struct {
	itemID         string
	callID         string
	name           string
	index          int
	hasOutputIndex bool
	closed         bool
}

func newToolCallPreviews() *toolCallPreviews {
	return &toolCallPreviews{
		byID:    make(map[string]*toolCallPreview),
		byIndex: make(map[int64]*toolCallPreview),
	}
}

func (p *toolCallPreviews) add(event *responses.ResponseStreamEventUnion, tools *toolPlan) {
	item := &event.Item
	if p == nil || item.Type != outputTypeFunctionCall {
		return
	}
	if !strings.HasPrefix(item.JSON.CallID.Raw(), `"`) || strings.TrimSpace(item.CallID) == "" ||
		!strings.HasPrefix(item.JSON.Name.Raw(), `"`) || strings.TrimSpace(item.Name) == "" {
		return
	}
	indexed := event.JSON.OutputIndex.Valid() && event.OutputIndex >= 0
	if item.ID == "" && !indexed {
		return
	}
	if p.byID[item.ID] != nil || (indexed && p.byIndex[event.OutputIndex] != nil) {
		return
	}
	name, err := tools.functionName(item.Namespace, item.Name)
	if err != nil {
		return
	}
	// output_index also counts reasoning and messages. ToolCall.Index counts
	// only functions, in the order in which they were announced.
	call := &toolCallPreview{
		itemID:         item.ID,
		callID:         item.CallID,
		name:           name,
		index:          p.next,
		hasOutputIndex: indexed,
	}
	p.next++
	if item.ID != "" {
		p.byID[item.ID] = call
	}
	if indexed {
		p.byIndex[event.OutputIndex] = call
	}
}

// A provider may first supply the item ID on a delta or completion. Bind it
// once to the announced index without changing either existing association.
func (p *toolCallPreviews) lookup(event *responses.ResponseStreamEventUnion, itemID string) *toolCallPreview {
	if p == nil {
		return nil
	}
	call := p.byID[itemID]
	if event.JSON.OutputIndex.Valid() {
		// An ID-only announcement can match by ID without claiming a
		// later index that another call may announce.
		if bound := p.byIndex[event.OutputIndex]; bound != nil {
			call = bound
		} else if call != nil && call.hasOutputIndex {
			return nil
		}
	}
	if call == nil || call.closed {
		return nil
	}
	if event.Type == eventResponseOutputItemDone {
		if event.Item.Type != "" && event.Item.Type != outputTypeFunctionCall {
			return nil
		}
		if event.Item.CallID != "" && event.Item.CallID != call.callID {
			return nil
		}
	}
	if itemID != "" && call.itemID != itemID {
		if call.itemID != "" || p.byID[itemID] != nil {
			return nil
		}
		call.itemID = itemID
		p.byID[itemID] = call
	}
	return call
}

func (c *toolCallPreview) fragment(delta string) model.ToolCall {
	return model.ToolCall{
		ID:       c.callID,
		Type:     functionToolType,
		Index:    intPtr(c.index),
		Function: model.FunctionDefinitionParam{Name: c.name, Arguments: []byte(delta)},
	}
}
