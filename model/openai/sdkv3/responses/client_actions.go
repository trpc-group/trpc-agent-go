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
	"context"
	"errors"
	"fmt"
	"slices"

	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
)

// CompleteProviderActions answers native client searches and video calls in
// output order. It never runs hosted actions or ordinary functions. A resumed
// round skips results already persisted for that response.
func (m *Model) CompleteProviderActions(
	ctx context.Context,
	request *model.Request,
	response *model.Response,
) ([]model.Message, error) {
	calls, err := pendingClientActions(response, m.Info())
	if err != nil || len(calls) == 0 {
		return nil, err
	}
	if request == nil {
		return nil, errors.New("openai/responses: completing a client action requires the model request")
	}
	results := request.Messages
	exact := false
	if actions := providerdata.ActionToolsFromContext(ctx); actions != nil && actions.SavedResults != nil {
		results = actions.SavedResults
		exact = true
	}
	answered, err := answeredClientActions(results, m.Info(), exact)
	if err != nil {
		return nil, err
	}
	reads, err := m.validateActions(ctx, request, calls, answered)
	if err != nil {
		return nil, err
	}
	var plan *toolPlan
	if slices.ContainsFunc(calls, func(c nativeItem) bool { return c.Type == outputTypeToolSearchCall }) {
		plan, err = m.clientSearchPlan(ctx, request, response)
		if err != nil {
			return nil, err
		}
	}
	messages := make([]model.Message, 0, len(calls))
	loaded := make(map[wireFunction]bool)
	for _, call := range calls {
		if answered[call.CallID] != "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var msg model.Message
		if call.IsVideoCall() {
			msg, err = m.completeVideo(ctx, call, reads[call.CallID])
			if err != nil {
				return nil, fmt.Errorf("openai/responses: client %s %q: %w", call.Type, call.CallID, err)
			}
		} else {
			var result []ToolSearchEntry
			if plan != nil {
				result, err = m.runClientToolSearch(ctx, call, plan, loaded)
				if err != nil {
					return nil, err
				}
			}
			msg, err = m.toolSearchOutputMessage(ctx, call.CallID, result, plan, loaded)
			if err != nil {
				return nil, fmt.Errorf("openai/responses: client tool search %q: %w", call.CallID, err)
			}
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

// Validate the entire round before running even the first handler. This
// covers direct callers, callback edits and resumption from persisted data.
func (m *Model) validateActions(ctx context.Context, req *model.Request, calls []nativeItem, answered map[string]string) (map[string]video.ReadRequest, error) {
	seen := make(map[string]bool)
	var sources *videoSources
	var reads map[string]video.ReadRequest
	for _, call := range calls {
		if seen[call.CallID] {
			return nil, fmt.Errorf("openai/responses: duplicate client action %q", call.CallID)
		}
		seen[call.CallID] = true
		if saved := answered[call.CallID]; saved != "" && saved != actionOutputType(call.Type) {
			return nil, fmt.Errorf("openai/responses: saved %s does not answer %s %q", saved, call.Type, call.CallID)
		}
		if !call.IsVideoCall() {
			continue
		}
		if sources == nil {
			if err := m.checkClientVideo(ctx); err != nil {
				return nil, err
			}
			var err error
			sources, err = collectVideoSources(req.Messages)
			if err != nil {
				return nil, err
			}
			reads = make(map[string]video.ReadRequest)
		}
		if err := sources.check(call); err != nil {
			return nil, fmt.Errorf("openai/responses: %w", err)
		}
		if call.Type == responseshistory.VideoReadCall {
			read, err := parseVideoRead(call)
			if err != nil {
				return nil, fmt.Errorf("openai/responses: video_read_call %q: %w", call.CallID, err)
			}
			reads[call.CallID] = read
		}
	}
	return reads, nil
}

func (m *Model) clientSearchPlan(ctx context.Context, request *model.Request, response *model.Response) (*toolPlan, error) {
	configured := m.toolSearch.mode == toolSearchClient && m.toolSearch.handler != nil
	disabled := modelrequest.ToolsDisabled(ctx)
	if !configured {
		// Preserve a streamed ordinary call by answering the unavailable
		// search with no tools or bindings.
		if !disabled && hasRegisteredStreamedFunction(request, response) {
			return nil, nil
		}
		return nil, errors.New("openai/responses: the response requests a client tool search, but client tool search is not configured")
	}
	if disabled {
		return nil, errors.New("openai/responses: the response requests a client tool search while tools are disabled")
	}
	return m.planTools(ctx, request)
}

func answeredClientActions(messages []model.Message, info model.Info, exact bool) (map[string]string, error) {
	answered := make(map[string]string)
	previous := newCallTracker()
	for _, msg := range messages {
		data := msg.ProviderData
		// A direct caller may supply completed actions from previous models
		// alongside this round. Validate their pairs without counting them here.
		foreign := !exact && data != nil && data.Protocol == info.ProviderDataProtocol && data.Model != info.Name
		switch {
		case msg.Role == model.RoleTool && data != nil:
		case exact:
			return nil, errors.New("openai/responses: invalid saved action result")
		case msg.Role == model.RoleAssistant && foreign:
		default:
			continue
		}
		producer := info
		if foreign {
			producer.Name = data.Model
		}
		items, err := readSavedActions(msg, producer)
		if err != nil {
			return nil, fmt.Errorf("openai/responses: invalid saved action result: %w", err)
		}
		if !foreign {
			if answered[msg.ToolID] != "" {
				return nil, fmt.Errorf("openai/responses: duplicate saved action result for %q", msg.ToolID)
			}
			answered[msg.ToolID] = items[0].Type
			continue
		}
		for _, item := range items {
			if !isActionItem(item) {
				continue
			}
			if err := previous.track(item, msg.Role, producer.Name); err != nil {
				return nil, fmt.Errorf("openai/responses: invalid saved action history: %w", err)
			}
		}
	}
	if err := previous.checkActionResults(true); err != nil {
		return nil, fmt.Errorf("openai/responses: invalid saved action history: %w", err)
	}
	return answered, nil
}

func readSavedActions(msg model.Message, producer model.Info) ([]nativeItem, error) {
	if err := providerdata.ValidateMessage(msg, producer); err != nil {
		return nil, err
	}
	items, err := responseshistory.ReadCompletedWithActions(msg.ProviderData.Payload)
	if err != nil {
		return nil, err
	}
	if msg.Role == model.RoleTool && !isClientActionResult(items, msg.ToolID) {
		return nil, fmt.Errorf("tool message does not answer call_id %q", msg.ToolID)
	}
	return items, nil
}

func isActionItem(item nativeItem) bool {
	return item.Type == outputTypeToolSearchCall || item.Type == outputTypeToolSearchOutput ||
		item.IsVideoCall() || item.IsVideoOutput()
}

func isClientActionResult(items []nativeItem, callID string) bool {
	return len(items) == 1 && (items[0].Type == outputTypeToolSearchOutput || items[0].IsVideoOutput()) &&
		items[0].Execution == executionClient && items[0].CallID == callID
}

// pendingClientActions returns the client actions recorded in a
// completed response of this model.
func pendingClientActions(response *model.Response, info model.Info) ([]nativeItem, error) {
	if response == nil || response.IsPartial || response.Error != nil {
		return nil, nil
	}
	var calls []nativeItem
	for _, choice := range response.Choices {
		data := choice.Message.ProviderData
		if data == nil {
			continue
		}
		if data.Protocol != info.ProviderDataProtocol || data.Model != info.Name {
			return nil, fmt.Errorf("openai/responses: provider data belongs to protocol %q and model %q, not %q and %q",
				data.Protocol, data.Model, info.ProviderDataProtocol, info.Name)
		}
		pending, err := clientActionItems(data)
		if err != nil {
			return nil, err
		}
		calls = append(calls, pending...)
	}
	return calls, nil
}

func clientActionItems(data *model.ProviderData) ([]nativeItem, error) {
	items, err := responseshistory.ReadCompletedWithActions(data.Payload)
	if err != nil {
		return nil, fmt.Errorf("openai/responses: invalid provider data items: %w", err)
	}
	var calls []nativeItem
	for _, item := range items {
		if (item.Type == outputTypeToolSearchCall || item.IsVideoCall()) && item.Execution == executionClient {
			calls = append(calls, item)
		}
	}
	return calls, nil
}

func clientActionIDs(data *model.ProviderData) ([]string, error) {
	calls, err := clientActionItems(data)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, call := range calls {
		ids = append(ids, call.CallID)
	}
	return ids, nil
}
