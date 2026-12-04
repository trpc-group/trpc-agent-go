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
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestPermissionCancelledWithoutActiveTurn(t *testing.T) {
	t.Parallel()

	client := testProtocolClientWithTurns(newActiveTurnRegistry())
	response, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("missing"),
	)
	require.NoError(t, err)
	requirePermissionCancelled(t, response)
}

func TestPermissionRejectsTurnFromReplacedProcess(t *testing.T) {
	t.Parallel()

	oldProcess := &processConnection{generation: 1}
	newProcess := &processConnection{generation: 2}
	policyCalled := false
	turn := activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		context.Context,
		*tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		policyCalled = true
		return tool.AllowPermission(), nil
	}))
	turns := newActiveTurnRegistry()
	turns.set("session-1", turn)
	oldProcess.activeTurns = newActiveTurnRegistry()
	newProcess.activeTurns = turns
	client := &protocolClient{
		process: oldProcess,
	}

	response, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("session-1"),
	)
	require.NoError(t, err)
	requirePermissionCancelled(t, response)
	require.False(t, policyCalled)
}

func TestPermissionRejectsWithoutPolicy(t *testing.T) {
	t.Parallel()

	turns := newActiveTurnRegistry()
	turns.set("session-1", &activeTurn{
		ctx:        context.Background(),
		invocation: &agent.Invocation{},
	})
	client := testProtocolClientWithTurns(turns)

	response, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("session-1"),
	)
	require.NoError(t, err)
	requirePermissionSelected(t, response, "reject-once")
}

func TestPermissionProjectsACPRequestAndAllowsOnce(t *testing.T) {
	t.Parallel()

	var captured *tool.PermissionRequest
	turns := newActiveTurnRegistry()
	turns.set("session-1", activeTurnWithPolicy(
		tool.PermissionPolicyFunc(func(
			_ context.Context,
			request *tool.PermissionRequest,
		) (tool.PermissionDecision, error) {
			captured = request
			return tool.AllowPermission(), nil
		},
		)))
	client := testProtocolClientWithTurns(turns)

	response, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("session-1"),
	)
	require.NoError(t, err)
	requirePermissionSelected(t, response, "allow-once")
	require.NotNil(t, captured)
	require.Equal(t, "write_file", captured.ToolName)
	require.Equal(t, "call-1", captured.ToolCallID)
	require.JSONEq(t, `{"path":"file.txt"}`, string(captured.Arguments))
	require.Equal(t, tool.ToolMetadata{Destructive: true}, captured.Metadata)
	require.Equal(t, "write_file", captured.Declaration.Name)
	require.Equal(t, "Edit file", captured.Declaration.Description)
	require.Same(t, captured.Declaration, captured.Tool.Declaration())
	require.Equal(t, captured.Metadata, tool.MetadataOf(captured.Tool))
}

func TestPermissionPolicyDecisionsFailClosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		policy    tool.PermissionPolicy
		options   []acpsdk.PermissionOption
		optionID  string
		cancelled bool
	}{
		{
			name: "deny",
			policy: tool.PermissionPolicyFunc(func(
				context.Context,
				*tool.PermissionRequest,
			) (tool.PermissionDecision, error) {
				return tool.DenyPermission("denied"), nil
			}),
			optionID: "reject-once",
		},
		{
			name: "ask",
			policy: tool.PermissionPolicyFunc(func(
				context.Context,
				*tool.PermissionRequest,
			) (tool.PermissionDecision, error) {
				return tool.AskPermission("ask"), nil
			}),
			optionID: "reject-once",
		},
		{
			name: "policy error",
			policy: tool.PermissionPolicyFunc(func(
				context.Context,
				*tool.PermissionRequest,
			) (tool.PermissionDecision, error) {
				return tool.PermissionDecision{}, errors.New("policy failed")
			}),
			optionID: "reject-once",
		},
		{
			name: "invalid decision",
			policy: tool.PermissionPolicyFunc(func(
				context.Context,
				*tool.PermissionRequest,
			) (tool.PermissionDecision, error) {
				return tool.PermissionDecision{
					Action: tool.PermissionAction("invalid"),
				}, nil
			}),
			optionID: "reject-once",
		},
		{
			name: "policy canceled",
			policy: tool.PermissionPolicyFunc(func(
				context.Context,
				*tool.PermissionRequest,
			) (tool.PermissionDecision, error) {
				return tool.PermissionDecision{}, context.Canceled
			}),
			cancelled: true,
		},
		{
			name: "deny without reject option",
			policy: tool.PermissionPolicyFunc(func(
				context.Context,
				*tool.PermissionRequest,
			) (tool.PermissionDecision, error) {
				return tool.DenyPermission("denied"), nil
			}),
			options: []acpsdk.PermissionOption{
				permissionOption("allow-once", acpsdk.PermissionOptionKindAllowOnce),
			},
			cancelled: true,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			turns := newActiveTurnRegistry()
			turns.set("session-1", activeTurnWithPolicy(test.policy))
			client := testProtocolClientWithTurns(turns)
			request := permissionTestRequest("session-1")
			if test.options != nil {
				request.Options = test.options
			}
			response, err := client.RequestPermission(context.Background(), request)
			require.NoError(t, err)
			if test.cancelled {
				requirePermissionCancelled(t, response)
				return
			}
			requirePermissionSelected(t, response, test.optionID)
		})
	}
}

func TestPermissionRoutesBySession(t *testing.T) {
	t.Parallel()

	turns := newActiveTurnRegistry()
	turns.set("allow-session", activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		context.Context,
		*tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		return tool.AllowPermission(), nil
	})))
	turns.set("deny-session", activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		context.Context,
		*tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		return tool.DenyPermission("denied"), nil
	})))
	client := testProtocolClientWithTurns(turns)

	allowed, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("allow-session"),
	)
	require.NoError(t, err)
	requirePermissionSelected(t, allowed, "allow-once")

	denied, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("deny-session"),
	)
	require.NoError(t, err)
	requirePermissionSelected(t, denied, "reject-once")
}

func TestPermissionCancellationReturnsCancelled(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	requestCanceled := make(chan struct{})
	turns := newActiveTurnRegistry()
	turns.set("session-1", activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		ctx context.Context,
		_ *tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		close(started)
		<-ctx.Done()
		close(requestCanceled)
		return tool.AllowPermission(), nil
	})))
	client := testProtocolClientWithTurns(turns)
	ctx, cancel := context.WithCancel(context.Background())
	response := make(chan acpsdk.RequestPermissionResponse, 1)
	go func() {
		got, _ := client.RequestPermission(ctx, permissionTestRequest("session-1"))
		response <- got
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("permission policy did not start")
	}
	cancel()
	select {
	case <-requestCanceled:
	case <-time.After(time.Second):
		t.Fatal("permission policy did not observe cancellation")
	}
	select {
	case got := <-response:
		requirePermissionCancelled(t, got)
	case <-time.After(time.Second):
		t.Fatal("permission request did not finish after cancellation")
	}
}

func TestPermissionContextCanceledChecksRequestContext(t *testing.T) {
	t.Parallel()

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()
	require.True(t, permissionContextCanceled(requestCtx, context.Background(), nil))
	require.ErrorIs(
		t,
		permissionContextError(requestCtx, context.Background(), nil),
		context.Canceled,
	)
}

func TestPermissionCallbacksUseInvocationContext(t *testing.T) {
	t.Parallel()

	type identityKey struct{}
	const identity = "tenant-user"
	var policyIdentity, providerIdentity, observerIdentity any
	turnCtx := context.WithValue(context.Background(), identityKey{}, identity)
	turn := activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		ctx context.Context,
		_ *tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		policyIdentity = ctx.Value(identityKey{})
		return tool.AllowPermission(), nil
	}))
	turn.ctx = turnCtx
	turns := newActiveTurnRegistry()
	turns.set("session-1", turn)
	client := &protocolClient{
		process: &processConnection{activeTurns: turns},
		metaProvider: MetaProviderFunc(func(
			ctx context.Context,
			_ MetaRequest,
		) (map[string]any, error) {
			providerIdentity = ctx.Value(identityKey{})
			return map[string]any{"approved": true}, nil
		}),
		metaObserver: MetaObserverFunc(func(ctx context.Context, _ InboundMeta) {
			observerIdentity = ctx.Value(identityKey{})
		}),
	}
	request := permissionTestRequest("session-1")
	request.Meta = map[string]any{"request_id": "permission-context"}

	response, err := client.RequestPermission(context.Background(), request)
	require.NoError(t, err)
	requirePermissionSelected(t, response, "allow-once")
	require.Equal(t, map[string]any{"approved": true}, response.Meta)
	require.Equal(t, identity, policyIdentity)
	require.Equal(t, identity, providerIdentity)
	require.Equal(t, identity, observerIdentity)
}

func TestPermissionCancelledMetadataFailureReturnsCancelled(t *testing.T) {
	t.Parallel()

	turnCtx, cancel := context.WithCancel(context.Background())
	cancel()
	turn := activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		context.Context,
		*tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		return tool.AllowPermission(), nil
	}))
	turn.ctx = turnCtx
	turns := newActiveTurnRegistry()
	turns.set("session-1", turn)

	providerCalled := false
	client := &protocolClient{
		process: &processConnection{activeTurns: turns},
		metaProvider: MetaProviderFunc(func(
			context.Context,
			MetaRequest,
		) (map[string]any, error) {
			providerCalled = true
			return nil, errors.New("metadata failed")
		}),
	}

	response, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("session-1"),
	)
	require.NoError(t, err)
	require.True(t, providerCalled)
	requirePermissionCancelled(t, response)
	require.Nil(t, response.Meta)
}

func TestPermissionCancellationDuringMetadataReturnsCancelled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		meta     map[string]any
		metaErr  error
		wantMeta map[string]any
	}{
		{
			name:     "metadata succeeds",
			meta:     map[string]any{"trace_id": "cancel-during-meta"},
			wantMeta: map[string]any{"trace_id": "cancel-during-meta"},
		},
		{
			name:    "metadata fails",
			metaErr: errors.New("metadata failed"),
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			turnCtx, cancelTurn := context.WithCancel(context.Background())
			turn := activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
				context.Context,
				*tool.PermissionRequest,
			) (tool.PermissionDecision, error) {
				return tool.AllowPermission(), nil
			}))
			turn.ctx = turnCtx
			turns := newActiveTurnRegistry()
			turns.set("session-1", turn)

			metadataStarted := make(chan struct{})
			releaseMetadata := make(chan struct{})
			client := &protocolClient{
				process: &processConnection{activeTurns: turns},
				metaProvider: MetaProviderFunc(func(
					context.Context,
					MetaRequest,
				) (map[string]any, error) {
					close(metadataStarted)
					<-releaseMetadata
					return test.meta, test.metaErr
				}),
			}

			type permissionResult struct {
				response acpsdk.RequestPermissionResponse
				err      error
			}
			resultCh := make(chan permissionResult, 1)
			go func() {
				response, err := client.RequestPermission(
					context.Background(),
					permissionTestRequest("session-1"),
				)
				resultCh <- permissionResult{response: response, err: err}
			}()

			<-metadataStarted
			cancelTurn()
			close(releaseMetadata)

			got := <-resultCh
			require.NoError(t, got.err)
			requirePermissionCancelled(t, got.response)
			require.Equal(t, test.wantMeta, got.response.Meta)
		})
	}
}

func TestPermissionActiveMetadataFailureReturnsError(t *testing.T) {
	t.Parallel()

	turns := newActiveTurnRegistry()
	turns.set("session-1", activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		context.Context,
		*tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		return tool.AllowPermission(), nil
	})))
	client := &protocolClient{
		process: &processConnection{activeTurns: turns},
		metaProvider: MetaProviderFunc(func(
			context.Context,
			MetaRequest,
		) (map[string]any, error) {
			return nil, errors.New("metadata failed")
		}),
	}

	_, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("session-1"),
	)
	require.ErrorContains(t, err, "metadata failed")
}

func TestPermissionInvalidRawInputFailsClosed(t *testing.T) {
	t.Parallel()

	policyCalled := false
	turns := newActiveTurnRegistry()
	turns.set("session-1", activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		context.Context,
		*tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		policyCalled = true
		return tool.AllowPermission(), nil
	})))
	client := testProtocolClientWithTurns(turns)
	request := permissionTestRequest("session-1")
	request.ToolCall.RawInput = make(chan int)

	response, err := client.RequestPermission(context.Background(), request)
	require.NoError(t, err)
	require.False(t, policyCalled)
	requirePermissionSelected(t, response, "reject-once")
}

func TestPermissionToolNameFallsBackToTitle(t *testing.T) {
	t.Parallel()

	request := permissionTestRequest("session-1")
	request.ToolCall.Meta = nil
	projected, err := permissionRequestFromACP(request.ToolCall)
	require.NoError(t, err)
	require.Equal(t, "Edit file", projected.ToolName)
}

func TestPermissionToolNamePrefersProgrammaticName(t *testing.T) {
	t.Parallel()

	request := permissionTestRequest("session-1")
	request.ToolCall.Name = acpsdk.Ptr(" read_file ")
	projected, err := permissionRequestFromACP(request.ToolCall)
	require.NoError(t, err)
	require.Equal(t, "read_file", projected.ToolName)
	require.Equal(t, "read_file", projected.Declaration.Name)
	require.Equal(t, "Edit file", projected.Declaration.Description)
}

func TestPermissionToolNameFallsBackFromBlankProgrammaticName(t *testing.T) {
	t.Parallel()

	request := permissionTestRequest("session-1")
	request.ToolCall.Name = acpsdk.Ptr("   ")
	projected, err := permissionRequestFromACP(request.ToolCall)
	require.NoError(t, err)
	require.Equal(t, "write_file", projected.ToolName)
	require.Equal(t, "write_file", projected.Declaration.Name)
}

func TestPermissionResolvesToolCallStateFromActiveTurn(t *testing.T) {
	t.Parallel()

	var policyRequest *tool.PermissionRequest
	turn := activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		_ context.Context,
		request *tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		policyRequest = request
		return tool.AllowPermission(), nil
	}))
	turn.updates = make(chan acpsdk.SessionNotification, 1)
	turns := newActiveTurnRegistry()
	turns.set("session-1", turn)
	client := testProtocolClientWithTurns(turns)

	err := client.SessionUpdate(context.Background(), acpsdk.SessionNotification{
		SessionId: "session-1",
		Update: acpsdk.SessionUpdate{
			ToolCall: &acpsdk.SessionUpdateToolCall{
				ToolCallId: "call-1",
				Name:       acpsdk.Ptr("read_file"),
				Title:      "Read file",
				Kind:       acpsdk.ToolKindRead,
				RawInput:   map[string]any{"path": "README.md"},
			},
		},
	})
	require.NoError(t, err)

	request := permissionTestRequest("session-1")
	request.ToolCall = acpsdk.ToolCallUpdate{ToolCallId: "call-1"}
	response, err := client.RequestPermission(context.Background(), request)
	require.NoError(t, err)
	requirePermissionSelected(t, response, "allow-once")
	require.NotNil(t, policyRequest)
	require.Equal(t, "read_file", policyRequest.ToolName)
	require.JSONEq(t, `{"path":"README.md"}`, string(policyRequest.Arguments))
	require.True(t, policyRequest.Metadata.ReadOnly)
	require.True(t, policyRequest.Metadata.SearchOrRead)
	require.Equal(t, "Read file", policyRequest.Declaration.Description)
}

func TestPermissionExplicitToolCallFieldsOverrideActiveTurn(t *testing.T) {
	t.Parallel()

	var policyRequest *tool.PermissionRequest
	turn := activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		_ context.Context,
		request *tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		policyRequest = request
		return tool.AllowPermission(), nil
	}))
	turn.updates = make(chan acpsdk.SessionNotification, 1)
	turns := newActiveTurnRegistry()
	turns.set("session-1", turn)
	client := testProtocolClientWithTurns(turns)

	err := client.SessionUpdate(context.Background(), acpsdk.SessionNotification{
		SessionId: "session-1",
		Update: acpsdk.SessionUpdate{
			ToolCall: &acpsdk.SessionUpdateToolCall{
				ToolCallId: "call-1",
				Name:       acpsdk.Ptr("read_file"),
				Title:      "Read file",
				Kind:       acpsdk.ToolKindRead,
				RawInput:   map[string]any{"path": "README.md"},
			},
		},
	})
	require.NoError(t, err)

	response, err := client.RequestPermission(
		context.Background(),
		permissionTestRequest("session-1"),
	)
	require.NoError(t, err)
	requirePermissionSelected(t, response, "allow-once")
	require.NotNil(t, policyRequest)
	require.Equal(t, "write_file", policyRequest.ToolName)
	require.JSONEq(t, `{"path":"file.txt"}`, string(policyRequest.Arguments))
	require.True(t, policyRequest.Metadata.Destructive)
}

func activeTurnWithPolicy(policy tool.PermissionPolicy) *activeTurn {
	return &activeTurn{
		ctx: context.Background(),
		invocation: &agent.Invocation{
			RunOptions: agent.RunOptions{
				ToolPermissionPolicy: policy,
			},
		},
	}
}

func testProtocolClientWithTurns(turns *activeTurnRegistry) *protocolClient {
	return &protocolClient{
		process: &processConnection{activeTurns: turns},
	}
}

func permissionTestRequest(sessionID acpsdk.SessionId) acpsdk.RequestPermissionRequest {
	title := "Edit file"
	kind := acpsdk.ToolKindEdit
	return acpsdk.RequestPermissionRequest{
		SessionId: sessionID,
		Options: []acpsdk.PermissionOption{
			permissionOption("allow-always", acpsdk.PermissionOptionKindAllowAlways),
			permissionOption("allow-once", acpsdk.PermissionOptionKindAllowOnce),
			permissionOption("reject-always", acpsdk.PermissionOptionKindRejectAlways),
			permissionOption("reject-once", acpsdk.PermissionOptionKindRejectOnce),
		},
		ToolCall: acpsdk.ToolCallUpdate{
			Meta: map[string]any{
				permissionMetaToolName: "write_file",
			},
			ToolCallId: "call-1",
			Title:      &title,
			Kind:       &kind,
			RawInput: map[string]any{
				"path": "file.txt",
			},
		},
	}
}

func permissionOption(
	id string,
	kind acpsdk.PermissionOptionKind,
) acpsdk.PermissionOption {
	return acpsdk.PermissionOption{
		OptionId: acpsdk.PermissionOptionId(id),
		Kind:     kind,
		Name:     string(kind),
	}
}

func requirePermissionSelected(
	t *testing.T,
	response acpsdk.RequestPermissionResponse,
	optionID string,
) {
	t.Helper()
	require.NotNil(t, response.Outcome.Selected)
	require.Equal(t, acpsdk.PermissionOptionId(optionID), response.Outcome.Selected.OptionId)
	require.Nil(t, response.Outcome.Cancelled)
}

func requirePermissionCancelled(
	t *testing.T,
	response acpsdk.RequestPermissionResponse,
) {
	t.Helper()
	require.NotNil(t, response.Outcome.Cancelled)
	require.Nil(t, response.Outcome.Selected)
}

func TestPermissionContextWaitBoundsPolicy(t *testing.T) {
	t.Parallel()

	policyStarted := make(chan struct{})
	policyDeadline := make(chan struct{})
	turns := newActiveTurnRegistry()
	turn := activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		ctx context.Context,
		_ *tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		close(policyStarted)
		<-ctx.Done()
		close(policyDeadline)
		return tool.AllowPermission(), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn.ctx = ctx
	turns.set("session-1", turn)
	client := testProtocolClientWithTurns(turns)

	type permissionResult struct {
		response acpsdk.RequestPermissionResponse
		err      error
	}
	resultCh := make(chan permissionResult, 1)
	go func() {
		response, err := client.RequestPermission(
			context.Background(),
			permissionTestRequest("session-1"),
		)
		resultCh <- permissionResult{response: response, err: err}
	}()
	select {
	case <-policyStarted:
	case <-time.After(time.Second):
		t.Fatal("permission policy did not start")
	}
	cancel()
	select {
	case <-policyDeadline:
	case <-time.After(time.Second):
		t.Fatal("permission policy did not observe its context deadline")
	}
	select {
	case result := <-resultCh:
		require.NoError(t, result.err)
		requirePermissionCancelled(t, result.response)
	case <-time.After(time.Second):
		t.Fatal("permission request did not finish after policy deadline")
	}
}

func TestPermissionRequestCancellationAfterMetadataReturnsCancelled(t *testing.T) {
	t.Parallel()

	providerStarted := make(chan struct{})
	turns := newActiveTurnRegistry()
	turns.set("session-1", activeTurnWithPolicy(tool.PermissionPolicyFunc(func(
		context.Context,
		*tool.PermissionRequest,
	) (tool.PermissionDecision, error) {
		return tool.AllowPermission(), nil
	})))
	client := &protocolClient{
		process: &processConnection{activeTurns: turns},
		metaProvider: MetaProviderFunc(func(
			ctx context.Context,
			_ MetaRequest,
		) (map[string]any, error) {
			close(providerStarted)
			<-ctx.Done()
			return nil, nil
		}),
	}
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	type permissionResult struct {
		response acpsdk.RequestPermissionResponse
		err      error
	}
	resultCh := make(chan permissionResult, 1)
	go func() {
		response, err := client.RequestPermission(
			requestCtx,
			permissionTestRequest("session-1"),
		)
		resultCh <- permissionResult{response: response, err: err}
	}()
	select {
	case <-providerStarted:
	case <-time.After(time.Second):
		t.Fatal("permission metadata provider did not start")
	}
	cancelRequest()
	select {
	case result := <-resultCh:
		require.NoError(t, result.err)
		requirePermissionCancelled(t, result.response)
	case <-time.After(time.Second):
		t.Fatal("permission request did not finish after request cancellation")
	}
}
