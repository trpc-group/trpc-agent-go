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
	"errors"
	"io"
	"sync"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestMetaProviderInitializeTargets(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var requests []MetaRequest
	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		true,
		WithMetaProviderFunc(func(
			_ context.Context,
			request MetaRequest,
		) (map[string]any, error) {
			mu.Lock()
			requests = append(requests, request)
			mu.Unlock()
			return map[string]any{"target": string(request.Target)}, nil
		}),
	)
	process, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	require.NotNil(t, process)

	mu.Lock()
	got := append([]MetaRequest(nil), requests...)
	mu.Unlock()
	require.Len(t, got, 3)
	require.Equal(t, []MetaTarget{
		MetaTargetRequest,
		MetaTargetClientCapabilities,
		MetaTargetAuthCapabilities,
	}, []MetaTarget{got[0].Target, got[1].Target, got[2].Target})
	for _, request := range got {
		require.Equal(t, MetaOperationInitialize, request.Operation)
		require.Nil(t, request.SessionKey)
		require.Empty(t, request.InvocationID)
		require.Empty(t, request.ACPSessionID)
	}

	_, err = acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	mu.Lock()
	require.Len(t, requests, 3, "reused connections must not initialize again")
	mu.Unlock()
}

func TestMetaProviderAndObserverRoundTrip(t *testing.T) {
	t.Parallel()

	var (
		providerMu sync.Mutex
		requests   []MetaRequest
		observerMu sync.Mutex
		observed   []InboundMeta
	)
	provider := MetaProviderFunc(func(
		_ context.Context,
		request MetaRequest,
	) (map[string]any, error) {
		providerMu.Lock()
		requests = append(requests, request)
		providerMu.Unlock()
		if request.Operation == MetaOperationAuthenticate {
			return map[string]any{
				"operation": "authenticate",
				"target":    "request",
				"tenant":    "provider",
				"trace_id":  "trace-1",
			}, nil
		}
		return map[string]any{
			"operation": string(request.Operation),
			"target":    string(request.Target),
		}, nil
	})
	observer := MetaObserverFunc(func(_ context.Context, meta InboundMeta) {
		observerMu.Lock()
		observed = append(observed, meta)
		observerMu.Unlock()
	})
	acpAgent := newHelperAgentWithConfig(
		t,
		"prompt_stream",
		io.Discard,
		true,
		func(config *processConfig) {
			config.Env = append(config.Env, "ACP_HELPER_ECHO_META=1")
		},
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithMetaProviderFunc(provider),
		WithMetaObserverFunc(observer),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "meta-round-trip",
	}
	invocation := newSessionInvocation(t, service, key)
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	for range events {
	}
	require.NoError(t, acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"model",
		"model-2",
	))
	require.NoError(t, acpAgent.CloseSession(context.Background(), key))

	providerMu.Lock()
	gotRequests := append([]MetaRequest(nil), requests...)
	providerMu.Unlock()
	require.Equal(t, []MetaOperation{
		MetaOperationInitialize,
		MetaOperationInitialize,
		MetaOperationInitialize,
		MetaOperationSessionNew,
		MetaOperationAuthenticate,
		MetaOperationSessionNew,
		MetaOperationSessionPrompt,
		MetaOperationSessionConfigOption,
		MetaOperationSessionClose,
	}, operationSequence(gotRequests))
	for _, request := range gotRequests {
		switch request.Operation {
		case MetaOperationInitialize, MetaOperationAuthenticate:
			require.Nil(t, request.SessionKey)
			require.Empty(t, request.InvocationID)
			require.Empty(t, request.ACPSessionID)
		case MetaOperationSessionNew:
			require.NotNil(t, request.SessionKey)
			require.Equal(t, key, *request.SessionKey)
			require.Equal(t, invocation.InvocationID, request.InvocationID)
			require.Empty(t, request.ACPSessionID)
		case MetaOperationSessionPrompt:
			require.NotNil(t, request.SessionKey)
			require.Equal(t, key, *request.SessionKey)
			require.Equal(t, invocation.InvocationID, request.InvocationID)
			require.Equal(t, "helper-session-1", request.ACPSessionID)
		case MetaOperationSessionConfigOption, MetaOperationSessionClose:
			require.NotNil(t, request.SessionKey)
			require.Equal(t, key, *request.SessionKey)
			require.Empty(t, request.InvocationID)
			require.Equal(t, "helper-session-1", request.ACPSessionID)
		}
	}

	observerMu.Lock()
	gotObserved := append([]InboundMeta(nil), observed...)
	observerMu.Unlock()
	initializeMeta := requireInboundMeta(t, gotObserved, MetaOperationInitialize, MetaSourceResponse)
	require.Nil(t, initializeMeta.SessionKey)
	require.Empty(t, initializeMeta.InvocationID)
	require.Empty(t, initializeMeta.ACPSessionID)
	authenticateMeta := requireInboundMeta(
		t,
		gotObserved,
		MetaOperationAuthenticate,
		MetaSourceResponse,
	)
	require.Nil(t, authenticateMeta.SessionKey)
	require.Empty(t, authenticateMeta.InvocationID)
	require.Empty(t, authenticateMeta.ACPSessionID)
	require.Equal(t, "acme", authenticateMeta.Meta["tenant"])
	require.Equal(t, "trace-1", authenticateMeta.Meta["trace_id"])
	requireInboundMeta(t, gotObserved, MetaOperationSessionNew, MetaSourceResponse)
	requireInboundMeta(t, gotObserved, MetaOperationSessionPrompt, MetaSourceResponse)
	requireInboundMeta(t, gotObserved, MetaOperationSessionConfigOption, MetaSourceResponse)
	requireInboundMeta(t, gotObserved, MetaOperationSessionClose, MetaSourceResponse)
}

func TestMetaProviderErrorAbortsAuthenticate(t *testing.T) {
	t.Parallel()

	providerErr := errors.New("authenticate metadata unavailable")
	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_stream",
		io.Discard,
		true,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithMetaProviderFunc(func(
			_ context.Context,
			request MetaRequest,
		) (map[string]any, error) {
			if request.Operation == MetaOperationAuthenticate {
				return nil, providerErr
			}
			return map[string]any{"operation": string(request.Operation)}, nil
		}),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "authenticate-meta-error",
	})
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(context.Background(), invocation)
	require.Nil(t, events)
	require.ErrorIs(t, err, providerErr)
}

func TestMetaProviderErrorAbortsInitialize(t *testing.T) {
	t.Parallel()

	providerErr := errors.New("metadata unavailable")
	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		true,
		WithMetaProviderFunc(func(
			_ context.Context,
			request MetaRequest,
		) (map[string]any, error) {
			if request.Target == MetaTargetClientCapabilities {
				return nil, providerErr
			}
			return map[string]any{"target": string(request.Target)}, nil
		}),
	)

	process, err := acpAgent.connections.connect(context.Background())
	require.Nil(t, process)
	require.ErrorIs(t, err, providerErr)
	require.Equal(t, testConnectionSnapshot{state: lifecycleStopped},
		snapshotConnectionManager(acpAgent.connections))
}

func TestMetaProviderAndObserverRestoreSession(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mode      string
		operation MetaOperation
	}{
		{name: "resume", mode: "resume_success", operation: MetaOperationSessionResume},
		{name: "load", mode: "load_success", operation: MetaOperationSessionLoad},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var (
				providerMu sync.Mutex
				requests   []MetaRequest
				observerMu sync.Mutex
				observed   []InboundMeta
			)
			acpAgent := newHelperAgentWithConfig(
				t,
				test.mode,
				io.Discard,
				false,
				func(config *processConfig) {
					config.Env = append(config.Env, "ACP_HELPER_ECHO_META=1")
				},
				WithMetaProviderFunc(func(
					_ context.Context,
					request MetaRequest,
				) (map[string]any, error) {
					providerMu.Lock()
					requests = append(requests, request)
					providerMu.Unlock()
					return map[string]any{"operation": string(request.Operation)}, nil
				}),
				WithMetaObserverFunc(func(_ context.Context, meta InboundMeta) {
					observerMu.Lock()
					observed = append(observed, meta)
					observerMu.Unlock()
				}),
			)
			service := inmemory.NewSessionService()
			key := session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: test.name,
			}
			invocation := newSessionInvocation(t, service, key)
			sessionID := acpsdk.SessionId("persisted-" + test.name)
			setPersistedSessionState(t, acpAgent, invocation.Session, sessionID)

			binding, err := acpAgent.acquireSession(context.Background(), invocation)
			require.NoError(t, err)
			require.Equal(t, sessionID, binding.id)

			providerMu.Lock()
			gotRequests := append([]MetaRequest(nil), requests...)
			providerMu.Unlock()
			require.Len(t, gotRequests, 4)
			require.Equal(t, test.operation, gotRequests[3].Operation)
			require.Equal(t, MetaTargetRequest, gotRequests[3].Target)
			require.Equal(t, string(sessionID), gotRequests[3].ACPSessionID)

			observerMu.Lock()
			gotObserved := append([]InboundMeta(nil), observed...)
			observerMu.Unlock()
			requireInboundMeta(t, gotObserved, test.operation, MetaSourceResponse)
		})
	}
}

func TestPermissionMetaProviderAndObserver(t *testing.T) {
	t.Parallel()

	var (
		providerRequests []MetaRequest
		observed         []InboundMeta
	)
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
			_ context.Context,
			request MetaRequest,
		) (map[string]any, error) {
			providerRequests = append(providerRequests, request)
			return map[string]any{"approved": true}, nil
		}),
		metaObserver: MetaObserverFunc(func(_ context.Context, meta InboundMeta) {
			observed = append(observed, meta)
		}),
	}
	request := permissionTestRequest("session-1")
	request.Meta = map[string]any{"request_id": "permission-1"}

	response, err := client.RequestPermission(context.Background(), request)
	require.NoError(t, err)
	requirePermissionSelected(t, response, "allow-once")
	require.Equal(t, map[string]any{"approved": true}, response.Meta)
	require.Len(t, providerRequests, 1)
	require.Equal(t, MetaOperationPermission, providerRequests[0].Operation)
	require.Equal(t, MetaTargetResponse, providerRequests[0].Target)
	require.Len(t, observed, 1)
	require.Equal(t, MetaOperationPermission, observed[0].Operation)
	require.Equal(t, MetaSourcePermission, observed[0].Source)
	require.Equal(t, "permission-1", observed[0].Meta["request_id"])
}

func TestMetaObserverReceivesSessionUpdateMeta(t *testing.T) {
	t.Parallel()

	var observed InboundMeta
	type traceKey struct{}
	var observedTrace any
	turns := newActiveTurnRegistry()
	turn := newActiveTurn(
		context.WithValue(context.Background(), traceKey{}, "run-trace"),
		&agent.Invocation{InvocationID: "invocation-1"},
		nil,
	)
	turns.set("session-1", turn)
	client := &protocolClient{
		process: &processConnection{activeTurns: turns},
		metaObserver: MetaObserverFunc(func(ctx context.Context, meta InboundMeta) {
			observed = meta
			observedTrace = ctx.Value(traceKey{})
		}),
	}

	err := client.SessionUpdate(context.Background(), acpsdk.SessionNotification{
		SessionId: "session-1",
		Meta:      map[string]any{"trace_id": "trace-1"},
		Update:    acpsdk.UpdateAgentMessageText("hello"),
	})
	require.NoError(t, err)
	require.Equal(t, MetaOperationSessionUpdate, observed.Operation)
	require.Equal(t, MetaSourceNotification, observed.Source)
	require.Equal(t, "invocation-1", observed.InvocationID)
	require.Equal(t, "session-1", observed.ACPSessionID)
	require.Equal(t, "trace-1", observed.Meta["trace_id"])
	require.Equal(t, "run-trace", observedTrace)
}

func TestAdvertisedAuthMethodsPreserveMeta(t *testing.T) {
	t.Parallel()

	methods := advertisedAuthMethods([]acpsdk.AuthMethod{
		{
			Agent: &acpsdk.AuthMethodAgent{
				Id:   "gateway",
				Name: "Gateway",
				Meta: map[string]any{
					"gateway": map[string]any{"protocol": "openai"},
				},
			},
		},
	})
	require.Len(t, methods, 1)
	require.Equal(t, AuthMethodTypeAgent, methods[0].Type)
	require.Equal(t, "gateway", methods[0].ID)
	require.Equal(t, "openai",
		methods[0].Meta["gateway"].(map[string]any)["protocol"])
}

func TestCloneMetaIsIndependent(t *testing.T) {
	t.Parallel()

	original := map[string]any{
		"nested": map[string]any{
			"values": []any{"one", map[string]any{"two": true}},
		},
	}
	cloned := cloneMeta(original)
	cloned["nested"].(map[string]any)["values"].([]any)[1].(map[string]any)["two"] = false

	require.Equal(t, true,
		original["nested"].(map[string]any)["values"].([]any)[1].(map[string]any)["two"])
}

func TestCloneMetaPreservesNilAndEmptyContainers(t *testing.T) {
	t.Parallel()

	original := map[string]any{
		"nil_map":     map[string]any(nil),
		"empty_map":   map[string]any{},
		"nil_slice":   []any(nil),
		"empty_slice": []any{},
		"nested": map[string]any{
			"nil_map":   map[string]any(nil),
			"empty_map": map[string]any{},
			"nil_slice": []any(nil),
		},
	}

	cloned := cloneMeta(original)
	require.NotNil(t, cloned)
	require.Nil(t, cloned["nil_map"])
	require.NotNil(t, cloned["empty_map"])
	require.Empty(t, cloned["empty_map"])
	require.Nil(t, cloned["nil_slice"])
	require.NotNil(t, cloned["empty_slice"])
	require.Empty(t, cloned["empty_slice"])

	raw, err := json.Marshal(cloned)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"nil_map": null,
		"empty_map": {},
		"nil_slice": null,
		"empty_slice": [],
		"nested": {
			"nil_map": null,
			"empty_map": {},
			"nil_slice": null
		}
	}`, string(raw))

	require.Nil(t, cloneMeta(nil))
	empty := cloneMeta(map[string]any{})
	require.NotNil(t, empty)
	require.Empty(t, empty)
}

func TestMergeMetaPreservesEmptyMap(t *testing.T) {
	t.Parallel()

	empty := map[string]any{}
	fromOverride := mergeMeta(nil, empty)
	require.NotNil(t, fromOverride)
	require.Empty(t, fromOverride)

	fromBase := mergeMeta(empty, nil)
	require.NotNil(t, fromBase)
	require.Empty(t, fromBase)

	require.Nil(t, mergeMeta(nil, nil))
}

func TestMergeMetaSelectionOverridesTopLevelKeys(t *testing.T) {
	t.Parallel()

	provider := map[string]any{
		"tenant": "provider",
		"gateway": map[string]any{
			"baseUrl":      "https://provider.example",
			"providerOnly": "must-not-survive",
		},
		"trace_id": "trace-1",
	}
	selection := map[string]any{
		"tenant": "selector",
		"gateway": map[string]any{
			"baseUrl": "https://selector.example",
		},
	}
	merged := mergeMeta(provider, selection)
	require.Equal(t, "selector", merged["tenant"])
	require.Equal(t, "trace-1", merged["trace_id"])
	require.Equal(t, selection["gateway"], merged["gateway"])
	require.NotContains(t, merged["gateway"].(map[string]any), "providerOnly")
	require.Equal(t, "provider", provider["tenant"])
}

func operationSequence(requests []MetaRequest) []MetaOperation {
	operations := make([]MetaOperation, 0, len(requests))
	for _, request := range requests {
		operations = append(operations, request.Operation)
	}
	return operations
}

func requireInboundMeta(
	t *testing.T,
	metas []InboundMeta,
	operation MetaOperation,
	source MetaSource,
) InboundMeta {
	t.Helper()
	for _, meta := range metas {
		if meta.Operation == operation &&
			meta.Source == source {
			require.NotEmpty(t, meta.Meta)
			return meta
		}
	}
	t.Fatalf("missing inbound meta: operation=%s source=%s", operation, source)
	return InboundMeta{}
}
