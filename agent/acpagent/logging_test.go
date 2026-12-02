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

type capturedErrorLogs struct {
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

func (c *capturedErrorLogs) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.messages, "\n")
}
