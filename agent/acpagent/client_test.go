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
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestProtocolClientRejectsUnsupportedCapabilities(t *testing.T) {
	t.Parallel()

	client := protocolClient{}
	_, err := client.ReadTextFile(context.Background(), acpsdk.ReadTextFileRequest{})
	requireACPMethodNotFound(t, err, acpsdk.ClientMethodFsReadTextFile)

	_, err = client.WriteTextFile(context.Background(), acpsdk.WriteTextFileRequest{})
	requireACPMethodNotFound(t, err, acpsdk.ClientMethodFsWriteTextFile)

	_, err = client.CreateTerminal(context.Background(), acpsdk.CreateTerminalRequest{})
	requireACPMethodNotFound(t, err, acpsdk.ClientMethodTerminalCreate)

	_, err = client.KillTerminal(context.Background(), acpsdk.KillTerminalRequest{})
	requireACPMethodNotFound(t, err, acpsdk.ClientMethodTerminalKill)

	_, err = client.TerminalOutput(context.Background(), acpsdk.TerminalOutputRequest{})
	requireACPMethodNotFound(t, err, acpsdk.ClientMethodTerminalOutput)

	_, err = client.ReleaseTerminal(context.Background(), acpsdk.ReleaseTerminalRequest{})
	requireACPMethodNotFound(t, err, acpsdk.ClientMethodTerminalRelease)

	_, err = client.WaitForTerminalExit(context.Background(), acpsdk.WaitForTerminalExitRequest{})
	requireACPMethodNotFound(t, err, acpsdk.ClientMethodTerminalWaitForExit)
}

func TestProtocolClientSessionUpdateDropsCanceledTurn(t *testing.T) {
	t.Parallel()

	turnCtx, cancel := context.WithCancel(context.Background())
	cancel()
	turn := newActiveTurn(turnCtx, nil, func() {})
	turns := newActiveTurnRegistry()
	turns.set("session-1", turn)
	client := &protocolClient{
		process: &processConnection{activeTurns: turns},
	}

	err := client.SessionUpdate(context.Background(), acpsdk.SessionNotification{
		SessionId: "session-1",
		Update:    acpsdk.UpdateAgentMessageText("late update"),
	})
	require.NoError(t, err)
	require.Empty(t, turn.updates)
}

func TestProtocolClientDefaults(t *testing.T) {
	t.Parallel()

	client := protocolClient{}
	response, err := client.RequestPermission(context.Background(), acpsdk.RequestPermissionRequest{})
	require.NoError(t, err)
	require.NotNil(t, response.Outcome.Cancelled)
	require.Equal(t, "cancelled", response.Outcome.Cancelled.Outcome)

	require.NoError(t, client.SessionUpdate(context.Background(), acpsdk.SessionNotification{}))
}

func TestSessionUpdateKeepsBindingResolvedBeforeMetaObserver(t *testing.T) {
	t.Parallel()

	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	}
	oldProcess := &processConnection{generation: 1}
	newProcess := &processConnection{generation: 2}
	oldBinding := &acpSession{
		key:       key,
		id:        "acp-session",
		process:   oldProcess,
		createdAt: time.Now(),
		config: newSessionConfiguration(
			helperSessionConfigOptions("old-model", false),
		),
	}
	newBinding := &acpSession{
		key:       key,
		id:        oldBinding.id,
		process:   newProcess,
		createdAt: oldBinding.createdAt.Add(time.Second),
		config: newSessionConfiguration(
			helperSessionConfigOptions("new-model", false),
		),
	}
	store := newACPSessionStore()
	store.put(oldBinding)

	observerEntered := make(chan struct{})
	observerRelease := make(chan struct{})
	client := &protocolClient{
		process:  oldProcess,
		sessions: store,
		metaObserver: MetaObserverFunc(func(context.Context, InboundMeta) {
			close(observerEntered)
			<-observerRelease
		}),
	}
	done := make(chan error, 1)
	go func() {
		done <- client.SessionUpdate(context.Background(), acpsdk.SessionNotification{
			SessionId: oldBinding.id,
			Meta:      map[string]any{"trace_id": "trace-1"},
			Update: acpsdk.SessionUpdate{
				ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
					ConfigOptions: helperSessionConfigOptions("stale-model", false),
				},
			},
		})
	}()

	<-observerEntered
	store.remove(oldBinding.key, oldBinding)
	store.put(newBinding)
	close(observerRelease)
	require.NoError(t, <-done)

	options := newBinding.sessionConfigSnapshot().selectOptions()
	require.Equal(t, "new-model", options[0].CurrentValue)
}

func TestSessionUpdateRejectsBindingAndTurnFromReplacedProcess(t *testing.T) {
	t.Parallel()

	oldProcess := &processConnection{generation: 1}
	newProcess := &processConnection{generation: 2}
	newBinding := &acpSession{
		key: session.Key{
			AppName:   "app",
			UserID:    "user",
			SessionID: "session",
		},
		id:      "acp-session",
		process: newProcess,
		config: newSessionConfiguration(
			helperSessionConfigOptions("new-model", false),
		),
	}
	store := newACPSessionStore()
	store.put(newBinding)
	turns := newActiveTurnRegistry()
	newTurn := newActiveTurn(
		context.Background(),
		&agent.Invocation{InvocationID: "new-invocation"},
		nil,
	)
	turns.set(newBinding.id, newTurn)
	newProcess.activeTurns = turns
	oldProcess.activeTurns = newActiveTurnRegistry()
	client := &protocolClient{
		process:  oldProcess,
		sessions: store,
	}

	err := client.SessionUpdate(context.Background(), acpsdk.SessionNotification{
		SessionId: newBinding.id,
		Update: acpsdk.SessionUpdate{
			ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
				ConfigOptions: helperSessionConfigOptions("stale-model", false),
			},
		},
	})
	require.NoError(t, err)

	options := newBinding.sessionConfigSnapshot().selectOptions()
	require.Equal(t, "new-model", options[0].CurrentValue)
	require.Empty(t, newTurn.updates)
}

func requireACPMethodNotFound(t *testing.T, err error, method string) {
	t.Helper()
	require.Error(t, err)
	requestErr, ok := err.(*acpsdk.RequestError)
	require.True(t, ok)
	require.Equal(t, -32601, requestErr.Code)
	require.Equal(t, map[string]any{"method": method}, requestErr.Data)
}
