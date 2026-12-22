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
	"fmt"
	"maps"

	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type trackedAction struct {
	order      int
	kind       string
	execution  string
	producer   string
	videoRef   string
	closed     bool
	omitReplay bool
}

func actionOutputType(callType string) string {
	if callType == outputTypeToolSearchCall {
		return outputTypeToolSearchOutput
	}
	return callType + "_output"
}

func (t *callTracker) trackAction(item nativeItem, role model.Role, producer string) error {
	if role != model.RoleAssistant {
		return fmt.Errorf("%s %q must be recorded in model output", item.Type, item.CallID)
	}
	// Hosted tool search need not supply a call_id. Video always does.
	if item.Type == outputTypeToolSearchCall && item.Execution == executionServer {
		return nil
	}
	if _, ok := t.called[item.CallID]; ok || t.actions[item.CallID] != nil {
		return fmt.Errorf("duplicate %s call_id %q", item.Type, item.CallID)
	}
	call := &trackedAction{order: len(t.called) + len(t.actions), kind: item.Type, execution: item.Execution, producer: producer}
	if item.IsVideoCall() {
		if err := t.sources.check(item); err != nil {
			return err
		}
		call.videoRef = firstNonEmpty(item.VideoID, item.FileID)
	}
	if item.Type == responseshistory.VideoReadCall {
		// Hosted responses may omit parameters required for replay.
		// Invalid parameters and incomplete client calls still fail.
		_, err := parseVideoRead(item)
		if err == errMissingReadParams && item.Execution == executionServer {
			call.omitReplay = true
		} else if err != nil {
			return fmt.Errorf("video_read_call %q: %w", item.CallID, err)
		}
	}
	t.actions[item.CallID] = call
	t.actionOrder = append(t.actionOrder, item.CallID)
	return nil
}

func (t *callTracker) trackResult(item nativeItem, role model.Role, producer string) error {
	if item.Execution == executionServer {
		if role != model.RoleAssistant {
			return fmt.Errorf("hosted %s must be recorded in model output", item.Type)
		}
		if item.Type == outputTypeToolSearchOutput {
			return nil
		}
	} else if role != model.RoleTool {
		return fmt.Errorf("client %s %q must be recorded on a tool message", item.Type, item.CallID)
	}
	call := t.actions[item.CallID]
	if call == nil || call.execution != item.Execution || actionOutputType(call.kind) != item.Type {
		if item.Type == outputTypeToolSearchOutput {
			return fmt.Errorf("tool_search_output %q has no preceding tool_search_call", item.CallID)
		}
		return fmt.Errorf("%s %q has no matching preceding %s video call", item.Type, item.CallID, item.Execution)
	}
	if call.producer != producer {
		return fmt.Errorf("%s %q belongs to model %q, but its call belongs to model %q", item.Type, item.CallID, producer, call.producer)
	}
	if call.closed {
		return fmt.Errorf("duplicate %s for call_id %q", item.Type, item.CallID)
	}
	call.closed = true
	call.omitReplay = call.omitReplay || item.MissingVideoMedia
	return nil
}

// Hosted reads end with the response even if the provider omitted a result.
// Client results arrive as separate tool messages and are required for replay.
func (t *callTracker) checkActionResults(requireClient bool) error {
	for _, id := range t.actionOrder {
		call := t.actions[id]
		if call.closed {
			continue
		}
		if call.execution == executionServer && call.kind == responseshistory.VideoReadCall {
			call.closed = true
			call.omitReplay = true
			continue
		}
		if requireClient || call.execution == executionServer {
			return fmt.Errorf("%s %s %q has no %s", call.execution, call.kind, id, actionOutputType(call.kind))
		}
	}
	return nil
}

// Finalization can use saved metadata or intervals. A result for one video
// cannot cover a different reference introduced by a later tool or user.
func (t *callTracker) canReplayVideos() bool {
	pending := maps.Clone(t.sources.ids)
	for _, call := range t.actions {
		if call.videoRef != "" && call.closed && !call.omitReplay {
			delete(pending, call.videoRef)
		}
	}
	return len(pending) == 0
}

func (s *videoSources) check(item nativeItem) error {
	// History projection may not have the full request. Always check again
	// with the current request before invoking an application reader.
	if s != nil && (s.execution != item.Execution || !s.ids[firstNonEmpty(item.VideoID, item.FileID)]) {
		return fmt.Errorf("%s %q has no matching %s video reference", item.Type, item.CallID, item.Execution)
	}
	return nil
}
