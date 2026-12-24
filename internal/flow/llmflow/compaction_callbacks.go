//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"reflect"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// captureCallbackEdits identifies the part that can be rebuilt from the
// session. Never replay a hook, or restore history a hook filtered or redacted.
func (p *contextCompactionRebuildPlan) captureCallbackEdits(inv *agent.Invocation, after []model.Message) bool {
	before := p.beforeCallbacks
	if before == nil {
		if p.finalization != nil {
			p.suffix = after[p.finalization.index:]
		}
		return true
	}
	if len(before) == 0 || len(after) < len(before) {
		return false
	}
	for start := 0; start+len(before) <= len(after); start++ {
		end := start + len(before)
		if reflect.DeepEqual(before, after[start:end]) {
			p.prefix, p.suffix = after[:start], after[end:]
			return true
		}
	}
	// A hook may also edit the existing system prompt or current input.
	// Only map these slots when their provenance is unambiguous.
	n := len(before)
	if len(after) != n && (p.finalization == nil || len(after) != n+1) {
		return false
	}
	start, end := 0, n
	if before[0].Role == model.RoleSystem && after[0].Role == model.RoleSystem &&
		len(p.beforeContent.Messages) > 0 && reflect.DeepEqual(before[0], p.beforeContent.Messages[0]) {
		start++
	}
	if before[n-1].Role == model.RoleUser && after[n-1].Role == model.RoleUser &&
		p.contentProcessor.SessionSummaryInjectionMode != processor.SessionSummaryInjectionUser &&
		reflect.DeepEqual(before[n-1], inv.Message) {
		end--
	}
	if !reflect.DeepEqual(before[start:end], after[start:end]) {
		return false
	}
	if start > 0 {
		p.beforeContent.Messages[0] = after[0]
	}
	if end < n && !reflect.DeepEqual(before[end], after[end]) {
		p.currentInput = &after[end]
	}
	p.suffix = after[n:]
	return true
}

func (p *contextCompactionRebuildPlan) applyCallbackEdits(messages []model.Message) []model.Message {
	if p.currentInput != nil {
		original := p.beforeCallbacks[len(p.beforeCallbacks)-1]
		if len(messages) > 0 && reflect.DeepEqual(messages[len(messages)-1], original) {
			messages = messages[:len(messages)-1]
		}
		messages = append(messages, *p.currentInput)
	}
	if len(p.prefix) > 0 {
		messages = append(p.prefix[:len(p.prefix):len(p.prefix)], messages...)
	}
	if marker := p.finalization; marker != nil {
		marker.index = len(messages)
		marker.messageCount = len(messages) + len(p.suffix)
	}
	return append(messages, p.suffix...)
}
