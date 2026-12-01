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
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProtocolClientExtensionMethodHandler(t *testing.T) {
	t.Parallel()

	params := json.RawMessage(`{"value":"received"}`)
	client := protocolClient{
		extension: ExtensionMethodHandlerFunc(func(
			_ context.Context,
			call ExtensionMethodCall,
		) (any, error) {
			require.Equal(t, "_helper.notification", call.Method)
			require.JSONEq(t, string(params), string(call.Params))
			return map[string]any{"ok": true}, nil
		}),
	}

	result, err := client.HandleExtensionMethod(
		context.Background(),
		"_helper.notification",
		params,
	)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"ok": true}, result)
}

func TestProtocolClientExtensionMethodDefaultsToNotFound(t *testing.T) {
	t.Parallel()

	client := protocolClient{}
	_, err := client.HandleExtensionMethod(
		context.Background(),
		"_helper.notification",
		nil,
	)
	requireACPMethodNotFound(t, err, "_helper.notification")
}

func TestProtocolClientExtensionMethodNotHandled(t *testing.T) {
	t.Parallel()

	client := protocolClient{
		extension: ExtensionMethodHandlerFunc(func(
			context.Context,
			ExtensionMethodCall,
		) (any, error) {
			return nil, ErrExtensionMethodNotHandled
		}),
	}
	_, err := client.HandleExtensionMethod(
		context.Background(),
		"_helper.notification",
		nil,
	)
	requireACPMethodNotFound(t, err, "_helper.notification")
}

func TestExtensionMethodHandlerReceivesNotification(t *testing.T) {
	t.Parallel()

	calls := make(chan ExtensionMethodCall, 1)
	acpAgent := newHelperAgentWithOptions(
		t,
		"extension_notification",
		io.Discard,
		true,
		WithExtensionMethodHandlerFunc(func(
			_ context.Context,
			call ExtensionMethodCall,
		) (any, error) {
			calls <- call
			return nil, nil
		}),
	)

	_, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)

	select {
	case call := <-calls:
		require.Equal(t, "_helper.notification", call.Method)
		require.JSONEq(t, `{"value":"received"}`, string(call.Params))
	case <-time.After(2 * time.Second):
		t.Fatal("extension notification was not delivered")
	}
}
