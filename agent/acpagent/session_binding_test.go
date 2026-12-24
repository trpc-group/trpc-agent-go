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
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestAcquireSessionTimeoutInterruptsBlockedWriteAndAllowsRecovery(t *testing.T) {
	t.Parallel()
	requestLog := t.TempDir() + "/requests"
	var padded atomic.Bool
	acpAgent := newHelperAgentWithOptions(t, "load_block_read_once", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_BLOCK_READ_MARKER="+t.TempDir()+"/blocked", "ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"),
		WithSessionAcquireTimeout(100*time.Millisecond),
		WithMetaProviderFunc(func(ctx context.Context, request MetaRequest) (map[string]any, error) {
			if request.Operation == MetaOperationSessionNew && !padded.Swap(true) {
				return map[string]any{"padding": strings.Repeat("x", 1024*1024)}, nil
			}
			return nil, nil
		}),
	)
	ctx := integrationContext(t)
	first, err := acpAgent.connections.connect(ctx)
	require.NoError(t, err)
	invocation := newSessionInvocation(t, inmemory.NewSessionService(), session.Key{
		AppName: "app", UserID: "user", SessionID: "blocked-write",
	})
	started := time.Now()
	_, err = acpAgent.acquireSession(ctx, invocation)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(started), time.Second)
	requireProcessDone(t, first)
	require.Nil(t, acpAgent.connections.currentProcess())
	require.Nil(t, acpAgent.sessions.lookup(session.Key{AppName: "app", UserID: "user", SessionID: "blocked-write"}))
	_, exists := invocation.Session.GetState(newACPSessionStateKeys("acp-helper").sessionID)
	require.False(t, exists)
	binding, err := acpAgent.acquireSession(ctx, invocation)
	require.NoError(t, err)
	require.NotSame(t, first, binding.process)
	require.Equal(t, uint64(2), binding.generation)
	other := newSessionInvocation(t, invocation.SessionService, session.Key{
		AppName: "app", UserID: "other-user", SessionID: "other-session",
	})
	otherBinding, err := acpAgent.acquireSession(ctx, other)
	require.NoError(t, err)
	require.Same(t, binding.process, otherBinding.process)
	require.Equal(t, 2, countHelperRequests(readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionNew))
}

func TestAcquireSessionRecoveryTimeoutInterruptsBlockedWrite(t *testing.T) {
	t.Parallel()
	var padded atomic.Bool
	requestLog := t.TempDir() + "/requests"
	acpAgent := newHelperAgentWithOptions(t, "load_block_read_once", io.Discard, false,
		WithEnv("ACP_HELPER_BLOCK_READ_MARKER="+t.TempDir()+"/blocked", "ACP_HELPER_REQUEST_LOG="+requestLog),
		WithSessionAcquireTimeout(100*time.Millisecond),
		WithMetaProviderFunc(func(ctx context.Context, request MetaRequest) (map[string]any, error) {
			if request.Operation == MetaOperationSessionLoad && !padded.Swap(true) {
				return map[string]any{"padding": strings.Repeat("x", 1024*1024)}, nil
			}
			return nil, nil
		}),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "blocked-load"})
	setPersistedSessionState(t, acpAgent, invocation.Session, "original-session")
	keys := newACPSessionStateKeys(acpAgent.config.Name)
	state := session.StateMap{}
	for _, key := range []string{keys.sessionID, keys.launchFingerprint, keys.agentVersion, keys.workspaceID, keys.workspaceWorkDir} {
		state[key], _ = invocation.Session.GetState(key)
	}
	require.NoError(t, service.UpdateSessionState(context.Background(), session.Key{
		AppName: "app", UserID: "user", SessionID: "blocked-load",
	}, state))
	before := loadSessionState(t, service, invocation.Session)
	ctx := integrationContext(t)
	first, err := acpAgent.connections.connect(ctx)
	require.NoError(t, err)
	_, err = acpAgent.acquireSession(ctx, invocation)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	responseErr := model.ResponseErrorFromError(err, "agent_run_error")
	require.NotNil(t, responseErr.Code)
	require.Equal(t, ErrorCodeSessionRecoveryFailed, *responseErr.Code)
	requireProcessDone(t, first)
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	binding, err := acpAgent.acquireSession(ctx, invocation)
	require.NoError(t, err)
	require.Equal(t, acpsdk.SessionId("original-session"), binding.id)
	require.Equal(t, uint64(2), binding.generation)
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	require.Zero(t, countHelperRequests(readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionNew))
}

func TestAcquireSessionTimeoutInterruptsSharedAuthenticationWrite(t *testing.T) {
	t.Parallel()
	var padded atomic.Bool
	acpAgent := newHelperAgentWithOptions(t, "load_auth_block_read_once", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithEnv("ACP_HELPER_BLOCK_READ_MARKER="+t.TempDir()+"/blocked"),
		WithSessionAcquireTimeout(100*time.Millisecond),
		WithMetaProviderFunc(func(ctx context.Context, request MetaRequest) (map[string]any, error) {
			if request.Operation == MetaOperationAuthenticate && !padded.Swap(true) {
				return map[string]any{"padding": strings.Repeat("x", 1024*1024)}, nil
			}
			return nil, nil
		}),
	)
	ctx := integrationContext(t)
	first, err := acpAgent.connections.connect(ctx)
	require.NoError(t, err)
	invocation := newSessionInvocation(t, inmemory.NewSessionService(), session.Key{AppName: "app", UserID: "user", SessionID: "blocked-auth"})
	_, err = acpAgent.acquireSession(ctx, invocation)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireProcessDone(t, first)
	// The authentication flight must terminate too, rather than leave a
	// blocked writer behind after its acquisition waiter has returned.
	result := first.authGroup.DoChan(authSingleflightKey, func() (any, error) { return "released", nil })
	select {
	case got := <-result:
		if got.Shared {
			require.Error(t, got.Err)
		} else {
			require.Equal(t, "released", got.Val)
		}
	case <-time.After(time.Second):
		t.Fatal("shared authentication write did not terminate")
	}
	binding, err := acpAgent.acquireSession(ctx, invocation)
	require.NoError(t, err)
	require.NotSame(t, first, binding.process)
}

func TestAcquireSessionMapsFullKeyAndPersistsState(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	first := newSessionInvocation(t, service, session.Key{
		AppName:   "app-one",
		UserID:    "user-one",
		SessionID: "shared-id",
	})
	second := newSessionInvocation(t, service, session.Key{
		AppName:   "app-one",
		UserID:    "user-two",
		SessionID: "shared-id",
	})

	firstBinding, err := acpAgent.acquireSession(context.Background(), first)
	require.NoError(t, err)
	secondBinding, err := acpAgent.acquireSession(context.Background(), second)
	require.NoError(t, err)
	require.NotSame(t, firstBinding, secondBinding)
	require.NotEqual(t, firstBinding.id, secondBinding.id)
	require.Same(t, firstBinding.process, secondBinding.process)
	require.Equal(t, snapshotConnectionManager(acpAgent.connections).generation,
		firstBinding.generation)
	require.Equal(t, firstBinding.generation, secondBinding.generation)
	require.Len(t, acpAgent.sessions.byKey, 2)

	stateKeys := newACPSessionStateKeys("acp-helper")
	firstState := loadSessionState(t, service, first.Session)
	require.Len(t, firstState, 5)
	require.Equal(t, string(firstBinding.id), string(firstState[stateKeys.sessionID]))
	require.Equal(t, acpAgent.launchFingerprint,
		string(firstState[stateKeys.launchFingerprint]))
	require.Equal(t, "1.2.3", string(firstState[stateKeys.agentVersion]))

	again, err := acpAgent.acquireSession(context.Background(), first)
	require.NoError(t, err)
	require.Same(t, firstBinding, again)
	require.Len(t, acpAgent.sessions.byKey, 2)
}

func TestDelayedBindingEventDoesNotOverwritePersistedSessionState(t *testing.T) {
	t.Parallel()

	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "delayed-state-write",
	}
	_, err := service.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)

	stateKeys := newACPSessionStateKeys("test-agent")
	stateA := session.StateMap{
		stateKeys.sessionID:         []byte("session-a"),
		stateKeys.launchFingerprint: []byte("fingerprint-a"),
		stateKeys.agentVersion:      []byte("version-a"),
	}
	stateB := session.StateMap{
		stateKeys.sessionID:         []byte("session-b"),
		stateKeys.launchFingerprint: []byte("fingerprint-b"),
		stateKeys.agentVersion:      []byte("version-b"),
	}
	require.NoError(t, service.UpdateSessionState(
		context.Background(),
		key,
		stateA,
	))

	acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
	bindingA := &acpSession{
		key:        key,
		id:         "session-a",
		boundState: stateA,
	}
	out := make(chan *event.Event, 1)
	delayed := event.New("invocation-a", "test-agent")
	require.NoError(t, acpAgent.emitEvent(
		context.Background(),
		nil,
		bindingA,
		out,
		delayed,
	))
	delayed = <-out
	require.Empty(t, delayed.StateDelta)

	require.NoError(t, service.UpdateSessionState(
		context.Background(),
		key,
		stateB,
	))
	stored, err := service.GetSession(context.Background(), key)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NoError(t, service.AppendEvent(
		context.Background(),
		stored,
		delayed,
	))

	persisted := loadSessionState(t, service, stored)
	require.Equal(t, stateB[stateKeys.sessionID], persisted[stateKeys.sessionID])
	require.Equal(t, stateB[stateKeys.launchFingerprint], persisted[stateKeys.launchFingerprint])
	require.Equal(t, stateB[stateKeys.agentVersion], persisted[stateKeys.agentVersion])
}

func TestAcquireSessionRedactsSessionNewErrorFromLog(t *testing.T) {
	logs := captureACPErrorLogs(t)
	acpAgent := newHelperAgentWithOptions(
		t,
		"session_new_error",
		io.Discard,
		false,
		WithAuthMethodSelector(agentLoginSelector()),
	)
	t.Cleanup(func() {
		require.NoError(t, acpAgent.Close())
	})
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session-new-error",
	})

	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.Nil(t, binding)
	require.ErrorContains(t, err, helperSensitiveAuthData)
	var requestErr *acpsdk.RequestError
	require.ErrorAs(t, err, &requestErr)
	require.Equal(t, -32603, requestErr.Code)
	require.Contains(t, logs.String(), "acpagent: session acquisition failed")
	require.Contains(t, logs.String(), "rpc_code=-32603")
	require.NotContains(t, logs.String(), helperSensitiveAuthData)
}

func TestCloseSessionIsIdempotent(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "close-session",
	}
	invocation := newSessionInvocation(t, service, key)
	_, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)

	require.NoError(t, acpAgent.CloseSession(context.Background(), key))
	require.NoError(t, acpAgent.CloseSession(context.Background(), key))
	require.Len(t, acpAgent.sessions.byKey, 0)
	require.Equal(t, lifecycleRunning,
		snapshotConnectionManager(acpAgent.connections).state)
}

func TestCloseSessionRetiresQueuedPromptBinding(t *testing.T) {
	t.Parallel()

	closeMarker := t.TempDir() + "/close-marker"
	acpAgent := newHelperAgentWithConfig(
		t,
		"load_success",
		io.Discard,
		false,
		func(config *processConfig) {
			config.Env = append(
				config.Env,
				"ACP_HELPER_CLOSE_MARKER="+closeMarker,
			)
		},
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "close-queued-prompt",
	}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)

	require.NoError(t, acpAgent.CloseSession(context.Background(), key))
	require.Len(t, acpAgent.sessions.byKey, 0)
	require.FileExists(t, closeMarker)

	err = binding.acquirePrompt(context.Background())
	require.ErrorIs(t, err, errSessionRetired)

	next, err := acpAgent.acquirePromptSession(
		context.Background(),
		invocation,
		binding,
	)
	require.NoError(t, err)
	defer next.releasePrompt()
	require.NotSame(t, binding, next)
	require.Equal(t, binding.id, next.id)
	require.Same(t, next, acpAgent.sessions.lookup(key))
}

func TestCloseSessionErrorRetiresBinding(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"close_error",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "close-error",
	}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	stateKeys := newACPSessionStateKeys("acp-helper")
	persistedID := loadSessionState(t, service, invocation.Session)[stateKeys.sessionID]

	err = acpAgent.CloseSession(context.Background(), key)
	require.ErrorContains(t, err, "session close called")
	require.True(t, binding.retired.Load())
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.Nil(t, acpAgent.sessions.lookupByID(binding.id))
	require.Equal(
		t,
		persistedID,
		loadSessionState(t, service, invocation.Session)[stateKeys.sessionID],
	)
}

func TestSessionCloseOutcomeUncertain(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "success", want: false},
		{
			name: "unsupported",
			err:  errSessionCloseUnsupported,
			want: false,
		},
		{
			name: "metadata failure",
			err: &metaProviderError{
				Err: errors.New("metadata failed"),
			},
			want: false,
		},
		{
			name: "local SDK internal error",
			err:  &acpsdk.RequestError{Code: -32603, Message: "Internal error"},
			want: true,
		},
		{
			name: "peer rejection",
			err:  &acpsdk.RequestError{Code: -32001, Message: "rejected"},
			want: true,
		},
		{
			name: "transport failure",
			err:  errors.New("transport failed"),
			want: true,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.want, sessionCloseOutcomeUncertain(test.err))
		})
	}
}

func TestCloseSessionUnconfirmedRetiresBinding(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"close_hang",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "close-unconfirmed",
	}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	stateKeys := newACPSessionStateKeys("acp-helper")
	persistedID := loadSessionState(t, service, invocation.Session)[stateKeys.sessionID]

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err = acpAgent.CloseSession(ctx, key)
	require.Error(t, err)
	require.True(t, binding.retired.Load())
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.Nil(t, acpAgent.sessions.lookupByID(binding.id))
	require.Equal(t, persistedID,
		loadSessionState(t, service, invocation.Session)[stateKeys.sessionID])
	// A response wait honors cancellation without retiring the shared process.
	time.Sleep(2 * defaultOperationCancelGrace)
	require.Same(t, binding.process, acpAgent.connections.currentProcess())
}

func TestPublicSessionOperationsInterruptBlockedWriteAndRecover(t *testing.T) {
	for _, operation := range []string{"close", "select", "boolean"} {
		operation := operation
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			marker := t.TempDir() + "/blocked"
			acpAgent := newHelperAgentWithOptions(t, "load_session_block_read_once", io.Discard, false,
				WithEnv("ACP_HELPER_SKIP_AUTH=1", "ACP_HELPER_BLOCK_READ_MARKER="+marker),
				WithMetaProviderFunc(func(ctx context.Context, request MetaRequest) (map[string]any, error) {
					if request.Operation == MetaOperationSessionClose || request.Operation == MetaOperationSessionConfigOption {
						return map[string]any{"padding": strings.Repeat("x", 1024*1024)}, nil
					}
					return nil, nil
				}),
			)
			service := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "blocked-operation"}
			invocation := newSessionInvocation(t, service, key)
			binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
			require.NoError(t, err)
			otherKey := session.Key{AppName: "app", UserID: "other-user", SessionID: "other-session"}
			otherInvocation := newSessionInvocation(t, service, otherKey)
			other, err := acpAgent.acquireSession(integrationContext(t), otherInvocation)
			require.NoError(t, err)
			require.Same(t, binding.process, other.process)
			requireFileEventually(t, marker)
			state := loadSessionState(t, service, invocation.Session)
			otherState := loadSessionState(t, service, otherInvocation.Session)

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				switch operation {
				case "close":
					result <- acpAgent.CloseSession(ctx, key)
				case "select":
					result <- acpAgent.SetSessionConfigSelectOption(ctx, key, "model", "model-2")
				case "boolean":
					result <- acpAgent.SetSessionConfigBooleanOption(ctx, key, "read_only", true)
				}
			}()
			select {
			case err := <-result:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(time.Second):
				t.Fatal("public session operation did not interrupt its blocked write")
			}
			requireProcessDone(t, binding.process)
			require.Nil(t, acpAgent.connections.currentProcess())
			require.True(t, binding.retired.Load())
			require.True(t, other.retired.Load())
			require.Nil(t, acpAgent.sessions.lookup(key))
			require.Nil(t, acpAgent.sessions.lookup(otherKey))
			require.Nil(t, acpAgent.sessions.lookupByID(binding.id))
			require.Nil(t, acpAgent.sessions.lookupByID(other.id))
			require.Equal(t, state, loadSessionState(t, service, invocation.Session))
			require.Equal(t, otherState, loadSessionState(t, service, otherInvocation.Session))
			select {
			case <-binding.promptGate:
				binding.releasePrompt()
			default:
				t.Fatal("public session operation did not release its session gate")
			}

			recovered, err := acpAgent.acquireSession(integrationContext(t), invocation)
			require.NoError(t, err)
			require.NotSame(t, binding.process, recovered.process)
			require.Equal(t, binding.id, recovered.id)
			otherRecovered, err := acpAgent.acquireSession(integrationContext(t), otherInvocation)
			require.NoError(t, err)
			require.Same(t, recovered.process, otherRecovered.process)
			require.Equal(t, other.id, otherRecovered.id)
			selectOptions, ok := acpAgent.SessionConfigSelectOptions(key)
			require.True(t, ok)
			require.Equal(t, "model-1", selectOptions[0].CurrentValue)
		})
	}
}

func TestCloseSessionHonorsContextWhileWaitingForPrompt(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "close-wait",
	}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	require.NoError(t, binding.acquirePrompt(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = acpAgent.CloseSession(ctx, key)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, acpAgent.sessions.byKey, 1)
	binding.releasePrompt()
}

func TestAcquireSessionConcurrentSameKeyCreatesOneACPSession(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "shared",
	})

	const callers = 8
	bindings := make([]*acpSession, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			bindings[index], errs[index] = acpAgent.acquireSession(
				context.Background(),
				invocation,
			)
		}(i)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent session acquisition did not finish")
	}
	for i, err := range errs {
		require.NoError(t, err)
		require.Same(t, bindings[0], bindings[i])
	}
	require.Equal(t, acpsdk.SessionId("helper-session-1"), bindings[0].id)
	require.Len(t, acpAgent.sessions.byKey, 1)
}

func TestSessionFlightKeyDistinguishesEmbeddedNUL(t *testing.T) {
	t.Parallel()

	first := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session\x00suffix",
	}
	second := session.Key{
		AppName:   "app",
		UserID:    "user\x00session",
		SessionID: "suffix",
	}

	require.NotEqual(t, sessionFlightKey(first, 1), sessionFlightKey(second, 1))
	require.NotEqual(t, sessionFlightKey(first, 1), sessionFlightKey(first, 2))
}

func TestAcquiredSessionFromResultRejectsDifferentSessionInstance(t *testing.T) {
	t.Parallel()

	createdAt := time.Now()
	binding := &acpSession{
		key: session.Key{
			AppName:   "app",
			UserID:    "user",
			SessionID: "session",
		},
		createdAt: createdAt,
	}
	target := &session.Session{
		AppName:   binding.key.AppName,
		UserID:    binding.key.UserID,
		ID:        binding.key.SessionID,
		CreatedAt: createdAt.Add(time.Second),
	}

	acquired, err := acquiredSessionFromResult(binding, target)
	require.Nil(t, acquired)
	require.ErrorIs(t, err, ErrSessionInstanceChanged)
}

func TestAcquireSessionPersistenceFailureClosesNewACPSession(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"close_error",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	underlying := inmemory.NewSessionService()
	persistErr := errors.New("persist failed")
	service := &failingSessionStateService{
		Service: underlying,
		err:     persistErr,
	}
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	})

	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.Nil(t, binding)
	require.ErrorIs(t, err, persistErr)
	require.ErrorContains(t, err, "session close called")
	require.Len(t, acpAgent.sessions.byKey, 0)

	stateKeys := newACPSessionStateKeys("acp-helper")
	_, ok := invocation.Session.GetState(stateKeys.sessionID)
	require.False(t, ok)
}

func TestAcquireSessionTimeoutAllowsFreshAttempt(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"session_new_hang_once",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithSessionAcquireTimeout(100*time.Millisecond),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session-acquire-timeout",
	})

	started := time.Now()
	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.Nil(t, binding)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(started), time.Second)

	binding, err = acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	require.NotNil(t, binding)
	require.Equal(t, acpsdk.SessionId("helper-session-1"), binding.id)
}

func TestAcquireSessionDoesNotPublishAfterDeadlineDuringMetadataObservation(t *testing.T) {
	t.Parallel()

	observerStarted := make(chan struct{})
	acpAgent := newHelperAgentWithOptions(
		t,
		"load_success",
		io.Discard,
		false,
		WithEnv("ACP_HELPER_ECHO_META=1"),
		WithSessionAcquireTimeout(50*time.Millisecond),
		WithMetaProviderFunc(func(
			context.Context,
			MetaRequest,
		) (map[string]any, error) {
			return map[string]any{"trace": "late-load-success"}, nil
		}),
		WithMetaObserverFunc(func(ctx context.Context, meta InboundMeta) {
			if meta.Operation != MetaOperationSessionLoad ||
				meta.Source != MetaSourceResponse {
				return
			}
			close(observerStarted)
			<-ctx.Done()
		}),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "late-load-success",
	}
	invocation := newSessionInvocation(t, service, key)
	setPersistedSessionState(t, acpAgent, invocation.Session, "remote-session")

	result := make(chan struct {
		binding *acpSession
		err     error
	}, 1)
	go func() {
		binding, err := acpAgent.acquireSession(context.Background(), invocation)
		result <- struct {
			binding *acpSession
			err     error
		}{binding: binding, err: err}
	}()
	select {
	case <-observerStarted:
	case <-time.After(time.Second):
		t.Fatal("load response observer was not reached")
	}

	select {
	case got := <-result:
		require.Nil(t, got.binding)
		require.ErrorIs(t, got.err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("session acquisition did not stop after the deadline")
	}
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.Equal(
		t,
		"remote-session",
		string(loadSessionState(t, service, invocation.Session)[newACPSessionStateKeys(acpAgent.config.Name).sessionID]),
	)
}

func TestAcquireSessionDoesNotPublishBindingAfterProcessRetirement(t *testing.T) {
	t.Parallel()

	responseObserved := make(chan struct{})
	releaseObserver := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseObserver)
		})
	}
	t.Cleanup(release)

	acpAgent := newHelperAgentWithConfig(
		t,
		"load_success",
		io.Discard,
		false,
		func(config *processConfig) {
			config.Env = append(config.Env, "ACP_HELPER_ECHO_META=1")
		},
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithMetaProviderFunc(func(
			_ context.Context,
			request MetaRequest,
		) (map[string]any, error) {
			return map[string]any{"operation": string(request.Operation)}, nil
		}),
		WithMetaObserverFunc(func(_ context.Context, meta InboundMeta) {
			if meta.Operation != MetaOperationSessionLoad ||
				meta.Source != MetaSourceResponse {
				return
			}
			close(responseObserved)
			<-releaseObserver
		}),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "retired-before-publish",
	}
	invocation := newSessionInvocation(t, service, key)
	setPersistedSessionState(t, acpAgent, invocation.Session, "remote-session")

	result := make(chan error, 1)
	go func() {
		binding, err := acpAgent.acquireSession(context.Background(), invocation)
		if binding != nil {
			result <- errors.New("acquired an ACP binding from a retired process")
			return
		}
		result <- err
	}()
	select {
	case <-responseObserved:
	case <-time.After(time.Second):
		t.Fatal("load response observer was not reached")
	}

	process := acpAgent.connections.currentProcess()
	require.NotNil(t, process)
	acpAgent.retireSessionProcess(process, errProcessDone)
	release()

	select {
	case err := <-result:
		require.ErrorIs(t, err, errProcessDone)
	case <-time.After(time.Second):
		t.Fatal("session acquisition did not stop after process retirement")
	}
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.Nil(t, acpAgent.sessions.lookupByID("remote-session"))
}

func TestAcquireSessionRollsBackPersistenceAfterProcessRetirement(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	base := inmemory.NewSessionService()
	service := &blockingSessionStateService{
		Service: base,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "retired-during-persistence",
	}
	invocation := newSessionInvocation(t, service, key)

	result := make(chan error, 1)
	go func() {
		binding, err := acpAgent.acquireSession(context.Background(), invocation)
		if binding != nil {
			result <- errors.New("acquired an ACP binding from a retired process")
			return
		}
		result <- err
	}()
	select {
	case <-service.started:
	case <-time.After(time.Second):
		t.Fatal("session state persistence did not start")
	}

	process := acpAgent.connections.currentProcess()
	require.NotNil(t, process)
	acpAgent.retireSessionProcess(process, errProcessDone)
	close(service.release)

	select {
	case err := <-result:
		require.ErrorIs(t, err, errProcessDone)
	case <-time.After(time.Second):
		t.Fatal("session acquisition did not stop after process retirement")
	}
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.Nil(t, acpAgent.sessions.lookupByID("helper-session-1"))

	stateKeys := newACPSessionStateKeys(acpAgent.config.Name)
	persisted := loadSessionState(t, base, invocation.Session)
	require.Empty(t, persisted[stateKeys.sessionID])
	require.Empty(t, persisted[stateKeys.launchFingerprint])
	require.Empty(t, persisted[stateKeys.agentVersion])
	value, ok := invocation.Session.GetState(stateKeys.sessionID)
	require.False(t, ok)
	require.Nil(t, value)
}

func TestCloseACPSessionTimeoutRetiresBlockedProcess(t *testing.T) {
	t.Parallel()

	stdin := newBlockingWriteCloser()
	peerInput, peerOutput := io.Pipe()
	t.Cleanup(func() {
		_ = peerOutput.Close()
	})
	process := &processConnection{
		stdin: stdin,
		connection: acpsdk.NewClientSideConnection(
			&protocolClient{},
			stdin,
			peerInput,
		),
		ctx:    context.Background(),
		cancel: func() {},
		done:   make(chan struct{}),
		agentDescriptor: acpAgentDescriptor{
			agentCapabilities: acpsdk.AgentCapabilities{
				SessionCapabilities: acpsdk.SessionCapabilities{
					Close: &acpsdk.SessionCloseCapabilities{},
				},
			},
		},
	}
	manager := &connectionManager{
		closeTimeout: 50 * time.Millisecond,
		current:      process,
	}
	acpAgent := &ACPAgent{
		config:      processConfig{Name: "test-agent"},
		sessions:    newACPSessionStore(),
		connections: manager,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- acpAgent.closeACPSessionWithTimeout(
			context.Background(),
			metaCall{},
			process,
			"session-1",
		)
	}()
	select {
	case <-stdin.started:
	case <-time.After(time.Second):
		t.Fatal("session close write did not start")
	}
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("session close cleanup did not honor timeout")
	}

	manager.mu.Lock()
	require.Nil(t, manager.current)
	manager.mu.Unlock()
	select {
	case <-stdin.closed:
	default:
		t.Fatal("blocked stdin was not closed during process retirement")
	}
}

func TestComputeLaunchFingerprintIncludesEffectiveEnvValues(t *testing.T) {
	t.Parallel()

	base := processConfig{
		Name:          "acp-test",
		Command:       "agent",
		WorkDirPrefix: t.TempDir(),
	}
	base.Args = []string{"--mode", "acp"}
	base.Env = []string{"TOKEN=secret", "MODE=test"}
	first, err := computeLaunchFingerprint(base)
	require.NoError(t, err)
	require.NotContains(t, first, "secret")

	changedValues := base
	changedValues.Env = []string{"MODE=changed", "TOKEN=also-secret"}
	second, err := computeLaunchFingerprint(changedValues)
	require.NoError(t, err)
	require.NotEqual(t, first, second)

	reordered := base
	reordered.Env = []string{"MODE=test", "TOKEN=secret"}
	reorderedFingerprint, err := computeLaunchFingerprint(reordered)
	require.NoError(t, err)
	require.Equal(t, first, reorderedFingerprint)

	duplicateChanged := base
	duplicateChanged.Env = []string{"TOKEN=old", "TOKEN=new", "MODE=test"}
	fifth, err := computeLaunchFingerprint(duplicateChanged)
	require.NoError(t, err)
	require.NotEqual(t, first, fifth)

	duplicateEffectiveSame := base
	duplicateEffectiveSame.Env = []string{"TOKEN=old", "TOKEN=secret", "MODE=test"}
	sixth, err := computeLaunchFingerprint(duplicateEffectiveSame)
	require.NoError(t, err)
	require.Equal(t, first, sixth)

	differentEnvName := base
	differentEnvName.Env = []string{"TOKEN=secret", "REGION=test"}
	third, err := computeLaunchFingerprint(differentEnvName)
	require.NoError(t, err)
	require.NotEqual(t, first, third)

	differentArgs := base
	differentArgs.Args = []string{"--mode", "different"}
	fourth, err := computeLaunchFingerprint(differentArgs)
	require.NoError(t, err)
	require.NotEqual(t, first, fourth)
}

type blockingWriteCloser struct {
	startedOnce sync.Once
	closedOnce  sync.Once
	started     chan struct{}
	closed      chan struct{}
}

func newBlockingWriteCloser() *blockingWriteCloser {
	return &blockingWriteCloser{
		started: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (w *blockingWriteCloser) Write([]byte) (int, error) {
	w.startedOnce.Do(func() {
		close(w.started)
	})
	<-w.closed
	return 0, io.ErrClosedPipe
}

func (w *blockingWriteCloser) Close() error {
	w.closedOnce.Do(func() {
		close(w.closed)
	})
	return nil
}

func TestACPSessionPromptGateSerializesOnlyMatchingSession(t *testing.T) {
	t.Parallel()

	first := newGatedACPSession()
	second := newGatedACPSession()
	require.NoError(t, first.acquirePrompt(context.Background()))

	blockedCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, first.acquirePrompt(blockedCtx), context.DeadlineExceeded)

	otherCtx, otherCancel := context.WithTimeout(context.Background(), time.Second)
	defer otherCancel()
	require.NoError(t, second.acquirePrompt(otherCtx))
	second.releasePrompt()

	first.releasePrompt()
	reacquiredCtx, reacquiredCancel := context.WithTimeout(
		context.Background(),
		time.Second,
	)
	defer reacquiredCancel()
	require.NoError(t, first.acquirePrompt(reacquiredCtx))
	first.releasePrompt()
}

func TestAcquireSessionRestoresWithResumeWhenSupported(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(t, "resume_success", io.Discard, false)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "resume-session",
	})
	persistedID := acpsdk.SessionId("persisted-session")
	setPersistedSessionState(t, acpAgent, invocation.Session, persistedID)

	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	require.Equal(t, persistedID, binding.id)
}

func TestAcquireSessionRestoresWithLoadWhenResumeUnsupported(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "load-session",
	})
	persistedID := acpsdk.SessionId("persisted-session")
	setPersistedSessionState(t, acpAgent, invocation.Session, persistedID)

	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	require.Equal(t, persistedID, binding.id)
}

func TestAcquireSessionPrefersResumeWhenBothCapabilitiesExist(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(t, "resume_both_success", io.Discard, false)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "resume-both",
	})
	persistedID := acpsdk.SessionId("persisted-session")
	setPersistedSessionState(t, acpAgent, invocation.Session, persistedID)

	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.NoError(t, err)
	require.Equal(t, persistedID, binding.id)
}

func TestAcquireSessionProviderUnknownDoesNotClearPersistedState(t *testing.T) {
	t.Parallel()

	providerErr := &acpsdk.RequestError{
		Code:    -32002,
		Message: "provider resource not found",
	}
	acpAgent := newHelperAgentWithOptions(
		t,
		"resume_success",
		io.Discard,
		false,
		WithMetaProviderFunc(func(
			_ context.Context,
			request MetaRequest,
		) (map[string]any, error) {
			if request.Operation == MetaOperationSessionResume &&
				request.Target == MetaTargetRequest {
				return nil, providerErr
			}
			return nil, nil
		}),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "provider-unknown",
	})
	persistedID := acpsdk.SessionId("persisted-session")
	setPersistedSessionState(t, acpAgent, invocation.Session, persistedID)

	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.Nil(t, binding)
	require.ErrorIs(t, err, providerErr)
	keys := newACPSessionStateKeys("acp-helper")
	raw, ok := invocation.Session.GetState(keys.sessionID)
	require.True(t, ok)
	require.Equal(t, string(persistedID), string(raw))
	require.Empty(t, acpAgent.sessions.byKey)
}

func TestAcquireSessionProviderAuthCodeDoesNotTriggerAuthentication(t *testing.T) {
	t.Parallel()

	providerErr := &acpsdk.RequestError{
		Code:    -32000,
		Message: "provider authentication required",
	}
	var selectorCalls atomic.Int32
	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(func(
			context.Context,
			AuthChallenge,
		) (AuthSelection, error) {
			selectorCalls.Add(1)
			return AuthSelection{MethodID: "agent-login"}, nil
		}),
		WithMetaProviderFunc(func(
			_ context.Context,
			request MetaRequest,
		) (map[string]any, error) {
			if request.Operation == MetaOperationSessionNew &&
				request.Target == MetaTargetRequest {
				return nil, providerErr
			}
			return nil, nil
		}),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "provider-auth-code",
	})

	binding, err := acpAgent.acquireSession(context.Background(), invocation)
	require.Nil(t, binding)
	require.ErrorIs(t, err, providerErr)
	require.Equal(t, int32(0), selectorCalls.Load())
}

func TestAcquireSessionRecreatesSameKeyForNewSessionGeneration(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "recreated",
	}
	firstInvocation := newSessionInvocation(t, service, key)
	first, err := acpAgent.acquireSession(context.Background(), firstInvocation)
	require.NoError(t, err)

	recreated := session.NewSession(
		key.AppName,
		key.UserID,
		key.SessionID,
		session.WithSessionCreatedAt(firstInvocation.Session.CreatedAt.Add(time.Second)),
	)
	secondInvocation := &agent.Invocation{
		Session:        recreated,
		SessionService: service,
	}
	second, err := acpAgent.acquireSession(context.Background(), secondInvocation)
	require.NoError(t, err)
	require.NotEqual(t, first.id, second.id)
	require.Equal(t, acpsdk.SessionId("helper-session-2"), second.id)
	require.Len(t, acpAgent.sessions.byKey, 1)
	require.True(t, first.retired.Load())
	require.ErrorIs(t, first.acquirePrompt(context.Background()), errSessionRetired)

	stale, err := acpAgent.acquirePromptSession(
		context.Background(),
		firstInvocation,
		first,
	)
	require.Nil(t, stale)
	require.ErrorIs(t, err, ErrSessionInstanceChanged)
	require.Same(t, second, acpAgent.sessions.lookup(key))
}

func TestAcquireSessionReplacementWaitsForActivePrompt(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "replace-active-prompt",
	}
	firstInvocation := newSessionInvocation(t, service, key)
	first, err := acpAgent.acquireSession(context.Background(), firstInvocation)
	require.NoError(t, err)
	require.NoError(t, first.acquirePrompt(context.Background()))

	recreated := session.NewSession(
		key.AppName,
		key.UserID,
		key.SessionID,
		session.WithSessionCreatedAt(firstInvocation.Session.CreatedAt.Add(time.Second)),
	)
	secondInvocation := &agent.Invocation{
		Session:        recreated,
		SessionService: service,
	}
	type acquireResult struct {
		binding *acpSession
		err     error
	}
	result := make(chan acquireResult, 1)
	go func() {
		binding, acquireErr := acpAgent.acquireSession(
			context.Background(),
			secondInvocation,
		)
		result <- acquireResult{binding: binding, err: acquireErr}
	}()

	require.Eventually(t, first.retired.Load, time.Second, 10*time.Millisecond)
	select {
	case got := <-result:
		t.Fatalf("replacement completed before active prompt ended: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	first.releasePrompt()

	got := <-result
	require.NoError(t, got.err)
	require.NotNil(t, got.binding)
	require.NotSame(t, first, got.binding)
	require.Same(t, got.binding, acpAgent.sessions.lookup(key))
}

func TestAcquireSessionTTLReplacementAttemptsOldSessionClose(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"close_error",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "close-old",
	}
	firstInvocation := newSessionInvocation(t, service, key)
	_, err := acpAgent.acquireSession(context.Background(), firstInvocation)
	require.NoError(t, err)

	recreated, err := service.CreateSession(
		context.Background(),
		key,
		nil,
	)
	require.NoError(t, err)
	secondInvocation := &agent.Invocation{
		Session:        recreated,
		SessionService: service,
	}
	binding, err := acpAgent.acquireSession(context.Background(), secondInvocation)
	require.Nil(t, binding)
	require.ErrorContains(t, err, "session close called")

	binding, err = acpAgent.acquireSession(context.Background(), secondInvocation)
	require.NoError(t, err)
	require.NotNil(t, binding)
	require.Equal(t, acpsdk.SessionId("helper-session-2"), binding.id)
	require.Same(t, binding, acpAgent.sessions.lookup(key))
}

func TestAcquireSessionRejectsInvalidInvocationState(t *testing.T) {
	t.Parallel()

	acpAgent := &ACPAgent{
		config:      processConfig{Name: "test-agent"},
		connections: &connectionManager{},
	}
	service := inmemory.NewSessionService()
	validInvocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	})

	tests := []struct {
		name       string
		ctx        context.Context
		invocation *agent.Invocation
		want       string
	}{
		{
			name: "nil invocation",
			ctx:  context.Background(),
			want: "invocation is nil",
		},
		{
			name: "nil framework session",
			ctx:  context.Background(),
			invocation: &agent.Invocation{
				SessionService: service,
			},
			want: "invocation session is nil",
		},
		{
			name: "nil session service",
			ctx:  context.Background(),
			invocation: &agent.Invocation{
				Session: &session.Session{
					AppName: "app",
					UserID:  "user",
					ID:      "session",
				},
			},
			want: "session service is required",
		},
		{
			name: "invalid session key",
			ctx:  context.Background(),
			invocation: &agent.Invocation{
				Session:        &session.Session{},
				SessionService: service,
			},
			want: "invalid session key",
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			binding, err := acpAgent.acquireSession(test.ctx, test.invocation)
			require.Nil(t, binding)
			require.ErrorContains(t, err, test.want)
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	binding, err := acpAgent.acquireSession(ctx, validInvocation)
	require.Nil(t, binding)
	require.ErrorIs(t, err, context.Canceled)
}

func TestACPSessionStoreReplacementAndRetirement(t *testing.T) {
	t.Parallel()

	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	}
	process := &processConnection{generation: 1}
	otherProcess := &processConnection{generation: 2}
	store := newACPSessionStore()
	first := &acpSession{
		key:       key,
		id:        "session-1",
		process:   process,
		createdAt: time.Now(),
	}
	second := &acpSession{
		key:       key,
		id:        "session-2",
		process:   process,
		createdAt: first.createdAt.Add(time.Second),
	}

	store.remove(key, nil)
	store.put(nil)
	store.put(first)
	require.Same(t, first, store.lookup(key))
	require.Same(t, first, store.lookupByID(first.id))
	require.Same(t, first, store.lookupByIDForProcess(first.id, process))
	require.Nil(t, store.lookupByIDForProcess(first.id, otherProcess))
	require.True(t, store.isCurrent(first))

	store.put(second)
	require.True(t, first.retired.Load())
	require.Same(t, second, store.lookup(key))
	require.Nil(t, store.lookupByID(first.id))
	require.Same(t, second, store.lookupByID(second.id))
	require.False(t, store.isCurrent(first))
	require.True(t, store.isCurrent(second))

	store.retireProcess(otherProcess)
	require.Same(t, second, store.lookup(key))
	store.retireProcess(process)
	require.True(t, second.retired.Load())
	require.Nil(t, store.lookup(key))
	require.Nil(t, store.lookupByID(second.id))

	var nilStore *acpSessionStore
	nilStore.remove(key, second)
	require.False(t, nilStore.isCurrent(second))
	require.False(t, store.isCurrent(nil))
}

func TestACPSessionInstancePredicates(t *testing.T) {
	t.Parallel()

	now := time.Now()
	require.False(t, sameACPSession(nil, &session.Session{}))
	require.False(t, sameACPSession(&acpSession{}, nil))
	require.True(t, sameACPSession(&acpSession{}, &session.Session{}))
	require.False(t, sameACPSession(
		&acpSession{createdAt: now},
		&session.Session{},
	))
	require.False(t, sameACPSession(
		&acpSession{},
		&session.Session{CreatedAt: now},
	))
	require.True(t, sameACPSession(
		&acpSession{createdAt: now},
		&session.Session{CreatedAt: now},
	))

	require.False(t, bindingCreatedAfterSession(nil, &session.Session{}))
	require.False(t, bindingCreatedAfterSession(&acpSession{}, nil))
	require.False(t, bindingCreatedAfterSession(&acpSession{}, &session.Session{}))
	require.True(t, bindingCreatedAfterSession(
		&acpSession{createdAt: now},
		&session.Session{},
	))
	require.True(t, bindingCreatedAfterSession(
		&acpSession{createdAt: now},
		&session.Session{CreatedAt: now.Add(-time.Second)},
	))
	require.False(t, bindingCreatedAfterSession(
		&acpSession{createdAt: now},
		&session.Session{CreatedAt: now},
	))
}

func TestACPSessionPromptGateLifecycle(t *testing.T) {
	t.Parallel()

	var nilSession *acpSession
	require.ErrorContains(
		t,
		nilSession.acquirePrompt(context.Background()),
		"prompt gate is unavailable",
	)
	require.ErrorContains(
		t,
		(&acpSession{}).acquirePrompt(context.Background()),
		"prompt gate is unavailable",
	)
	nilSession.releasePrompt()
	(&acpSession{}).releasePrompt()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	blocked := &acpSession{
		promptGate: make(chan struct{}, 1),
	}
	require.ErrorIs(
		t,
		blocked.acquirePrompt(canceledCtx),
		context.Canceled,
	)

	retired := newGatedACPSession()
	retired.retire()
	require.ErrorIs(
		t,
		retired.acquirePrompt(context.Background()),
		errSessionRetired,
	)
	retired.retired.Store(false)
	require.NoError(t, retired.acquirePrompt(context.Background()))
	retired.releasePrompt()
}

func TestCloseACPSessionWithoutProcessOrCloseCapability(t *testing.T) {
	t.Parallel()

	err := closeACPSession(
		context.Background(),
		nil,
		nil,
		"session-1",
		metaCall{},
	)
	require.ErrorContains(t, err, "ACP process is unavailable")

	process := &processConnection{
		connection: &acpsdk.ClientSideConnection{},
	}
	err = closeACPSession(
		context.Background(),
		nil,
		process,
		"session-1",
		metaCall{},
	)
	require.ErrorIs(t, err, errSessionCloseUnsupported)

	acpAgent := &ACPAgent{
		config:   processConfig{Name: "test-agent"},
		sessions: newACPSessionStore(),
	}
	require.NoError(t, acpAgent.closeReplacedSession(
		context.Background(),
		process,
		nil,
		metaCall{},
	))
	require.NoError(t, acpAgent.closeReplacedSession(
		context.Background(),
		process,
		&acpSession{process: &processConnection{}},
		metaCall{},
	))

	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	}
	old := newGatedACPSession()
	old.key = key
	old.id = "session-1"
	old.process = process
	acpAgent.sessions.put(old)
	require.NoError(t, acpAgent.retireReplacedSession(
		context.Background(),
		process,
		old,
		metaCall{},
	))
	require.True(t, old.retired.Load())
	require.Nil(t, acpAgent.sessions.lookup(key))
	require.NoError(t, acpAgent.retireReplacedSession(
		context.Background(),
		process,
		nil,
		metaCall{},
	))
}

func newSessionInvocation(
	t *testing.T,
	service session.Service,
	key session.Key,
) *agent.Invocation {
	t.Helper()
	sess, err := service.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)
	return &agent.Invocation{
		Session:        sess,
		SessionService: service,
	}
}

func setPersistedSessionState(
	t *testing.T,
	acpAgent *ACPAgent,
	target *session.Session,
	sessionID acpsdk.SessionId,
) {
	t.Helper()
	keys := newACPSessionStateKeys(acpAgent.config.Name)
	target.SetState(keys.sessionID, []byte(sessionID))
	target.SetState(keys.launchFingerprint, []byte(acpAgent.launchFingerprint))
	target.SetState(keys.agentVersion, []byte("1.2.3"))
	workspace, err := acpAgent.resolveSessionWorkspace(context.Background(), session.Key{
		AppName: target.AppName, UserID: target.UserID, SessionID: target.ID,
	})
	require.NoError(t, err)
	target.SetState(keys.workspaceID, []byte(workspace.ID))
	target.SetState(keys.workspaceWorkDir, []byte(workspace.WorkDir))
}

func newGatedACPSession() *acpSession {
	session := &acpSession{
		promptGate: make(chan struct{}, 1),
	}
	session.promptGate <- struct{}{}
	return session
}

func loadSessionState(
	t *testing.T,
	service session.Service,
	sess *session.Session,
) session.StateMap {
	t.Helper()
	stored, err := service.GetSession(context.Background(), session.Key{
		AppName:   sess.AppName,
		UserID:    sess.UserID,
		SessionID: sess.ID,
	})
	require.NoError(t, err)
	return stored.State
}

type failingSessionStateService struct {
	session.Service
	err error
}

func (s *failingSessionStateService) UpdateSessionState(
	context.Context,
	session.Key,
	session.StateMap,
) error {
	return s.err
}

type blockingSessionStateService struct {
	session.Service
	started chan struct{}
	release chan struct{}
	blocked atomic.Bool
}

type recordingSessionStateService struct {
	session.Service
	mu      sync.Mutex
	updates []session.StateMap
}

func (s *recordingSessionStateService) UpdateSessionState(
	ctx context.Context,
	key session.Key,
	state session.StateMap,
) error {
	copied := make(session.StateMap, len(state))
	for stateKey, value := range state {
		if value != nil {
			value = append([]byte(nil), value...)
		}
		copied[stateKey] = value
	}
	s.mu.Lock()
	s.updates = append(s.updates, copied)
	s.mu.Unlock()
	return s.Service.UpdateSessionState(ctx, key, state)
}

func (s *recordingSessionStateService) sessionIDUpdates(stateKey string) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	updates := make([][]byte, 0, len(s.updates))
	for _, update := range s.updates {
		value := update[stateKey]
		if value != nil {
			value = append([]byte(nil), value...)
		}
		updates = append(updates, value)
	}
	return updates
}

func (s *blockingSessionStateService) UpdateSessionState(
	ctx context.Context,
	key session.Key,
	state session.StateMap,
) error {
	if s.blocked.CompareAndSwap(false, true) {
		close(s.started)
		<-s.release
	}
	return s.Service.UpdateSessionState(ctx, key, state)
}
