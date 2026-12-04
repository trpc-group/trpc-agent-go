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
	"fmt"
	"maps"
	"slices"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// MetaOperation identifies the ACP operation associated with metadata.
type MetaOperation string

const (
	// MetaOperationInitialize identifies process-level initialization.
	MetaOperationInitialize MetaOperation = "initialize"
	// MetaOperationAuthenticate identifies process-level authentication requests and responses.
	// Authenticate request metadata merges MetaProvider output with
	// AuthSelection.Meta; selection metadata wins on top-level key conflicts.
	MetaOperationAuthenticate MetaOperation = "authenticate"
	// MetaOperationSessionNew identifies session creation.
	MetaOperationSessionNew MetaOperation = "session/new"
	// MetaOperationSessionLoad identifies session loading.
	MetaOperationSessionLoad MetaOperation = "session/load"
	// MetaOperationSessionResume identifies session resumption.
	MetaOperationSessionResume MetaOperation = "session/resume"
	// MetaOperationSessionUpdate identifies an inbound session update notification.
	MetaOperationSessionUpdate MetaOperation = "session/update"
	// MetaOperationSessionClose identifies session closing.
	MetaOperationSessionClose MetaOperation = "session/close"
	// MetaOperationSessionPrompt identifies prompt execution.
	MetaOperationSessionPrompt MetaOperation = "session/prompt"
	// MetaOperationSessionConfigOption identifies session config changes.
	MetaOperationSessionConfigOption MetaOperation = "session/set_config_option"
	// MetaOperationPermission identifies permission requests and responses.
	MetaOperationPermission MetaOperation = "session/request_permission"
)

// MetaTarget identifies where ACP metadata is attached.
type MetaTarget string

const (
	// MetaTargetRequest identifies the top-level _meta field of a request or notification.
	MetaTargetRequest MetaTarget = "request"
	// MetaTargetClientCapabilities identifies clientCapabilities._meta.
	MetaTargetClientCapabilities MetaTarget = "client_capabilities"
	// MetaTargetAuthCapabilities identifies clientCapabilities.auth._meta.
	MetaTargetAuthCapabilities MetaTarget = "auth_capabilities"
	// MetaTargetResponse identifies the top-level _meta field of a response.
	MetaTargetResponse MetaTarget = "response"
)

// MetaSource identifies where observed metadata originated.
type MetaSource string

const (
	// MetaSourceResponse identifies metadata from a response.
	MetaSourceResponse MetaSource = "response"
	// MetaSourceNotification identifies metadata from a notification.
	MetaSourceNotification MetaSource = "notification"
	// MetaSourcePermission identifies metadata from a permission request.
	MetaSourcePermission MetaSource = "permission"
)

// MetaRequest describes one outbound metadata request.
type MetaRequest struct {
	// Operation identifies the ACP operation about to be sent.
	Operation MetaOperation
	// Target identifies where the returned metadata will be attached.
	Target MetaTarget
	// SessionKey identifies the framework session for session-scoped operations.
	// It is nil for process-scoped initialize and authenticate operations.
	SessionKey *session.Key
	// InvocationID identifies the framework invocation for invocation-scoped
	// operations. It is empty for process-scoped operations.
	InvocationID string
	// ACPSessionID identifies the ACP session for session-scoped operations.
	// It is empty for process-scoped operations and before a session is created.
	ACPSessionID string
}

type metaProviderError struct {
	Request MetaRequest
	Err     error
}

func (e *metaProviderError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf(
		"acpagent: resolve %s %s meta: %v",
		e.Request.Operation,
		e.Request.Target,
		e.Err,
	)
}

func (e *metaProviderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// MetaProvider supplies metadata immediately before an ACP message is sent.
//
// The returned map is written as the target object's _meta field. Callers must
// return a JSON-serializable snapshot and must not rely on the framework to log
// or persist it. A provider may be called concurrently.
//
// Initialize and authenticate metadata is process-scoped and does not include
// framework session or invocation identity. Session operations include the
// applicable session identifiers.
//
// MetaProvider is not called for terminal authentication. Terminal login
// metadata comes from the advertised AuthMethod and AuthSelection.Meta.
//
// For a callback associated with an active prompt turn, ctx carries the
// invocation context and is canceled when either the invocation or the inbound
// ACP request ends.
type MetaProvider interface {
	// Meta returns metadata for one ACP operation target.
	Meta(ctx context.Context, request MetaRequest) (map[string]any, error)
}

// MetaProviderFunc adapts a function into a MetaProvider.
type MetaProviderFunc func(context.Context, MetaRequest) (map[string]any, error)

// Meta implements MetaProvider.
func (f MetaProviderFunc) Meta(
	ctx context.Context,
	request MetaRequest,
) (map[string]any, error) {
	if f == nil {
		return nil, fmt.Errorf("acpagent: meta provider is nil")
	}
	return f(ctx, request)
}

// InboundMeta describes metadata received from an ACP agent.
type InboundMeta struct {
	// Operation identifies the ACP operation that produced the metadata.
	Operation MetaOperation
	// Source identifies the protocol object that contained the metadata.
	Source MetaSource
	// SessionKey identifies the framework session for session-scoped operations.
	// It is nil for process-scoped initialize and authenticate operations.
	SessionKey *session.Key
	// InvocationID identifies the framework invocation for invocation-scoped
	// operations. It is empty for process-scoped operations.
	InvocationID string
	// ACPSessionID identifies the ACP session for session-scoped operations.
	// It is empty for process-scoped operations and before a session is created.
	ACPSessionID string
	// Meta contains the received metadata.
	Meta map[string]any
}

// MetaObserver observes metadata received from an ACP agent.
//
// An observer may be called concurrently for different operations or sessions.
// For a callback associated with an active prompt turn, ctx carries the
// invocation context and is canceled when either the invocation or the inbound
// ACP message ends.
type MetaObserver interface {
	// ObserveMeta receives metadata for one inbound ACP object.
	//
	// The method is best effort: it cannot change the protocol response and
	// should return quickly. Implementations that perform I/O should enqueue the
	// data for asynchronous processing.
	ObserveMeta(ctx context.Context, meta InboundMeta)
}

// MetaObserverFunc adapts a function into a MetaObserver.
type MetaObserverFunc func(context.Context, InboundMeta)

// ObserveMeta implements MetaObserver.
func (f MetaObserverFunc) ObserveMeta(ctx context.Context, meta InboundMeta) {
	if f != nil {
		f(ctx, meta)
	}
}

type metaCall struct {
	sessionKey   *session.Key
	invocationID string
	acpSessionID string
}

func metaCallForProcess() metaCall {
	return metaCall{}
}

func metaCallFromInvocation(invocation *agent.Invocation) metaCall {
	if invocation == nil || invocation.Session == nil {
		return metaCall{invocationID: invocationID(invocation)}
	}
	key := session.Key{
		AppName:   invocation.Session.AppName,
		UserID:    invocation.Session.UserID,
		SessionID: invocation.Session.ID,
	}
	return metaCall{
		sessionKey:   &key,
		invocationID: invocationID(invocation),
	}
}

func metaCallForKey(key session.Key) metaCall {
	return metaCall{sessionKey: &key}
}

func invocationID(invocation *agent.Invocation) string {
	if invocation == nil {
		return ""
	}
	return invocation.InvocationID
}

func (c metaCall) request(
	operation MetaOperation,
	target MetaTarget,
) MetaRequest {
	return MetaRequest{
		Operation:    operation,
		Target:       target,
		SessionKey:   cloneSessionKey(c.sessionKey),
		InvocationID: c.invocationID,
		ACPSessionID: c.acpSessionID,
	}
}

func resolveMeta(
	ctx context.Context,
	provider MetaProvider,
	request MetaRequest,
) (map[string]any, error) {
	if provider == nil {
		return nil, nil
	}
	meta, err := provider.Meta(ctx, request)
	if err != nil {
		return nil, &metaProviderError{
			Request: request,
			Err:     err,
		}
	}
	return cloneMeta(meta), nil
}

func (m *connectionManager) providerMeta(
	ctx context.Context,
	call metaCall,
	operation MetaOperation,
	target MetaTarget,
) (map[string]any, error) {
	return resolveMeta(ctx, m.metaProvider, call.request(operation, target))
}

func deliverMeta(
	ctx context.Context,
	observer MetaObserver,
	call metaCall,
	operation MetaOperation,
	source MetaSource,
	meta map[string]any,
) {
	if observer == nil || len(meta) == 0 {
		return
	}
	observer.ObserveMeta(ctx, InboundMeta{
		Operation:    operation,
		Source:       source,
		SessionKey:   cloneSessionKey(call.sessionKey),
		InvocationID: call.invocationID,
		ACPSessionID: call.acpSessionID,
		Meta:         cloneMeta(meta),
	})
}

func (m *connectionManager) observerMeta(
	ctx context.Context,
	call metaCall,
	operation MetaOperation,
	source MetaSource,
	meta map[string]any,
) {
	deliverMeta(ctx, m.metaObserver, call, operation, source, meta)
}

func cloneMeta(meta map[string]any) map[string]any {
	cloned := maps.Clone(meta)
	for key, value := range cloned {
		cloned[key] = cloneMetaValue(value)
	}
	return cloned
}

func mergeMeta(base, override map[string]any) map[string]any {
	if base == nil && override == nil {
		return nil
	}
	merged := cloneMeta(base)
	if merged == nil {
		merged = maps.Clone(override)
	}
	for key, value := range override {
		merged[key] = cloneMetaValue(value)
	}
	return merged
}

func cloneMetaValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneMeta(typed)
	case []any:
		cloned := slices.Clone(typed)
		for index, item := range typed {
			cloned[index] = cloneMetaValue(item)
		}
		return cloned
	default:
		return value
	}
}

func cloneSessionKey(key *session.Key) *session.Key {
	if key == nil {
		return nil
	}
	cloned := *key
	return &cloned
}
