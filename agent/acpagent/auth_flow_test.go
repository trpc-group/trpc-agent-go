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
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"
)

func TestAuthenticationRequiredErrorClassification(t *testing.T) {
	t.Parallel()

	requestErr := acpsdk.NewAuthRequired(helperAuthData())
	providerWrapped := fmt.Errorf("provider: %w", requestErr)
	_, ok := authenticationRequiredError(
		string(sessionAcquisitionNew),
		helperInitializeResponse().AuthMethods,
		providerWrapped,
	)
	require.False(t, ok)

	wrapped := &sessionRPCError{
		Operation: sessionAcquisitionNew,
		Err:       fmt.Errorf("session/new: %w", requestErr),
	}
	required, ok := authenticationRequiredError(
		string(sessionAcquisitionNew),
		helperInitializeResponse().AuthMethods,
		wrapped,
	)
	require.True(t, ok)
	require.Equal(t, "session/new", required.Operation)
	require.Equal(t, helperAuthData(), required.Data)
	require.Len(t, required.Methods, 2)
	require.Equal(t, AuthMethodTypeAgent, required.Methods[0].Type)
	require.Equal(t, AuthMethodTypeTerminal, required.Methods[1].Type)

	var typed *AuthRequiredError
	require.ErrorAs(t, required, &typed)
	require.ErrorContains(t, typed, "session/new")
	require.ErrorIs(t, typed, requestErr)

	wrongCode := &acpsdk.RequestError{
		Code:    -32001,
		Message: "Authentication required",
	}
	_, ok = authenticationRequiredError(
		string(sessionAcquisitionNew),
		helperInitializeResponse().AuthMethods,
		&sessionRPCError{
			Operation: sessionAcquisitionNew,
			Err:       wrongCode,
		},
	)
	require.False(t, ok)
}

func TestWithSessionAuthenticationOnlyAcceptsSessionAcquisition(t *testing.T) {
	t.Parallel()

	manager := &connectionManager{}
	process := &processConnection{}
	called := false
	err := manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionOperation("session/prompt"),
		func(context.Context) error {
			called = true
			return nil
		},
	)
	require.ErrorIs(t, err, errSessionAuthOperation)
	require.False(t, called)
}

func TestWithSessionAuthenticationPassesThroughWhenNotRequired(t *testing.T) {
	t.Parallel()

	manager := &connectionManager{}
	process := &processConnection{}
	calls := 0
	err := manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionNew,
		func(context.Context) error {
			calls++
			return nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	operationErr := errors.New("operation failed")
	err = manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionLoad,
		func(context.Context) error {
			return operationErr
		},
	)
	require.ErrorIs(t, err, operationErr)
}

func TestWithSessionAuthenticationReturnsRequiredWithoutHandler(t *testing.T) {
	t.Parallel()

	manager := &connectionManager{}
	process := &processConnection{
		agentDescriptor: acpAgentDescriptor{
			authMethods: helperInitializeResponse().AuthMethods,
		},
	}
	err := manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionNew,
		func(context.Context) error {
			return &sessionRPCError{
				Operation: sessionAcquisitionNew,
				Err:       acpsdk.NewAuthRequired(helperAuthData()),
			}
		},
	)
	var required *AuthRequiredError
	require.ErrorAs(t, err, &required)
	require.Equal(t, helperAuthData(), required.Data)
}

func TestWithSessionAuthenticationRequiresAdvertisedMethods(t *testing.T) {
	t.Parallel()

	handlerCalled := false
	manager := &connectionManager{
		authSelector: AuthMethodSelectorFunc(func(
			context.Context,
			AuthChallenge,
		) (AuthSelection, error) {
			handlerCalled = true
			return AuthSelection{MethodID: "agent-login"}, nil
		}),
	}
	process := &processConnection{}
	err := manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionResume,
		func(context.Context) error {
			return &sessionRPCError{
				Operation: sessionAcquisitionResume,
				Err:       acpsdk.NewAuthRequired(nil),
			}
		},
	)
	require.ErrorIs(t, err, errNoAdvertisedAuthMethods)
	var required *AuthRequiredError
	require.ErrorAs(t, err, &required)
	require.False(t, handlerCalled)
}

func TestPerformAgentAuthenticationValidatesSelection(t *testing.T) {
	t.Parallel()

	methods := advertisedAuthMethods(helperInitializeResponse().AuthMethods)
	tests := []struct {
		name      string
		selection AuthSelection
		wantErr   error
	}{
		{
			name:    "empty method ID",
			wantErr: errAuthMethodRequired,
		},
		{
			name:      "unknown method",
			selection: AuthSelection{MethodID: "missing"},
			wantErr:   errAuthMethodNotFound,
		},
		{
			name:      "terminal method",
			selection: AuthSelection{MethodID: "terminal-login"},
			wantErr:   errTerminalAuthHandler,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			manager := &connectionManager{
				authSelector: AuthMethodSelectorFunc(func(
					context.Context,
					AuthChallenge,
				) (AuthSelection, error) {
					return test.selection, nil
				}),
			}
			err := manager.performAgentAuthentication(
				context.Background(),
				&processConnection{},
				AuthChallenge{
					Methods: methods,
				},
			)
			require.ErrorIs(t, err, test.wantErr)
		})
	}
}

func TestWithSessionAuthenticationTerminalHandlerRetries(t *testing.T) {
	t.Parallel()

	var terminalRequest TerminalAuthRequest
	manager := &connectionManager{
		config: processConfig{
			Command: "agent",
			Args:    []string{"--acp"},
			Env:     []string{"AUTH_MODE=base", "BASE_ONLY=value"},
			WorkDir: "/tmp/agent-work",
		},
		authSelector: AuthMethodSelectorFunc(func(
			context.Context,
			AuthChallenge,
		) (AuthSelection, error) {
			return AuthSelection{
				MethodID: "terminal-login",
				Meta:     map[string]any{"selected": "yes"},
			}, nil
		}),
		terminalAuthHandler: terminalAuthHandlerFunc(func(
			_ context.Context,
			request TerminalAuthRequest,
		) error {
			terminalRequest = request
			return nil
		}),
	}
	process := &processConnection{
		ctx: context.Background(),
		agentDescriptor: acpAgentDescriptor{
			authMethods: []acpsdk.AuthMethod{
				{
					Terminal: &acpsdk.AuthMethodTerminalInline{
						Id:   "terminal-login",
						Name: "Terminal login",
						Type: "terminal",
						Args: []string{"login"},
						Env:  map[string]any{"AUTH_MODE": "terminal"},
						Meta: map[string]any{"method": "terminal"},
					},
				},
			},
		},
	}
	calls := 0
	err := manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionNew,
		func(context.Context) error {
			calls++
			if calls == 1 {
				return &sessionRPCError{
					Operation: sessionAcquisitionNew,
					Err:       acpsdk.NewAuthRequired(helperAuthData()),
				}
			}
			return nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, "agent", terminalRequest.Command)
	require.Equal(t, []string{"--acp", "login"}, terminalRequest.Args)
	require.Equal(t, "/tmp/agent-work", terminalRequest.WorkDir)
	require.Contains(t, terminalRequest.Env, "AUTH_MODE=terminal")
	require.Contains(t, terminalRequest.Env, "BASE_ONLY=value")
	require.Equal(t, AuthMethodTypeTerminal, terminalRequest.Method.Type)
	require.Equal(t, map[string]any{
		"method":   "terminal",
		"selected": "yes",
	}, terminalRequest.Meta)
}

func TestWithSessionAuthenticationTerminalHandlerErrorStopsRetry(t *testing.T) {
	t.Parallel()

	handlerErr := errors.New("terminal login failed")
	manager := &connectionManager{
		authSelector: AuthMethodSelectorFunc(func(
			context.Context,
			AuthChallenge,
		) (AuthSelection, error) {
			return AuthSelection{MethodID: "terminal-login"}, nil
		}),
		terminalAuthHandler: terminalAuthHandlerFunc(func(
			context.Context,
			TerminalAuthRequest,
		) error {
			return handlerErr
		}),
	}
	process := &processConnection{
		ctx: context.Background(),
		agentDescriptor: acpAgentDescriptor{
			authMethods: helperInitializeResponse().AuthMethods,
		},
	}
	calls := 0
	err := manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionNew,
		func(context.Context) error {
			calls++
			return &sessionRPCError{
				Operation: sessionAcquisitionNew,
				Err:       acpsdk.NewAuthRequired(helperAuthData()),
			}
		},
	)
	require.ErrorIs(t, err, handlerErr)
	require.Equal(t, 1, calls)
}

func TestWithSessionAuthenticationSelectorErrorDoesNotRetry(t *testing.T) {
	t.Parallel()

	handlerErr := errors.New("selection failed")
	manager := &connectionManager{
		authSelector: AuthMethodSelectorFunc(func(
			context.Context,
			AuthChallenge,
		) (AuthSelection, error) {
			return AuthSelection{}, handlerErr
		}),
	}
	process := &processConnection{
		agentDescriptor: acpAgentDescriptor{
			authMethods: helperInitializeResponse().AuthMethods,
		},
	}
	calls := 0
	err := manager.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionLoad,
		func(context.Context) error {
			calls++
			return &sessionRPCError{
				Operation: sessionAcquisitionLoad,
				Err:       acpsdk.NewAuthRequired(nil),
			}
		},
	)
	require.ErrorIs(t, err, handlerErr)
	require.Equal(t, 1, calls)
}

func TestWithSessionAuthenticationAgentAuth(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int32
	var handlerMethodCount int
	agent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(AuthMethodSelectorFunc(func(
			_ context.Context,
			challenge AuthChallenge,
		) (AuthSelection, error) {
			handlerCalls.Add(1)
			handlerMethodCount = len(challenge.Methods)
			return AuthSelection{
				MethodID: "agent-login",
				Meta:     map[string]any{"tenant": "acme"},
			}, nil
		})),
	)
	process, err := agent.connections.connect(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, agent.Close())
	})

	calls := 0
	var response acpsdk.NewSessionResponse
	err = agent.connections.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionNew,
		func(ctx context.Context) error {
			calls++
			var callErr error
			response, callErr = process.connection.NewSession(ctx, acpsdk.NewSessionRequest{
				Cwd:        t.TempDir(),
				McpServers: []acpsdk.McpServer{},
			})
			if callErr == nil {
				return nil
			}
			return &sessionRPCError{
				Operation: sessionAcquisitionNew,
				Err:       callErr,
			}
		},
	)
	require.NoError(t, err)
	require.Equal(t, int32(1), handlerCalls.Load())
	require.Equal(t, 2, handlerMethodCount)
	require.Equal(t, 2, calls)
	require.Equal(t, acpsdk.SessionId("helper-session-1"), response.SessionId)
}

func TestWithSessionAuthenticationAuthenticateError(t *testing.T) {
	logs := captureACPErrorLogs(t)

	agent := newHelperAgentWithOptions(
		t,
		"authenticate_error",
		io.Discard,
		false,
		WithAuthMethodSelector(agentLoginSelector()),
	)
	process, err := agent.connections.connect(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, agent.Close())
	})

	calls := 0
	err = agent.connections.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionNew,
		func(ctx context.Context) error {
			calls++
			_, callErr := process.connection.NewSession(ctx, acpsdk.NewSessionRequest{
				Cwd:        t.TempDir(),
				McpServers: []acpsdk.McpServer{},
			})
			if callErr == nil {
				return nil
			}
			return &sessionRPCError{
				Operation: sessionAcquisitionNew,
				Err:       callErr,
			}
		},
	)
	require.ErrorContains(t, err, "authenticate failed")
	require.ErrorContains(t, err, helperSensitiveAuthData)
	require.Equal(t, 1, calls)
	require.Contains(t, logs.String(), "acpagent: agent authentication request failed")
	require.Contains(t, logs.String(), "rpc_code=-32603")
	require.NotContains(t, logs.String(), helperSensitiveAuthData)
}

func TestWithSessionAuthenticationRetriesOnlyOnce(t *testing.T) {
	t.Parallel()

	agent := newHelperAgentWithOptions(
		t,
		"always_auth_required",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	process, err := agent.connections.connect(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, agent.Close())
	})

	calls := 0
	err = agent.connections.withSessionAuthentication(
		context.Background(),
		process,
		sessionAcquisitionNew,
		func(ctx context.Context) error {
			calls++
			_, callErr := process.connection.NewSession(ctx, acpsdk.NewSessionRequest{
				Cwd:        t.TempDir(),
				McpServers: []acpsdk.McpServer{},
			})
			if callErr == nil {
				return nil
			}
			return &sessionRPCError{
				Operation: sessionAcquisitionNew,
				Err:       callErr,
			}
		},
	)
	var required *AuthRequiredError
	require.ErrorAs(t, err, &required)
	require.Equal(t, 2, calls)
}

func TestWithSessionAuthenticationConcurrentRequestsAuthenticateOnce(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int32
	agent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelector(AuthMethodSelectorFunc(func(
			context.Context,
			AuthChallenge,
		) (AuthSelection, error) {
			handlerCalls.Add(1)
			time.Sleep(50 * time.Millisecond)
			return AuthSelection{
				MethodID: "agent-login",
				Meta:     map[string]any{"tenant": "acme"},
			}, nil
		})),
	)
	process, err := agent.connections.connect(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, agent.Close())
	})

	const callers = 8
	cwd := t.TempDir()
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			errs[index] = agent.connections.withSessionAuthentication(
				context.Background(),
				process,
				sessionAcquisitionNew,
				func(ctx context.Context) error {
					_, callErr := process.connection.NewSession(
						ctx,
						acpsdk.NewSessionRequest{
							Cwd:        cwd,
							McpServers: []acpsdk.McpServer{},
						},
					)
					if callErr == nil {
						return nil
					}
					return &sessionRPCError{
						Operation: sessionAcquisitionNew,
						Err:       callErr,
					}
				},
			)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int32(1), handlerCalls.Load())
}

func TestAuthenticateStopsWhenProcessContextEnds(t *testing.T) {
	t.Parallel()

	processCtx, cancelProcess := context.WithCancel(context.Background())
	handlerStarted := make(chan struct{})
	manager := &connectionManager{
		authSelector: AuthMethodSelectorFunc(func(
			ctx context.Context,
			_ AuthChallenge,
		) (AuthSelection, error) {
			close(handlerStarted)
			<-ctx.Done()
			return AuthSelection{}, ctx.Err()
		}),
	}
	process := &processConnection{ctx: processCtx}
	result := make(chan error, 1)
	go func() {
		result <- manager.authenticate(
			context.Background(),
			process,
			AuthChallenge{
				Methods: advertisedAuthMethods(helperInitializeResponse().AuthMethods),
			},
		)
	}()
	<-handlerStarted
	cancelProcess()
	require.ErrorIs(t, <-result, context.Canceled)
}

func TestAuthenticateLeaderCancellationDoesNotCancelWaiter(t *testing.T) {
	t.Parallel()

	selectorEntered := make(chan struct{})
	releaseSelector := make(chan struct{})
	var (
		selectorOnce  sync.Once
		selectorCalls atomic.Int32
	)
	agent := newHelperAgentWithOptions(
		t,
		"wait",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(func(
			_ context.Context,
			_ AuthChallenge,
		) (AuthSelection, error) {
			selectorCalls.Add(1)
			selectorOnce.Do(func() {
				close(selectorEntered)
			})
			<-releaseSelector
			return AuthSelection{
				MethodID: "agent-login",
				Meta:     map[string]any{"tenant": "acme"},
			}, nil
		}),
	)
	process, err := agent.connections.connect(context.Background())
	require.NoError(t, err)
	challenge := AuthChallenge{
		Methods: advertisedAuthMethods(helperInitializeResponse().AuthMethods),
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderResult := make(chan error, 1)
	go func() {
		leaderResult <- agent.connections.authenticate(leaderCtx, process, challenge)
	}()
	<-selectorEntered

	waiterResult := make(chan error, 1)
	go func() {
		waiterResult <- agent.connections.authenticate(
			context.Background(),
			process,
			challenge,
		)
	}()
	time.Sleep(100 * time.Millisecond)
	cancelLeader()
	close(releaseSelector)

	require.ErrorIs(t, <-leaderResult, context.Canceled)
	require.NoError(t, <-waiterResult)
	require.Equal(t, int32(1), selectorCalls.Load())
}

func TestAuthenticateRetainsContextDeadline(t *testing.T) {
	t.Parallel()

	selectorStarted := make(chan struct{})
	manager := &connectionManager{
		authSelector: AuthMethodSelectorFunc(func(
			ctx context.Context,
			_ AuthChallenge,
		) (AuthSelection, error) {
			close(selectorStarted)
			<-ctx.Done()
			return AuthSelection{}, ctx.Err()
		}),
	}
	process := &processConnection{ctx: context.Background()}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	result := make(chan error, 1)
	go func() {
		result <- manager.authenticate(
			ctx,
			process,
			AuthChallenge{
				Methods: advertisedAuthMethods(helperInitializeResponse().AuthMethods),
			},
		)
	}()
	select {
	case <-selectorStarted:
	case <-time.After(time.Second):
		t.Fatal("authentication selector did not start")
	}
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("authentication did not stop after the acquisition deadline")
	}
}

func agentLoginSelector() AuthMethodSelectorFunc {
	return AuthMethodSelectorFunc(func(
		context.Context,
		AuthChallenge,
	) (AuthSelection, error) {
		return AuthSelection{
			MethodID: "agent-login",
			Meta:     map[string]any{"tenant": "acme"},
		}, nil
	})
}
