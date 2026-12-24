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
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"

	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

const maxSessionHTTPWrites = 10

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

func (m *mcpSessionManager) sessionRequestError(ctx context.Context, evidence *sessionHTTPTrace, err error, prefix string) error {
	if !m.reconnectEnabled() {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if !errors.Is(err, ctxErr) {
			return errors.Join(err, ctxErr)
		}
		return err
	}
	if evidence != nil && evidence.rejectedSession(err, prefix) {
		return &sessionRecoveryError{err}
	}
	return err
}

// sessionHTTPTrace belongs to one SDK operation, not to the recovery loop.
// Every write must carry the current session ID exactly once. A direct write is
// sufficient for a 404. Multiple writes are accepted only as a bounded redirect
// chain identified by net/http's automatically added Referer header while the
// Host and all other headers, including request body framing, stay unchanged.
// Repeated handler dispatches therefore fail closed.
type sessionHTTPTrace struct {
	mu            sync.Mutex
	sessionID     string
	writes        int
	sessionValid  bool
	redirectValid bool
	initial       map[string][]string
	current       map[string][]string
	currentID     string
	currentFields int
}

func newSessionHTTPTrace(sessionID string) *sessionHTTPTrace {
	return &sessionHTTPTrace{
		sessionID:     sessionID,
		sessionValid:  true,
		redirectValid: true,
	}
}

func (e *sessionHTTPTrace) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		WroteHeaderField: func(key string, values []string) {
			e.mu.Lock()
			defer e.mu.Unlock()
			key = http.CanonicalHeaderKey(key)
			if e.current == nil {
				e.current = make(map[string][]string)
			}
			e.current[key] = append(e.current[key], values...)
			if key == "Mcp-Session-Id" {
				e.currentFields++
				if len(values) != 1 || values[0] != e.sessionID {
					e.currentID = ""
					return
				}
				e.currentID = values[0]
			}
		},
		WroteHeaders: func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.currentFields != 1 || e.currentID != e.sessionID {
				e.sessionValid = false
			}
			e.writes++
			if e.writes == 1 {
				e.initial = e.current
				if _, ok := e.initial["Referer"]; ok || !hasRequestBodyFraming(e.initial) {
					e.redirectValid = false
				}
			} else if !e.redirectWriteValid() {
				e.redirectValid = false
			}
			e.current = nil
			e.currentID = ""
			e.currentFields = 0
		},
	}
}

func (e *sessionHTTPTrace) redirectWriteValid() bool {
	if !e.redirectValid {
		return false
	}
	referer := e.current["Referer"]
	if len(referer) != 1 || referer[0] == "" {
		return false
	}
	if len(e.initial) != len(e.current)-1 {
		return false
	}
	for key, values := range e.initial {
		current, ok := e.current[key]
		if !ok || !sameHeaderValues(key, values, current) {
			return false
		}
	}
	return true
}

func hasRequestBodyFraming(headers map[string][]string) bool {
	for _, key := range []string{"Content-Length", "Transfer-Encoding"} {
		if values := headers[key]; len(values) == 1 && values[0] != "" {
			return true
		}
	}
	return false
}

func sameHeaderValues(key string, first, second []string) bool {
	if len(first) != len(second) {
		return false
	}
	for i := range first {
		if key == "Host" {
			if !strings.EqualFold(first[i], second[i]) {
				return false
			}
			continue
		}
		if first[i] != second[i] {
			return false
		}
	}
	return true
}

func (e *sessionHTTPTrace) rejectedSession(err error, prefix string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sessionID == "" || !e.sessionValid || e.writes == 0 {
		return false
	}
	if e.writes > 1 && (!e.redirectValid || e.writes > maxSessionHTTPWrites) {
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
