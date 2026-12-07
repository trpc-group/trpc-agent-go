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
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestSessionConfigOptionsFromNewSession(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "wait")
	selectOptions, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Len(t, selectOptions, 1)
	require.Equal(t, "model", selectOptions[0].ID)
	require.Equal(t, SessionConfigOptionCategoryModel, selectOptions[0].Category)
	require.Equal(t, "model-1", selectOptions[0].CurrentValue)
	require.Equal(t, 0, selectOptions[0].Order)
	require.Len(t, selectOptions[0].Values, 2)

	booleanOptions, ok := acpAgent.SessionConfigBooleanOptions(key)
	require.True(t, ok)
	require.Len(t, booleanOptions, 1)
	require.Equal(t, "read_only", booleanOptions[0].ID)
	require.False(t, booleanOptions[0].CurrentValue)
	require.Equal(t, 1, booleanOptions[0].Order)

	selectOptions[0].Values[0].Name = "mutated"
	again, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "Model 1", again[0].Values[0].Name)
}

func TestSessionConfigUpdateBeforeNewSessionResponse(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "session_new_config_update")
	selectOptions, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-2", selectOptions[0].CurrentValue)
	booleanOptions, ok := acpAgent.SessionConfigBooleanOptions(key)
	require.True(t, ok)
	require.True(t, booleanOptions[0].CurrentValue)

	acpAgent.sessions.mu.RLock()
	require.Empty(t, acpAgent.sessions.pendingConfigs)
	require.Empty(t, acpAgent.sessions.activeConfigAcquisitions)
	acpAgent.sessions.mu.RUnlock()
}

func TestSessionConfigOptionsFromLoadedSession(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-load",
	}
	invocation := newSessionInvocation(t, service, key)
	setPersistedSessionState(
		t,
		acpAgent,
		invocation.Session,
		acpsdk.SessionId("persisted-session"),
	)

	_, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	options, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-1", options[0].CurrentValue)
}

func TestSessionConfigUpdateBeforeLoadSessionResponse(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"load_config_update",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-load-update",
	}
	invocation := newSessionInvocation(t, service, key)
	setPersistedSessionState(
		t,
		acpAgent,
		invocation.Session,
		acpsdk.SessionId("persisted-session"),
	)

	_, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	options, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-2", options[0].CurrentValue)
	booleanOptions, ok := acpAgent.SessionConfigBooleanOptions(key)
	require.True(t, ok)
	require.True(t, booleanOptions[0].CurrentValue)
}

func TestPendingSessionConfigIsProcessScopedAndBounded(t *testing.T) {
	t.Parallel()

	store := newACPSessionStore()
	firstProcess := &processConnection{generation: 1, ctx: context.Background()}
	secondProcess := &processConnection{generation: 1, ctx: context.Background()}
	sessionID := acpsdk.SessionId("shared-session-id")
	store.beginSessionConfigAcquisition(firstProcess)
	store.beginSessionConfigAcquisition(secondProcess)

	require.True(t, store.applyOrStageSessionConfig(
		firstProcess,
		sessionID,
		helperSessionConfigOptions("model-2", true),
	))
	require.True(t, store.applyOrStageSessionConfig(
		secondProcess,
		sessionID,
		helperSessionConfigOptions("model-1", false),
	))

	first := &acpSession{
		key:        session.Key{AppName: "app", UserID: "user", SessionID: "first"},
		id:         sessionID,
		generation: firstProcess.generation,
		process:    firstProcess,
		config: newSessionConfiguration(
			helperSessionConfigOptions("model-1", false),
		),
	}
	store.put(first)
	firstConfig := first.sessionConfigSnapshot()
	require.Equal(t, "model-2", firstConfig.selectOptions()[0].CurrentValue)
	require.True(t, firstConfig.booleanOptions()[0].CurrentValue)

	store.mu.RLock()
	require.Len(t, store.pendingConfigs, 1)
	for key := range store.pendingConfigs {
		require.Same(t, secondProcess, key.process)
	}
	store.mu.RUnlock()

	store.retireProcess(firstProcess)
	store.mu.RLock()
	require.Len(t, store.pendingConfigs, 1)
	store.mu.RUnlock()
	store.retireProcess(secondProcess)
	store.mu.RLock()
	require.Empty(t, store.pendingConfigs)
	store.mu.RUnlock()

	thirdProcess := &processConnection{generation: 2, ctx: context.Background()}
	require.False(t, store.applyOrStageSessionConfig(
		thirdProcess,
		"inactive",
		helperSessionConfigOptions("model-2", true),
	))
	store.beginSessionConfigAcquisition(thirdProcess)
	for index := 0; index < maxPendingSessionConfigs+8; index++ {
		require.True(t, store.applyOrStageSessionConfig(
			thirdProcess,
			acpsdk.SessionId(fmt.Sprintf("pending-%d", index)),
			helperSessionConfigOptions("model-2", true),
		))
	}
	store.mu.RLock()
	require.LessOrEqual(t, len(store.pendingConfigs), maxPendingSessionConfigs)
	store.mu.RUnlock()
	store.endSessionConfigAcquisition(thirdProcess, nil)
	store.mu.RLock()
	require.Empty(t, store.pendingConfigs)
	require.Empty(t, store.activeConfigAcquisitions)
	store.mu.RUnlock()
}

func TestSessionConfigGroupedSelectValues(t *testing.T) {
	t.Parallel()

	values := acpsdk.SessionConfigSelectOptionsGrouped{
		{
			Group: "recommended",
			Name:  "Recommended",
			Options: []acpsdk.SessionConfigSelectOption{
				{Value: "model-1", Name: "Model 1"},
			},
		},
		{
			Group: "other",
			Name:  "Other",
			Options: []acpsdk.SessionConfigSelectOption{
				{Value: "model-2", Name: "Model 2"},
			},
		},
	}
	config := newSessionConfiguration([]acpsdk.SessionConfigOption{
		{
			Select: &acpsdk.SessionConfigOptionSelect{
				Id:           "model",
				Name:         "Model",
				CurrentValue: "model-1",
				Options: acpsdk.SessionConfigSelectOptions{
					Grouped: &values,
				},
			},
		},
	})
	options := config.selectOptions()
	require.Len(t, options, 1)
	require.Equal(t, []SessionConfigSelectValue{
		{
			Value:     "model-1",
			Name:      "Model 1",
			Group:     "recommended",
			GroupName: "Recommended",
		},
		{
			Value:     "model-2",
			Name:      "Model 2",
			Group:     "other",
			GroupName: "Other",
		},
	}, options[0].Values)
}

func TestSessionConfigOptionsWithoutBinding(t *testing.T) {
	t.Parallel()

	var acpAgent *ACPAgent
	_, ok := acpAgent.SessionConfigSelectOptions(session.Key{})
	require.False(t, ok)

	acpAgent, _ = newConfigTestAgent(t, "wait")
	_, ok = acpAgent.SessionConfigBooleanOptions(session.Key{
		AppName:   "missing",
		UserID:    "missing",
		SessionID: "missing",
	})
	require.False(t, ok)

	zero := &ACPAgent{}
	_, ok = zero.SessionConfigSelectOptions(session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "zero",
	})
	require.False(t, ok)
}

func TestSetSessionConfigSelectOption(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "wait")
	require.NoError(t, acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"model",
		"model-2",
	))

	options, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-2", options[0].CurrentValue)

	err := acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"model",
		"missing",
	)
	require.ErrorIs(t, err, ErrSessionConfigValueNotAllowed)

	err = acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"missing",
		"model-1",
	)
	require.ErrorIs(t, err, ErrSessionConfigOptionNotFound)

	err = acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"read_only",
		"true",
	)
	require.ErrorIs(t, err, ErrSessionConfigOptionTypeMismatch)
}

func TestSessionConfigHelperRejectsUnknownSession(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		request acpsdk.SetSessionConfigOptionRequest
	}{
		{
			name: "select",
			request: acpsdk.SetSessionConfigOptionRequest{
				ValueId: &acpsdk.SetSessionConfigOptionValueId{
					SessionId: "unknown-session",
					ConfigId:  "model",
					Value:     "model-2",
				},
			},
		},
		{
			name: "boolean",
			request: acpsdk.SetSessionConfigOptionRequest{
				Boolean: &acpsdk.SetSessionConfigOptionBoolean{
					SessionId: "unknown-session",
					ConfigId:  "read_only",
					Type:      "boolean",
					Value:     true,
				},
			},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			acpAgent, key := newConfigTestAgent(t, "wait")
			binding := acpAgent.sessions.lookup(key)
			require.NotNil(t, binding)

			_, err := binding.process.connection.SetSessionConfigOption(
				context.Background(),
				test.request,
			)
			var requestErr *acpsdk.RequestError
			require.ErrorAs(t, err, &requestErr)
			require.Equal(t, -32002, requestErr.Code)

			selectOptions, ok := acpAgent.SessionConfigSelectOptions(binding.key)
			require.True(t, ok)
			require.Equal(t, "model-1", selectOptions[0].CurrentValue)
			booleanOptions, ok := acpAgent.SessionConfigBooleanOptions(binding.key)
			require.True(t, ok)
			require.False(t, booleanOptions[0].CurrentValue)
		})
	}
}

func TestSetSessionConfigBooleanOption(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "wait")
	require.NoError(t, acpAgent.SetSessionConfigBooleanOption(
		context.Background(),
		key,
		"read_only",
		true,
	))

	options, ok := acpAgent.SessionConfigBooleanOptions(key)
	require.True(t, ok)
	require.True(t, options[0].CurrentValue)

	require.NoError(t, acpAgent.SetSessionConfigBooleanOption(
		context.Background(),
		key,
		"read_only",
		false,
	))
	options, ok = acpAgent.SessionConfigBooleanOptions(key)
	require.True(t, ok)
	require.False(t, options[0].CurrentValue)

	err := acpAgent.SetSessionConfigBooleanOption(
		context.Background(),
		key,
		"model",
		true,
	)
	require.ErrorIs(t, err, ErrSessionConfigOptionTypeMismatch)
}

func TestSetSessionConfigOptionErrorKeepsCachedValue(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "set_config_error")
	err := acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"model",
		"model-2",
	)
	require.ErrorContains(t, err, "set config failed")

	options, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-1", options[0].CurrentValue)
}

func TestSetSessionConfigOptionChecksCancellationAfterMetadata(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "wait")
	providerStarted := make(chan struct{})
	var startedOnce sync.Once
	acpAgent.connections.metaProvider = MetaProviderFunc(func(
		ctx context.Context,
		_ MetaRequest,
	) (map[string]any, error) {
		startedOnce.Do(func() {
			close(providerStarted)
		})
		<-ctx.Done()
		return nil, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- acpAgent.SetSessionConfigSelectOption(
			ctx,
			key,
			"model",
			"model-2",
		)
	}()
	select {
	case <-providerStarted:
	case <-time.After(time.Second):
		t.Fatal("config metadata provider did not start")
	}
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("config setter did not stop after cancellation")
	}
}

func TestSetSessionConfigOptionPreservesCancellationAfterRPC(t *testing.T) {
	t.Parallel()

	marker := t.TempDir() + "/config-set"
	acpAgent := newHelperAgentWithConfig(
		t,
		"config_set_hang",
		io.Discard,
		false,
		func(config *processConfig) {
			config.Env = append(
				config.Env,
				"ACP_HELPER_CONFIG_SET_MARKER="+marker,
			)
		},
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-cancel-after-rpc",
	}
	_, err := acpAgent.acquireSession(
		context.Background(),
		newSessionInvocation(t, service, key),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- acpAgent.SetSessionConfigSelectOption(
			ctx,
			key,
			"model",
			"model-2",
		)
	}()
	requireFileEventually(t, marker)
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("config setter did not stop after RPC cancellation")
	}
}

func TestSessionConfigOptionsIgnoreRetiredBinding(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "wait")
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)
	binding.retire()

	_, ok := acpAgent.SessionConfigSelectOptions(key)
	require.False(t, ok)
	_, ok = acpAgent.SessionConfigBooleanOptions(key)
	require.False(t, ok)
}

func TestSetSessionConfigOptionUnknownSessionRetiresBindingAndRecovers(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"load_config_unknown_once",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-unknown-recovery",
	}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	stateKeys := newACPSessionStateKeys("acp-helper")
	persistedID := loadSessionState(t, service, invocation.Session)[stateKeys.sessionID]

	err = acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"model",
		"model-2",
	)
	var requestErr *acpsdk.RequestError
	require.ErrorAs(t, err, &requestErr)
	require.Equal(t, -32002, requestErr.Code)
	require.True(t, binding.retired.Load())
	require.Nil(t, acpAgent.sessions.lookup(key))
	_, ok := acpAgent.SessionConfigSelectOptions(key)
	require.False(t, ok)
	require.Equal(t, persistedID,
		loadSessionState(t, service, invocation.Session)[stateKeys.sessionID])

	invocation.Message = model.NewUserMessage("recover after unknown config session")
	events, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	for evt := range events {
		require.Nil(t, evt.Error)
	}

	recovered := acpAgent.sessions.lookup(key)
	require.NotNil(t, recovered)
	require.NotSame(t, binding, recovered)
	require.Equal(t, binding.id, recovered.id)
	require.NoError(t, acpAgent.SetSessionConfigBooleanOption(
		context.Background(),
		key,
		"read_only",
		true,
	))
}

func TestSetSessionConfigOptionWithoutBinding(t *testing.T) {
	t.Parallel()

	acpAgent, _ := newConfigTestAgent(t, "wait")
	err := acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		session.Key{
			AppName:   "missing",
			UserID:    "missing",
			SessionID: "missing",
		},
		"model",
		"model-2",
	)
	require.ErrorIs(t, err, ErrSessionNotActive)
}

func TestSetSessionConfigOptionAfterCloseIsInactive(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "wait")
	require.NoError(t, acpAgent.CloseSession(context.Background(), key))
	err := acpAgent.SetSessionConfigBooleanOption(
		context.Background(),
		key,
		"read_only",
		true,
	)
	require.ErrorIs(t, err, ErrSessionNotActive)
}

func TestSessionConfigUpdateCachesWithoutActiveTurn(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "wait")
	binding := acpAgent.sessions.lookup(key)
	require.NotNil(t, binding)

	var observedModel string
	client := &protocolClient{
		process:  binding.process,
		sessions: acpAgent.sessions,
		metaObserver: MetaObserverFunc(func(context.Context, InboundMeta) {
			observedModel = binding.sessionConfigSnapshot().
				selectOptions()[0].CurrentValue
		}),
	}
	err := client.SessionUpdate(context.Background(), acpsdk.SessionNotification{
		SessionId: binding.id,
		Meta:      map[string]any{"trace_id": "config-update"},
		Update: acpsdk.SessionUpdate{
			ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
				ConfigOptions: helperSessionConfigOptions("model-2", true),
			},
		},
	})
	require.NoError(t, err)

	selectOptions, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-2", selectOptions[0].CurrentValue)
	booleanOptions, ok := acpAgent.SessionConfigBooleanOptions(key)
	require.True(t, ok)
	require.True(t, booleanOptions[0].CurrentValue)
	require.Equal(t, "model-2", observedModel)
}

func TestSessionConfigResponseDoesNotOverwriteNewerNotification(t *testing.T) {
	t.Parallel()

	binding := &acpSession{
		config: newSessionConfiguration(
			helperSessionConfigOptions("model-1", false),
		),
	}
	requestConfig, requestRevision := binding.sessionConfigState()
	binding.applySessionConfigNotification(
		helperSessionConfigOptions("model-2", true),
	)
	binding.applySessionConfigResponse(
		helperSessionConfigOptions("model-1", false),
		requestConfig,
		requestRevision,
	)

	config := binding.sessionConfigSnapshot()
	require.Equal(t, "model-2", config.selectOptions()[0].CurrentValue)
	require.True(t, config.booleanOptions()[0].CurrentValue)
}

func TestSessionConfigResponseDoesNotResurrectRemovedOptions(t *testing.T) {
	t.Parallel()

	binding := &acpSession{
		config: newSessionConfiguration(
			helperSessionConfigOptions("model-1", false),
		),
	}
	requestConfig, requestRevision := binding.sessionConfigState()
	binding.applySessionConfigNotification(nil)
	binding.applySessionConfigResponse(
		helperSessionConfigOptions("model-1", false),
		requestConfig,
		requestRevision,
	)

	require.Empty(t, binding.sessionConfigSnapshot().options)
}

func TestSessionConfigResponseAppliesDeleteAndUpdateAfterNotification(t *testing.T) {
	t.Parallel()

	requestConfig := newSessionConfiguration(
		helperSessionConfigOptions("model-1", false),
	)
	currentOptions := helperSessionConfigOptions("model-2", false)[:1]
	binding := &acpSession{config: requestConfig.clone()}
	_, requestRevision := binding.sessionConfigState()
	binding.applySessionConfigNotification(currentOptions)
	binding.applySessionConfigResponse(
		helperSessionConfigOptions("model-1", false),
		requestConfig,
		requestRevision,
	)

	config := binding.sessionConfigSnapshot()
	require.Len(t, config.options, 1)
	require.Equal(t, "model", config.options[0].id)
	require.Equal(t, "model-2", config.options[0].selectValue)
	require.Equal(t, 0, config.options[0].order)
}

func TestSessionConfigMergePreservesNotificationOrder(t *testing.T) {
	t.Parallel()

	requestOptions := helperSessionConfigOptions("model-1", false)
	requestConfig := newSessionConfiguration(requestOptions)
	binding := &acpSession{config: requestConfig.clone()}
	_, requestRevision := binding.sessionConfigState()
	binding.applySessionConfigNotification([]acpsdk.SessionConfigOption{
		requestOptions[1],
		requestOptions[0],
	})
	binding.applySessionConfigResponse(
		requestOptions,
		requestConfig,
		requestRevision,
	)

	config := binding.sessionConfigSnapshot()
	require.Len(t, config.options, 2)
	require.Equal(t, "read_only", config.options[0].id)
	require.Equal(t, "model", config.options[1].id)
	require.Equal(t, 0, config.options[0].order)
	require.Equal(t, 1, config.options[1].order)
}

func TestSessionConfigResponseDeletionAppliesWithoutNotification(t *testing.T) {
	t.Parallel()

	requestConfig := newSessionConfiguration(
		helperSessionConfigOptions("model-1", false),
	)
	binding := &acpSession{config: requestConfig.clone()}
	_, requestRevision := binding.sessionConfigState()
	binding.applySessionConfigNotification(
		helperSessionConfigOptions("model-1", false),
	)
	binding.applySessionConfigResponse(nil, requestConfig, requestRevision)

	require.Empty(t, binding.sessionConfigSnapshot().options)
}

func TestSessionConfigResponseCommitPrecedesMetaObserver(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_ECHO_META=1"),
		WithMetaProviderFunc(func(
			context.Context,
			MetaRequest,
		) (map[string]any, error) {
			return map[string]any{"trace_id": "config-response"}, nil
		}),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-response-order",
	}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)

	observerEntered := make(chan struct{})
	observerRelease := make(chan struct{})
	var (
		observerOnce  sync.Once
		observerClose sync.Once
	)
	releaseObserver := func() {
		observerClose.Do(func() {
			close(observerRelease)
		})
	}
	t.Cleanup(releaseObserver)
	acpAgent.connections.metaObserver = MetaObserverFunc(func(
		_ context.Context,
		meta InboundMeta,
	) {
		if meta.Operation != MetaOperationSessionConfigOption ||
			meta.Source != MetaSourceResponse {
			return
		}
		observerOnce.Do(func() {
			close(observerEntered)
		})
		<-observerRelease
	})

	setterResult := make(chan error, 1)
	go func() {
		setterResult <- acpAgent.SetSessionConfigSelectOption(
			context.Background(),
			key,
			"model",
			"model-2",
		)
	}()
	select {
	case <-observerEntered:
	case <-time.After(time.Second):
		t.Fatal("config response observer was not entered")
	}

	client := &protocolClient{
		process:  binding.process,
		sessions: acpAgent.sessions,
	}
	require.NoError(t, client.SessionUpdate(
		context.Background(),
		acpsdk.SessionNotification{
			SessionId: binding.id,
			Update: acpsdk.SessionUpdate{
				ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
					ConfigOptions: helperSessionConfigOptions("model-1", false),
				},
			},
		},
	))
	releaseObserver()
	require.NoError(t, <-setterResult)

	options, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-1", options[0].CurrentValue)
}

func TestSessionConfigUpdateProducesExtensionEvent(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation", "agent")
	events, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.SessionUpdate{
			ConfigOptionUpdate: &acpsdk.SessionConfigOptionUpdate{
				ConfigOptions: helperSessionConfigOptions("model-2", true),
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, events, 1)

	raw, ok := events[0].Extensions[acpSessionConfigExtension]
	require.True(t, ok)
	var snapshot sessionConfigSnapshot
	require.NoError(t, json.Unmarshal(raw, &snapshot))
	require.Equal(t, "model-2", snapshot.SelectOptions[0].CurrentValue)
	require.True(t, snapshot.BooleanOptions[0].CurrentValue)
}

func TestSetSessionConfigOptionAfterProcessExitDoesNotRebind(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithConfig(
		t,
		"resume_success",
		io.Discard,
		false,
		nil,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-restart",
	}
	binding, err := acpAgent.acquireSession(
		context.Background(),
		newSessionInvocation(t, service, key),
	)
	require.NoError(t, err)

	acpAgent.connections.retireProcess(binding.process, context.Canceled)
	requireProcessDone(t, binding.process)

	err = acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"model",
		"model-2",
	)
	require.ErrorIs(t, err, ErrSessionNotActive)
	require.True(t, binding.retired.Load())
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.Equal(t, uint64(1),
		snapshotConnectionManager(acpAgent.connections).generation)
}

func TestSetSessionConfigOptionWorksAfterPromptRecoversProcess(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithConfig(
		t,
		"resume_success",
		io.Discard,
		false,
		nil,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-recovered",
	}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(
		context.Background(),
		invocation,
	)
	require.NoError(t, err)

	acpAgent.connections.retireProcess(binding.process, context.Canceled)
	requireProcessDone(t, binding.process)

	invocation.Message = model.NewUserMessage("recover the session")
	events, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEvents(events))

	recovered := acpAgent.sessions.lookup(key)
	require.NotNil(t, recovered)
	require.NotSame(t, binding, recovered)
	require.Equal(t, binding.id, recovered.id)
	require.Equal(t, uint64(2),
		snapshotConnectionManager(acpAgent.connections).generation)

	require.NoError(t, acpAgent.SetSessionConfigSelectOption(
		context.Background(),
		key,
		"model",
		"model-2",
	))
	options, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-2", options[0].CurrentValue)
}

func TestPromptConfigUpdateIsCachedAndEmitted(t *testing.T) {
	t.Parallel()

	acpAgent, key := newConfigTestAgent(t, "prompt_config_update")
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, key)
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(context.Background(), invocation)
	require.NoError(t, err)
	var updateFound bool
	for event := range events {
		if event == nil {
			continue
		}
		if _, ok := event.Extensions[acpSessionConfigExtension]; ok {
			updateFound = true
		}
	}
	require.True(t, updateFound)

	options, ok := acpAgent.SessionConfigSelectOptions(key)
	require.True(t, ok)
	require.Equal(t, "model-2", options[0].CurrentValue)
}

func newConfigTestAgent(t *testing.T, mode string) (*ACPAgent, session.Key) {
	t.Helper()
	acpAgent := newHelperAgentWithOptions(
		t,
		mode,
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "config-" + mode,
	}
	_, err := acpAgent.acquireSession(
		context.Background(),
		newSessionInvocation(t, service, key),
	)
	require.NoError(t, err)
	return acpAgent, key
}

func requireProcessDone(t *testing.T, process *processConnection) {
	t.Helper()
	select {
	case <-process.done:
	case <-time.After(time.Second):
		t.Fatal("retired process did not stop")
	}
}
