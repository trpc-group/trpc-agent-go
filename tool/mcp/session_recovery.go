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

// sessionValidationRequiredError records a session 404 whose multiple outgoing
// writes prevent proving that the current operation never ran. The current call
// is not replayed; a later independent operation must validate the session.
type sessionValidationRequiredError struct{ error }

func (e *sessionValidationRequiredError) Unwrap() error { return e.error }

// sessionValidationCallerCanceledError records that a shared validation flight
// ended because its leader caller context was canceled. Live waiters may take
// over only for this outcome; internal probe or initialization timeouts are
// returned to every caller without starting another flight.
type sessionValidationCallerCanceledError struct{ error }

func (e *sessionValidationCallerCanceledError) Unwrap() error { return e.error }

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
	if !m.reconnectEnabled() || !m.isStreamable() {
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
	evidence := newSessionHTTPTrace(id)
	return httptrace.WithClientTrace(ctx, evidence.trace()), evidence
}

func (m *mcpSessionManager) sessionRequestError(
	ctx context.Context,
	evidence *sessionHTTPTrace,
	err error,
	prefix string,
	allowMultipleWrites bool,
) error {
	if !m.reconnectEnabled() {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if !errors.Is(err, ctxErr) {
			return errors.Join(err, ctxErr)
		}
		return err
	}
	if evidence == nil {
		return err
	}
	switch evidence.rejection(err, prefix) {
	case sessionHTTPConfirmedRejection:
		return &sessionRecoveryError{err}
	case sessionHTTPAmbiguousRejection:
		if allowMultipleWrites {
			return &sessionRecoveryError{err}
		}
		return &sessionValidationRequiredError{err}
	}
	return err
}

// sessionHTTPTrace belongs to one SDK operation, not to the recovery loop.
// Every write must carry the current session ID exactly once. Only one write
// authorizes immediate replay; multiple writes remain ambiguous because redirects,
// transport retries, and custom handlers cannot be distinguished safely here.
type sessionHTTPTrace struct {
	mu            sync.Mutex
	sessionID     string
	writes        int
	sessionValid  bool
	currentID     string
	currentFields int
}

func newSessionHTTPTrace(sessionID string) *sessionHTTPTrace {
	return &sessionHTTPTrace{
		sessionID:    sessionID,
		sessionValid: true,
	}
}

func (e *sessionHTTPTrace) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		WroteHeaderField: func(key string, values []string) {
			if !strings.EqualFold(key, "Mcp-Session-Id") {
				return
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			e.currentFields++
			if len(values) == 1 && values[0] == e.sessionID {
				e.currentID = values[0]
				return
			}
			e.currentID = ""
		},
		WroteHeaders: func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.currentFields != 1 || e.currentID != e.sessionID {
				e.sessionValid = false
			}
			e.writes++
			e.currentID = ""
			e.currentFields = 0
		},
	}
}

type sessionHTTPRejection int

const (
	sessionHTTPNoRejection sessionHTTPRejection = iota
	sessionHTTPConfirmedRejection
	sessionHTTPAmbiguousRejection
)

func (e *sessionHTTPTrace) rejection(err error, prefix string) sessionHTTPRejection {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sessionID == "" || !e.sessionValid || e.writes == 0 {
		return sessionHTTPNoRejection
	}
	status := errors.Unwrap(err)
	// SDK v0.0.21 legacy non-SSE status errors wrap this sentinel directly.
	// Handler errors instead unwrap to multiple causes, including when their
	// text is identical after a successful execution. Text alone is not proof.
	// An unknown SDK wrapper fails closed until its provenance is reviewed.
	if status == nil || errors.Unwrap(status) != mcp.ErrHTTPRequestFailed ||
		status.Error() != "HTTP request failed: status code 404" ||
		err.Error() != prefix+status.Error() {
		return sessionHTTPNoRejection
	}
	if e.writes == 1 {
		return sessionHTTPConfirmedRejection
	}
	return sessionHTTPAmbiguousRejection
}
