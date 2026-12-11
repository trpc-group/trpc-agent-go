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

	acpsdk "github.com/coder/acp-go-sdk"
)

// protocolClient implements ACP client callbacks.
type protocolClient struct {
	process      *processConnection
	sessions     *acpSessionStore
	metaProvider MetaProvider
	metaObserver MetaObserver
	extension    ExtensionMethodHandler
}

var _ acpsdk.Client = (*protocolClient)(nil)
var _ acpsdk.ExtensionMethodHandler = (*protocolClient)(nil)

// HandleExtensionMethod handles inbound ACP extension methods.
func (c *protocolClient) HandleExtensionMethod(
	ctx context.Context,
	method string,
	params json.RawMessage,
) (any, error) {
	if c.extension == nil {
		return nil, acpsdk.NewMethodNotFound(method)
	}
	result, err := c.extension.HandleExtensionMethod(ctx, ExtensionMethodCall{
		Method: method,
		Params: append(json.RawMessage(nil), params...),
	})
	if errors.Is(err, ErrExtensionMethodNotHandled) {
		debugContext(
			ctx,
			"acpagent: extension method not handled",
			"method", method,
		)
		return nil, acpsdk.NewMethodNotFound(method)
	}
	return result, err
}

func (*protocolClient) ReadTextFile(
	ctx context.Context,
	_ acpsdk.ReadTextFileRequest,
) (acpsdk.ReadTextFileResponse, error) {
	logUnsupportedClientMethod(ctx, acpsdk.ClientMethodFsReadTextFile)
	return acpsdk.ReadTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsReadTextFile)
}

func (*protocolClient) WriteTextFile(
	ctx context.Context,
	_ acpsdk.WriteTextFileRequest,
) (acpsdk.WriteTextFileResponse, error) {
	logUnsupportedClientMethod(ctx, acpsdk.ClientMethodFsWriteTextFile)
	return acpsdk.WriteTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsWriteTextFile)
}

func (c *protocolClient) RequestPermission(
	ctx context.Context,
	request acpsdk.RequestPermissionRequest,
) (acpsdk.RequestPermissionResponse, error) {
	return c.checkPermission(ctx, request)
}

func (c *protocolClient) SessionUpdate(
	ctx context.Context,
	notification acpsdk.SessionNotification,
) error {
	call := metaCall{}
	var binding *acpSession
	if c.sessions != nil {
		binding = c.sessions.lookupByIDForProcess(notification.SessionId, c.process)
		if binding != nil {
			call = metaCallForKey(binding.key)
		}
	}
	if update := notification.Update.ConfigOptionUpdate; update != nil {
		handled := false
		if c.sessions != nil {
			handled = c.sessions.applyOrStageSessionConfig(
				c.process,
				notification.SessionId,
				update.ConfigOptions,
			)
		}
		if !handled {
			debugContext(
				ctx,
				"acpagent: session config update dropped without an active session acquisition",
				"session_id", string(notification.SessionId),
			)
		}
	}
	var (
		turn *activeTurn
		ok   bool
	)
	if turns := c.processActiveTurns(); turns != nil {
		turn, ok = turns.get(notification.SessionId)
		if ok &&
			turn != nil &&
			turn.invocation != nil {
			call.invocationID = turn.invocation.InvocationID
		}
	}
	call.acpSessionID = string(notification.SessionId)
	callbackCtx, callbackCancel := mergeCallbackContext(ctx, turn)
	defer callbackCancel()
	deliverMeta(
		callbackCtx,
		c.metaObserver,
		call,
		MetaOperationSessionUpdate,
		MetaSourceNotification,
		notification.Meta,
	)
	if !ok {
		debugContext(
			ctx,
			"acpagent: session update dropped without a matching active turn",
			"session_id", string(notification.SessionId),
			"update_kind", sessionUpdateKind(notification.Update),
		)
		return nil
	}
	if turn.ctx != nil && turn.ctx.Err() != nil {
		debugContext(
			ctx,
			"acpagent: session update dropped for canceled turn",
			"session_id", string(notification.SessionId),
			"update_kind", sessionUpdateKind(notification.Update),
		)
		return nil
	}
	turn.observeToolCall(notification.Update)
	if err := turn.enqueue(notification); err != nil {
		invocationID := ""
		if turn.invocation != nil {
			invocationID = turn.invocation.InvocationID
		}
		warnContext(
			ctx,
			"acpagent: session update queue overflow",
			"session_id", string(notification.SessionId),
			"invocation_id", invocationID,
			"update_kind", sessionUpdateKind(notification.Update),
			"error", err,
		)
		return err
	}
	return nil
}

func (c *protocolClient) processActiveTurns() *activeTurnRegistry {
	if c == nil || c.process == nil {
		return nil
	}
	return c.process.activeTurns
}

func (*protocolClient) CreateTerminal(
	ctx context.Context,
	_ acpsdk.CreateTerminalRequest,
) (acpsdk.CreateTerminalResponse, error) {
	logUnsupportedClientMethod(ctx, acpsdk.ClientMethodTerminalCreate)
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalCreate)
}

func (*protocolClient) KillTerminal(
	ctx context.Context,
	_ acpsdk.KillTerminalRequest,
) (acpsdk.KillTerminalResponse, error) {
	logUnsupportedClientMethod(ctx, acpsdk.ClientMethodTerminalKill)
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalKill)
}

func (*protocolClient) TerminalOutput(
	ctx context.Context,
	_ acpsdk.TerminalOutputRequest,
) (acpsdk.TerminalOutputResponse, error) {
	logUnsupportedClientMethod(ctx, acpsdk.ClientMethodTerminalOutput)
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalOutput)
}

func (*protocolClient) ReleaseTerminal(
	ctx context.Context,
	_ acpsdk.ReleaseTerminalRequest,
) (acpsdk.ReleaseTerminalResponse, error) {
	logUnsupportedClientMethod(ctx, acpsdk.ClientMethodTerminalRelease)
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalRelease)
}

func (*protocolClient) WaitForTerminalExit(
	ctx context.Context,
	_ acpsdk.WaitForTerminalExitRequest,
) (acpsdk.WaitForTerminalExitResponse, error) {
	logUnsupportedClientMethod(ctx, acpsdk.ClientMethodTerminalWaitForExit)
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalWaitForExit)
}

func logUnsupportedClientMethod(ctx context.Context, method string) {
	warnContext(ctx, "acpagent: unsupported client method called", "method", method)
}
