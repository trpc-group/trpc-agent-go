//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcp

import (
	"context"
	"errors"
	"net/http/httptrace"
	"strings"
	"sync"

	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

// sessionRecoveryError authorizes replacement only for a locally unavailable
// client before dispatch or a confirmed rejection of the current HTTP session.
type sessionRecoveryError struct{ error }

func (e *sessionRecoveryError) Unwrap() error { return e.error }

func (m *mcpSessionManager) reconnectEnabled() bool {
	return m.sessionReconnectConfig != nil && m.sessionReconnectConfig.EnableAutoReconnect
}

func (m *mcpSessionManager) isStreamable() bool {
	return m.config.Transport == string(transportStreamable) || m.config.Transport == "streamable_http"
}

// isToolCallBusinessError recognizes SDK v0.0.21's unwrapped JSON-RPC error
// wording only to preserve business-error messaging, never to permit recovery.
// Other failures get an uncertainty warning, including untyped result-decoding
// errors returned after the server may have committed the tool's effects.
func isToolCallBusinessError(err error) bool {
	return errors.Unwrap(err) == nil && strings.HasPrefix(err.Error(), "tool call error: ")
}

// traceSessionRequest runs under m.mu.RLock. It observes headers after user
// hooks without replacing handlers, options, or the caller's HTTP trace.
func (m *mcpSessionManager) traceSessionRequest(ctx context.Context) (context.Context, *sessionHTTPTrace) {
	if (!m.reconnectEnabled() && m.catalog == nil) || !m.isStreamable() {
		return ctx, nil
	}
	session, ok := m.client.(mcp.SessionClient)
	if !ok {
		return ctx, nil
	}
	id := session.GetSessionID()
	if id == "" {
		return ctx, nil
	}
	evidence := &sessionHTTPTrace{sessionID: id}
	return httptrace.WithClientTrace(ctx, evidence.trace()), evidence
}

func (m *mcpSessionManager) sessionRequestError(ctx context.Context, evidence *sessionHTTPTrace, err error, prefix string) error {
	reconnectEnabled := m.reconnectEnabled()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if reconnectEnabled && !errors.Is(err, ctxErr) {
			return errors.Join(err, ctxErr)
		}
		return err
	}
	if evidence != nil && evidence.rejectedSession(err, prefix) {
		if m.catalog != nil {
			m.catalog.discard()
		}
		if reconnectEnabled {
			return &sessionRecoveryError{err}
		}
	}
	return err
}

// sessionHTTPTrace belongs to one SDK operation, not to the recovery loop.
// Missing, changed, or duplicate session headers and multiple writes fail closed.
// Absence of trace events never proves that an opaque handler did not dispatch.
type sessionHTTPTrace struct {
	mu           sync.Mutex
	sessionID    string
	headerID     string
	writes       int
	headerFields int
}

func (e *sessionHTTPTrace) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		WroteHeaderField: func(key string, values []string) {
			if !strings.EqualFold(key, "Mcp-Session-Id") {
				return
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			e.headerFields++
			if len(values) == 1 {
				e.headerID = values[0]
			}
		},
		WroteHeaders: func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.writes++
		},
	}
}

func (e *sessionHTTPTrace) rejectedSession(err error, prefix string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sessionID == "" || e.headerID != e.sessionID || e.headerFields != 1 || e.writes != 1 {
		return false
	}
	status := errors.Unwrap(err)
	// SDK v0.0.21 legacy non-SSE status errors wrap this sentinel directly.
	// Handler errors instead unwrap to multiple causes, including when their
	// text is identical after a successful execution. Text alone is not proof.
	// An unknown SDK wrapper fails closed until its provenance is reviewed.
	return status != nil && errors.Unwrap(status) == mcp.ErrHTTPRequestFailed &&
		status.Error() == "HTTP request failed: status code 404" &&
		err.Error() == prefix+status.Error()
}
