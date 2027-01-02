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
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

func TestSessionRecovery_StdioServerProcess(t *testing.T) {
	if os.Getenv("MCP_RECOVERY_TEST_SERVER") != "1" {
		return
	}
	server := tmcp.NewStdioServer("recovery-test", "1")
	server.RegisterTool(tmcp.NewTool("echo"), func(context.Context, *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
		return tmcp.NewTextResult("ok"), nil
	})
	if err := server.Start(); err != nil {
		os.Exit(1)
	}
	// Keep the testing runner's output out of the STDIO protocol stream.
	os.Exit(0)
}

func TestSessionRecovery_ConcurrentRecoveryReusesNonStreamableClient(t *testing.T) {
	for _, transport := range []string{"stdio", "sse"} {
		t.Run(transport, func(t *testing.T) {
			config := ConnectionConfig{Transport: transport, Timeout: 5 * time.Second}
			var connections atomic.Int32
			if transport == "stdio" {
				executable, err := os.Executable()
				require.NoError(t, err)
				config.Command = executable
				config.Args = []string{"-test.run=^TestSessionRecovery_StdioServerProcess$"}
				config.Env = map[string]string{"MCP_RECOVERY_TEST_SERVER": "1"}
			} else {
				server := tmcp.NewSSEServer("recovery-test", "1")
				server.RegisterTool(tmcp.NewTool("echo"), func(context.Context, *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
					return tmcp.NewTextResult("ok"), nil
				})
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet && r.URL.Path == "/sse" {
						connections.Add(1)
					}
					server.ServeHTTP(w, r)
				}))
				t.Cleanup(remote.Close)
				t.Cleanup(func() { require.NoError(t, server.Shutdown(context.Background())) })
				config.ServerURL = remote.URL + "/sse"
			}

			manager := newMCPSessionManager(config, nil,
				&SessionReconnectConfig{EnableAutoReconnect: true, MaxReconnectAttempts: 1})
			// This test intentionally closes the client before manager cleanup;
			// stdio transports may report already-closed pipes on the second close.
			t.Cleanup(func() { _ = manager.close() })
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, manager.connect(ctx))
			failedGeneration := manager.clientGeneration
			// Closing a stdio client can report pipe cleanup errors after it has
			// already transitioned to disconnected. This test needs that state to
			// exercise recovery, so assert the state rather than the close result.
			_ = manager.client.Close()
			require.Equal(t, tmcp.StateDisconnected, manager.client.GetState())

			// Keep both initial failures under the read lock until each caller has
			// observed the disconnected generation, before either can replace it.
			arrived := make(chan struct{}, 2)
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			results := make(chan error, 2)
			for i := 0; i < 2; i++ {
				go func() {
					first := true
					err := manager.executeWithSessionReconnect(ctx, func() (uint64, error) {
						manager.mu.RLock()
						defer manager.mu.RUnlock()
						generation := manager.clientGeneration
						if first {
							first = false
							arrived <- struct{}{}
							select {
							case <-release:
							case <-ctx.Done():
								return generation, ctx.Err()
							}
							return generation, &sessionRecoveryError{errors.New("transport is closed")}
						}
						req := &tmcp.CallToolRequest{}
						req.Params.Name = "echo"
						_, err := manager.client.CallTool(ctx, req)
						return generation, err
					})
					results <- err
				}()
			}
			waitForValidationSignal(t, arrived, "first caller did not observe the disconnected generation")
			waitForValidationSignal(t, arrived, "second caller did not observe the disconnected generation")
			unblock()
			for i := 0; i < 2; i++ {
				select {
				case err := <-results:
					require.NoError(t, err)
				case <-ctx.Done():
					t.Fatal("concurrent recovery did not complete")
				}
			}
			require.Equal(t, failedGeneration+1, manager.clientGeneration)
			if transport == "sse" {
				require.Equal(t, int32(2), connections.Load())
			}
			result, err := manager.callTool(ctx, "echo", nil)
			require.NoError(t, err)
			require.NotNil(t, result)
		})
	}
}

type disconnectedRecoveryConnector struct{ *stubConnector }

func (*disconnectedRecoveryConnector) GetState() tmcp.State { return tmcp.StateDisconnected }

func TestSessionRecovery_DisconnectedReplacementIsNotReused(t *testing.T) {
	fixture := &recoveryServer{}
	remote := fixture.start(t)
	manager := newMCPSessionManager(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		[]tmcp.ClientOption{tmcp.WithClientGetSSEEnabled(false)},
		&SessionReconnectConfig{EnableAutoReconnect: true, MaxReconnectAttempts: 1})
	t.Cleanup(func() { require.NoError(t, manager.close()) })
	manager.client = &disconnectedRecoveryConnector{&stubConnector{}}
	manager.clientGeneration = 2
	manager.connected, manager.initialized = true, true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	reused, err := manager.recreateSession(ctx, 1)
	require.NoError(t, err)
	require.False(t, reused)
	require.Equal(t, uint64(3), manager.clientGeneration)
	require.Equal(t, tmcp.StateInitialized, manager.client.GetState())
	require.Equal(t, int32(1), fixture.initializes.Load())
}
