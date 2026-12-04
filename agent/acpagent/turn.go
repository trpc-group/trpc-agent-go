//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"context"
	"errors"
	"strings"
	"sync"

	acpsdk "github.com/coder/acp-go-sdk"

	"trpc.group/trpc-go/trpc-agent-go/agent"
)

type activeTurn struct {
	ctx             context.Context
	invocation      *agent.Invocation
	cancel          context.CancelFunc
	updates         chan acpsdk.SessionNotification
	overflow        chan struct{}
	overflowOnce    sync.Once
	failureMu       sync.Mutex
	failure         error
	toolCallsMu     sync.RWMutex
	permissionTools map[acpsdk.ToolCallId]acpsdk.ToolCallUpdate
}

const defaultSessionUpdateQueueSize = 64

var errSessionUpdateOverflow = errors.New("acpagent: session update queue overflow")

type activeTurnRegistry struct {
	mu    sync.RWMutex
	turns map[acpsdk.SessionId]*activeTurn
}

func newActiveTurnRegistry() *activeTurnRegistry {
	return &activeTurnRegistry{
		turns: make(map[acpsdk.SessionId]*activeTurn),
	}
}

func newActiveTurn(
	ctx context.Context,
	invocation *agent.Invocation,
	cancel context.CancelFunc,
) *activeTurn {
	return &activeTurn{
		ctx:        ctx,
		invocation: invocation,
		cancel:     cancel,
		updates:    make(chan acpsdk.SessionNotification, defaultSessionUpdateQueueSize),
		overflow:   make(chan struct{}),
	}
}

func (t *activeTurn) enqueue(notification acpsdk.SessionNotification) error {
	if t == nil {
		return nil
	}
	select {
	case t.updates <- notification:
		return nil
	default:
		t.overflowOnce.Do(func() {
			t.setFailure(errSessionUpdateOverflow)
			close(t.overflow)
		})
		return errSessionUpdateOverflow
	}
}

func (t *activeTurn) fail(err error) {
	if t == nil {
		return
	}
	t.setFailure(err)
	if t.cancel != nil {
		t.cancel()
	}
}

func (t *activeTurn) setFailure(err error) {
	if t == nil {
		return
	}
	t.failureMu.Lock()
	if t.failure == nil && err != nil {
		t.failure = err
	}
	t.failureMu.Unlock()
}

func (t *activeTurn) failureError() error {
	if t == nil {
		return nil
	}
	t.failureMu.Lock()
	defer t.failureMu.Unlock()
	return t.failure
}

func (t *activeTurn) overflowed() <-chan struct{} {
	if t == nil {
		return nil
	}
	return t.overflow
}

func (t *activeTurn) hasOverflowed() bool {
	if t == nil {
		return false
	}
	select {
	case <-t.overflow:
		return true
	default:
		return false
	}
}

func (t *activeTurn) observeToolCall(update acpsdk.SessionUpdate) {
	if t == nil {
		return
	}
	var (
		id   acpsdk.ToolCallId
		next acpsdk.ToolCallUpdate
	)
	switch {
	case update.ToolCall != nil:
		id = update.ToolCall.ToolCallId
		next = toolCallUpdateFromSessionUpdate(update.ToolCall)
	case update.ToolCallUpdate != nil:
		id = update.ToolCallUpdate.ToolCallId
		next = toolCallUpdateFromSessionToolCallUpdate(update.ToolCallUpdate)
	default:
		return
	}
	if id == "" {
		return
	}
	t.toolCallsMu.Lock()
	if t.permissionTools == nil {
		t.permissionTools = make(map[acpsdk.ToolCallId]acpsdk.ToolCallUpdate)
	}
	t.permissionTools[id] = mergeToolCallUpdate(t.permissionTools[id], next)
	t.toolCallsMu.Unlock()
}

func (t *activeTurn) resolvePermissionToolCall(
	toolCall acpsdk.ToolCallUpdate,
) acpsdk.ToolCallUpdate {
	if t == nil || toolCall.ToolCallId == "" {
		return toolCall
	}
	t.toolCallsMu.RLock()
	observed, ok := t.permissionTools[toolCall.ToolCallId]
	t.toolCallsMu.RUnlock()
	if !ok {
		return toolCall
	}
	resolved := mergeToolCallUpdate(observed, toolCall)
	if permissionToolNameMeta(toolCall.Meta) != "" &&
		(toolCall.Name == nil || strings.TrimSpace(*toolCall.Name) == "") {
		resolved.Name = nil
	}
	return resolved
}

func toolCallUpdateFromSessionUpdate(
	update *acpsdk.SessionUpdateToolCall,
) acpsdk.ToolCallUpdate {
	result := acpsdk.ToolCallUpdate{
		Meta:       cloneMeta(update.Meta),
		Content:    append([]acpsdk.ToolCallContent(nil), update.Content...),
		Locations:  append([]acpsdk.ToolCallLocation(nil), update.Locations...),
		Name:       cloneStringPointer(update.Name),
		RawInput:   update.RawInput,
		RawOutput:  update.RawOutput,
		ToolCallId: update.ToolCallId,
	}
	if update.Kind != "" {
		kind := update.Kind
		result.Kind = &kind
	}
	if update.Title != "" {
		title := update.Title
		result.Title = &title
	}
	return result
}

func toolCallUpdateFromSessionToolCallUpdate(
	update *acpsdk.SessionToolCallUpdate,
) acpsdk.ToolCallUpdate {
	toolCall := acpsdk.ToolCallUpdate{
		Meta:       update.Meta,
		Content:    update.Content,
		Kind:       update.Kind,
		Locations:  update.Locations,
		Name:       update.Name,
		RawInput:   update.RawInput,
		RawOutput:  update.RawOutput,
		Status:     update.Status,
		Title:      update.Title,
		ToolCallId: update.ToolCallId,
	}
	return toolCall
}

func mergeToolCallUpdate(
	base acpsdk.ToolCallUpdate,
	override acpsdk.ToolCallUpdate,
) acpsdk.ToolCallUpdate {
	merged := base
	merged.ToolCallId = override.ToolCallId
	merged.Meta = mergeMeta(base.Meta, override.Meta)
	if override.Content != nil {
		merged.Content = append([]acpsdk.ToolCallContent(nil), override.Content...)
	}
	if override.Kind != nil {
		kind := *override.Kind
		merged.Kind = &kind
	}
	if override.Locations != nil {
		merged.Locations = append([]acpsdk.ToolCallLocation(nil), override.Locations...)
	}
	if override.Name != nil {
		merged.Name = cloneStringPointer(override.Name)
	}
	if override.RawInput != nil {
		merged.RawInput = override.RawInput
	}
	if override.RawOutput != nil {
		merged.RawOutput = override.RawOutput
	}
	if override.Status != nil {
		status := *override.Status
		merged.Status = &status
	}
	if override.Title != nil {
		title := *override.Title
		merged.Title = &title
	}
	return merged
}

func permissionToolNameMeta(meta map[string]any) string {
	name, _ := meta[permissionMetaToolName].(string)
	return strings.TrimSpace(name)
}

func cloneStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func (r *activeTurnRegistry) set(sessionID acpsdk.SessionId, turn *activeTurn) {
	if r == nil || turn == nil {
		return
	}
	r.mu.Lock()
	r.turns[sessionID] = turn
	r.mu.Unlock()
}

func (r *activeTurnRegistry) clear(sessionID acpsdk.SessionId, turn *activeTurn) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.turns[sessionID] == turn {
		delete(r.turns, sessionID)
	}
	r.mu.Unlock()
}

func (r *activeTurnRegistry) get(sessionID acpsdk.SessionId) (*activeTurn, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	turn, ok := r.turns[sessionID]
	r.mu.RUnlock()
	return turn, ok
}

func (r *activeTurnRegistry) failAll(err error) {
	if r == nil {
		return
	}
	r.mu.RLock()
	turns := make([]*activeTurn, 0, len(r.turns))
	for _, turn := range r.turns {
		turns = append(turns, turn)
	}
	r.mu.RUnlock()
	for _, turn := range turns {
		turn.fail(err)
	}
}
