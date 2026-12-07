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
	"fmt"
	"strings"
	"sync"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

func TestFormatLogMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		message string
		fields  []any
		want    string
	}{
		{
			name:    "no fields",
			message: "acpagent: ready",
			want:    "acpagent: ready",
		},
		{
			name:    "structured fields",
			message: "acpagent: closed ACP session",
			fields: []any{
				"app", "opencode-acp-example",
				"user_id", "demo-user",
				"session_id", "session-1",
			},
			want: "acpagent: closed ACP session app=opencode-acp-example user_id=demo-user session_id=session-1",
		},
		{
			name:    "quoted values",
			message: "acpagent: failed",
			fields:  []any{"error", errors.New("bad value")},
			want:    `acpagent: failed error="bad value"`,
		},
		{
			name:    "rpc error is redacted",
			message: "acpagent: failed",
			fields: []any{"error", &acpsdk.RequestError{
				Code:    -32603,
				Message: "prompt failed",
				Data:    map[string]any{"api_key": "super-secret-api-key"},
			}},
			want: `acpagent: failed error="acp rpc error (code -32603, message prompt failed)"`,
		},
		{
			name:    "wrapped rpc error is redacted",
			message: "acpagent: failed",
			fields: []any{"error", fmt.Errorf("wrapped: %w", &acpsdk.RequestError{
				Code:    -32000,
				Message: "auth failed",
				Data:    map[string]any{"api_key": "super-secret-api-key"},
			})},
			want: `acpagent: failed error="acp rpc error (code -32000, message auth failed)"`,
		},
		{
			name:    "joined rpc error is redacted",
			message: "acpagent: failed",
			fields: []any{"error", errors.Join(
				errors.New("local failure"),
				&acpsdk.RequestError{
					Code:    -32001,
					Message: "auth failed",
					Data:    map[string]any{"api_key": "super-secret-api-key"},
				},
			)},
			want: `acpagent: failed error="acp rpc error (code -32001, message auth failed)"`,
		},
		{
			name:    "rpc message is sanitized",
			message: "acpagent: failed",
			fields: []any{"error", &acpsdk.RequestError{
				Code:    -32602,
				Message: "bad\nmessage\twith  controls",
			}},
			want: `acpagent: failed error="acp rpc error (code -32602, message bad message with controls)"`,
		},
		{
			name:    "odd field count",
			message: "acpagent: invalid",
			fields:  []any{"agent"},
			want:    "acpagent: invalid agent",
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.want, formatLogMessage(test.message, test.fields...))
		})
	}
}

func TestSanitizeRPCLogMessage(t *testing.T) {
	t.Parallel()

	require.Empty(t, sanitizeRPCLogMessage(" \n\t "))
	require.Equal(
		t,
		"bad message with controls",
		sanitizeRPCLogMessage("bad\nmessage\twith\x00controls"),
	)
	long := strings.Repeat("x", maxRPCLogMessageRunes+10)
	require.Equal(
		t,
		strings.Repeat("x", maxRPCLogMessageRunes)+"...",
		sanitizeRPCLogMessage(long),
	)
}

type capturedErrorLogs struct {
	mu       sync.Mutex
	messages []string
}

type capturedWarnLogs struct {
	mu       sync.Mutex
	messages []string
}

func captureACPErrorLogs(t *testing.T) *capturedErrorLogs {
	t.Helper()

	capture := &capturedErrorLogs{}
	original := log.ErrorContext
	log.ErrorContext = func(_ context.Context, args ...any) {
		capture.mu.Lock()
		capture.messages = append(capture.messages, fmt.Sprint(args...))
		capture.mu.Unlock()
	}
	t.Cleanup(func() {
		log.ErrorContext = original
	})
	return capture
}

func captureACPWarnLogs(t *testing.T) *capturedWarnLogs {
	t.Helper()

	capture := &capturedWarnLogs{}
	original := log.WarnContext
	log.WarnContext = func(_ context.Context, args ...any) {
		capture.mu.Lock()
		capture.messages = append(capture.messages, fmt.Sprint(args...))
		capture.mu.Unlock()
	}
	t.Cleanup(func() {
		log.WarnContext = original
	})
	return capture
}

func (c *capturedErrorLogs) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.messages, "\n")
}

func (c *capturedWarnLogs) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.messages, "\n")
}

func (c *capturedWarnLogs) reset() {
	c.mu.Lock()
	c.messages = nil
	c.mu.Unlock()
}
