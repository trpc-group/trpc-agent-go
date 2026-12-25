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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const permissionMetaToolName = "trpc_agent.tool_name"

func (c *protocolClient) checkPermission(
	ctx context.Context,
	request acpsdk.RequestPermissionRequest,
) (acpsdk.RequestPermissionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	call := metaCall{}
	if c.sessions != nil {
		if binding := c.sessions.lookupByIDForProcess(request.SessionId, c.process); binding != nil {
			call = metaCallForKey(binding.key)
		}
	}
	call.acpSessionID = string(request.SessionId)
	var turn *activeTurn
	ok := false
	if turns := c.processActiveTurns(); turns != nil {
		turn, ok = turns.get(request.SessionId)
	}
	if ok && turn != nil && turn.invocation != nil {
		call.invocationID = turn.invocation.InvocationID
	}
	callbackCtx, callbackCancel := mergeCallbackContext(ctx, turn)
	defer callbackCancel()
	deliverMeta(
		callbackCtx,
		c.metaObserver,
		call,
		MetaOperationPermission,
		MetaSourcePermission,
		request.Meta,
	)
	finish := func(
		response acpsdk.RequestPermissionResponse,
	) (acpsdk.RequestPermissionResponse, error) {
		meta, err := resolveMeta(
			callbackCtx,
			c.metaProvider,
			call.request(MetaOperationPermission, MetaTargetResponse),
		)
		if permissionContextCanceled(ctx, callbackCtx, turn) {
			debugContext(
				ctx,
				"acpagent: permission response replaced by cancellation",
				"session_id", string(request.SessionId),
				"tool_call_id", string(request.ToolCall.ToolCallId),
			)
			response = cancelledPermissionResponse()
		}
		if err != nil {
			if response.Outcome.Cancelled != nil {
				warnContext(
					ctx,
					"acpagent: permission response metadata failed",
					"session_id", string(request.SessionId),
					"tool_call_id", string(request.ToolCall.ToolCallId),
					"error", err,
				)
				response.Meta = nil
				return response, nil
			}
			return acpsdk.RequestPermissionResponse{}, err
		}
		response.Meta = meta
		return response, nil
	}
	if !ok || turn == nil || turn.invocation == nil {
		warnContext(
			ctx,
			"acpagent: permission request has no active turn",
			"session_id", string(request.SessionId),
			"tool_call_id", string(request.ToolCall.ToolCallId),
		)
		return finish(cancelledPermissionResponse())
	}
	if turn.ctx != nil && turn.ctx.Err() != nil {
		debugContext(
			ctx,
			"acpagent: permission request ignored for canceled turn",
			"session_id", string(request.SessionId),
			"invocation_id", turn.invocation.InvocationID,
			"tool_call_id", string(request.ToolCall.ToolCallId),
		)
		return finish(cancelledPermissionResponse())
	}
	policy := turn.invocation.RunOptions.ToolPermissionPolicy
	if policy == nil {
		warnContext(
			ctx,
			"acpagent: permission request rejected because no policy is configured",
			"session_id", string(request.SessionId),
			"invocation_id", turn.invocation.InvocationID,
			"tool_call_id", string(request.ToolCall.ToolCallId),
		)
		return finish(rejectedPermissionResponse(request.Options))
	}
	request.ToolCall = turn.resolvePermissionToolCall(request.ToolCall)
	permissionRequest, err := permissionRequestFromACP(request.ToolCall)
	if err != nil {
		warnContext(
			ctx,
			"acpagent: failed to build permission request",
			"session_id", string(request.SessionId),
			"invocation_id", turn.invocation.InvocationID,
			"tool_call_id", string(request.ToolCall.ToolCallId),
			"error", err,
		)
		return finish(rejectedPermissionResponse(request.Options))
	}
	permissionFields := []any{
		"session_id", string(request.SessionId),
		"invocation_id", turn.invocation.InvocationID,
		"tool_call_id", permissionRequest.ToolCallID,
		"tool_name", permissionRequest.ToolName,
		"tool_kind", permissionToolKind(request.ToolCall.Kind),
	}
	debugContext(ctx, "acpagent: checking tool permission", permissionFields...)
	if permissionContextCanceled(ctx, callbackCtx, turn) {
		debugContext(
			ctx,
			"acpagent: permission check canceled",
			append(permissionFields, "error", permissionContextError(ctx, callbackCtx, turn))...,
		)
		return finish(cancelledPermissionResponse())
	}
	decision, err := policy.CheckToolPermission(callbackCtx, permissionRequest)
	if permissionContextCanceled(ctx, callbackCtx, turn) {
		debugContext(
			ctx,
			"acpagent: permission check canceled",
			append(permissionFields, "error", permissionContextError(ctx, callbackCtx, turn))...,
		)
		return finish(cancelledPermissionResponse())
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			debugContext(
				ctx,
				"acpagent: permission check canceled",
				append(permissionFields, "error", err)...,
			)
			return finish(cancelledPermissionResponse())
		}
		warnContext(
			ctx,
			"acpagent: permission policy failed",
			append(permissionFields, "error", err)...,
		)
		return finish(rejectedPermissionResponse(request.Options))
	}
	decision, err = tool.NormalizePermissionDecision(decision)
	if err != nil {
		warnContext(
			ctx,
			"acpagent: permission decision is invalid",
			append(permissionFields, "error", err)...,
		)
		return finish(rejectedPermissionResponse(request.Options))
	}
	switch decision.Action {
	case tool.PermissionActionAllow:
		infoContext(
			ctx,
			"acpagent: tool permission allowed",
			append(permissionFields, "decision", decision.Action)...,
		)
		return finish(selectedPermissionResponse(
			request.Options,
			acpsdk.PermissionOptionKindAllowOnce,
		))
	case tool.PermissionActionDeny, tool.PermissionActionAsk:
		infoContext(
			ctx,
			"acpagent: tool permission denied",
			append(permissionFields, "decision", decision.Action)...,
		)
		return finish(rejectedPermissionResponse(request.Options))
	default:
		infoContext(
			ctx,
			"acpagent: tool permission denied",
			append(permissionFields, "decision", decision.Action)...,
		)
		return finish(rejectedPermissionResponse(request.Options))
	}
}

func permissionContextCanceled(
	requestCtx context.Context,
	callbackCtx context.Context,
	turn *activeTurn,
) bool {
	return permissionContextError(requestCtx, callbackCtx, turn) != nil
}

func permissionContextError(
	requestCtx context.Context,
	callbackCtx context.Context,
	turn *activeTurn,
) error {
	if err := requestCtx.Err(); err != nil {
		return err
	}
	if err := callbackCtx.Err(); err != nil {
		return err
	}
	if turn != nil && turn.ctx != nil {
		return turn.ctx.Err()
	}
	return nil
}

func mergeCallbackContext(
	requestCtx context.Context,
	turn *activeTurn,
) (context.Context, context.CancelFunc) {
	if turn == nil || turn.ctx == nil {
		return requestCtx, func() {}
	}
	return mergeContexts(turn.ctx, requestCtx)
}

// mergeContexts preserves values and deadlines from valueCtx while canceling
// when cancelCtx ends.
func mergeContexts(
	valueCtx context.Context,
	cancelCtx context.Context,
) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(valueCtx)
	if cancelCtx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(cancelCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func mergeContextsWithTimeout(
	valueCtx context.Context,
	cancelCtx context.Context,
	timeout time.Duration,
) (context.Context, context.CancelFunc) {
	if valueCtx == nil {
		valueCtx = context.Background()
	}
	timeoutCtx, cancelTimeout := context.WithTimeout(valueCtx, timeout)
	mergedCtx, cancelMerged := mergeContexts(timeoutCtx, cancelCtx)
	return mergedCtx, func() {
		cancelMerged()
		cancelTimeout()
	}
}

func permissionRequestFromACP(
	toolCall acpsdk.ToolCallUpdate,
) (*tool.PermissionRequest, error) {
	arguments, err := json.Marshal(toolCall.RawInput)
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal tool call input: %w", err)
	}
	title := ""
	if toolCall.Title != nil {
		title = strings.TrimSpace(*toolCall.Title)
	}
	name := permissionToolName(toolCall, title)
	metadata := permissionToolMetadata(toolCall.Kind)
	declaration := &tool.Declaration{
		Name:        name,
		Description: title,
	}
	remoteTool := &remotePermissionTool{
		declaration: declaration,
		metadata:    metadata,
	}
	return &tool.PermissionRequest{
		Tool:        remoteTool,
		ToolName:    name,
		ToolCallID:  string(toolCall.ToolCallId),
		Declaration: declaration,
		Arguments:   arguments,
		Metadata:    metadata,
	}, nil
}

func permissionToolName(toolCall acpsdk.ToolCallUpdate, title string) string {
	if toolCall.Name != nil {
		if name := strings.TrimSpace(*toolCall.Name); name != "" {
			return name
		}
	}
	if name, ok := toolCall.Meta[permissionMetaToolName].(string); ok {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	if title != "" {
		return title
	}
	return string(toolCall.ToolCallId)
}

func permissionToolMetadata(kind *acpsdk.ToolKind) tool.ToolMetadata {
	if kind == nil {
		return tool.ToolMetadata{}
	}
	switch *kind {
	case acpsdk.ToolKindRead, acpsdk.ToolKindSearch:
		return tool.ToolMetadata{
			ReadOnly:     true,
			SearchOrRead: true,
		}
	case acpsdk.ToolKindEdit, acpsdk.ToolKindDelete, acpsdk.ToolKindMove:
		return tool.ToolMetadata{Destructive: true}
	case acpsdk.ToolKindExecute, acpsdk.ToolKindFetch:
		return tool.ToolMetadata{OpenWorld: true}
	default:
		return tool.ToolMetadata{}
	}
}

func permissionToolKind(kind *acpsdk.ToolKind) string {
	if kind == nil {
		return ""
	}
	return string(*kind)
}

func selectedPermissionResponse(
	options []acpsdk.PermissionOption,
	kind acpsdk.PermissionOptionKind,
) acpsdk.RequestPermissionResponse {
	for _, option := range options {
		if option.Kind == kind {
			return acpsdk.RequestPermissionResponse{
				Outcome: acpsdk.NewRequestPermissionOutcomeSelected(option.OptionId),
			}
		}
	}
	return cancelledPermissionResponse()
}

func rejectedPermissionResponse(
	options []acpsdk.PermissionOption,
) acpsdk.RequestPermissionResponse {
	return selectedPermissionResponse(options, acpsdk.PermissionOptionKindRejectOnce)
}

func cancelledPermissionResponse() acpsdk.RequestPermissionResponse {
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.NewRequestPermissionOutcomeCancelled(),
	}
}

type remotePermissionTool struct {
	declaration *tool.Declaration
	metadata    tool.ToolMetadata
}

func (t *remotePermissionTool) Declaration() *tool.Declaration {
	return t.declaration
}

func (t *remotePermissionTool) ToolMetadata() tool.ToolMetadata {
	return t.metadata
}
