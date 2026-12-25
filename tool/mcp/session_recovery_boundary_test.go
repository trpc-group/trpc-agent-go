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
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/log"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

func TestSessionRecovery_FirstRedirectedListingRequiresLaterValidation(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, operation := range []string{"Init", "Tools"} {
			t.Run(fmt.Sprintf("%s/status=%d", operation, status), func(t *testing.T) {
				fixture := &recoveryServer{redirect: status}
				remote := fixture.start(t)
				ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
					WithSessionReconnect(3), WithSessionTermination(time.Second),
					WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
				t.Cleanup(func() { require.NoError(t, ts.Close()) })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				require.NoError(t, ts.Init(ctx))
				cached := ts.tools[0]
				fixture.replaceHandler()
				var lists atomic.Int32
				fixture.onList = func(http.ResponseWriter, *http.Request) bool {
					lists.Add(1)
					return false
				}
				if operation == "Init" {
					err := ts.Init(ctx)
					require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
					var validation *sessionValidationRequiredError
					require.ErrorAs(t, err, &validation)
				} else {
					tools := ts.Tools(ctx)
					require.Len(t, tools, 1)
					require.Same(t, cached, tools[0], "a failed refresh must retain cached tools")
				}
				generation := ts.sessionManager.clientGeneration
				_, pending := ts.sessionManager.sessionValidationSnapshot(generation)
				require.True(t, pending)
				require.Equal(t, int32(1), lists.Load())
				require.Equal(t, int32(1), fixture.initializes.Load())
				require.Zero(t, fixture.deletes.Load())

				require.NoError(t, ts.Init(ctx))
				require.Equal(t, generation+1, ts.sessionManager.clientGeneration)
				_, pending = ts.sessionManager.sessionValidationSnapshot(generation + 1)
				require.False(t, pending)
				require.Equal(t, int32(3), lists.Load(), "the later listing validates and retries without an extra probe")
				require.Equal(t, int32(2), fixture.initializes.Load())
				require.Equal(t, int32(2), fixture.deletes.Load(), "one termination follows the redirect")
				require.Zero(t, fixture.calls.Load())
			})
		}
	}
}

func TestSessionRecovery_NewGenerationRedirectRejectionRequiresValidation(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, operation := range []string{"tools/list", "tools/call"} {
			t.Run(fmt.Sprintf("%s/status=%d", operation, status), func(t *testing.T) {
				fixture := &recoveryServer{redirect: status}
				remote := fixture.start(t)
				ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
					WithSessionReconnect(3), WithSessionTermination(time.Second),
					WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
				t.Cleanup(func() { require.NoError(t, ts.Close()) })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				require.NoError(t, ts.Init(ctx))
				fixture.replaceHandler()
				invoke := func() error {
					if operation == "tools/list" {
						return ts.Init(ctx)
					}
					_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
					return err
				}
				require.ErrorIs(t, invoke(), tmcp.ErrHTTPRequestFailed)
				generation := ts.sessionManager.clientGeneration
				var rejectReplacement atomic.Bool
				fixture.onInit = func(http.ResponseWriter, *http.Request, int32) bool {
					rejectReplacement.Store(true)
					return false
				}
				reject := func(w http.ResponseWriter, _ *http.Request) bool {
					if rejectReplacement.Load() {
						http.Error(w, "replacement session rejected", http.StatusNotFound)
						return true
					}
					return false
				}
				if operation == "tools/list" {
					fixture.onList = reject
				} else {
					fixture.onCall = reject
				}
				err := invoke()
				require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
				var validation *sessionValidationRequiredError
				require.ErrorAs(t, err, &validation)
				require.Equal(t, generation+1, ts.sessionManager.clientGeneration)
				_, pending := ts.sessionManager.sessionValidationSnapshot(generation + 1)
				require.True(t, pending, "the new generation must retain its own validation mark")
				require.Equal(t, int32(2), fixture.initializes.Load(), "ambiguous rejection must stop before using remaining attempts")
				require.Equal(t, int32(2), fixture.deletes.Load(), "the replacement must not be terminated")
				require.Zero(t, fixture.executions.Load())
				if operation == "tools/call" {
					require.Equal(t, int32(2), fixture.calls.Load(), "the tool must not be replayed on the new generation")
				}

				rejectReplacement.Store(false)
				require.NoError(t, invoke(), "a later independent operation may validate the new generation")
				_, pending = ts.sessionManager.sessionValidationSnapshot(generation + 1)
				require.False(t, pending)
				require.Equal(t, int32(2), fixture.initializes.Load())
				if operation == "tools/call" {
					require.Equal(t, int32(3), fixture.calls.Load())
					require.Equal(t, int32(1), fixture.executions.Load())
				}
			})
		}
	}
}

func TestSessionRecovery_PendingValidationRestoresDisconnectedClient(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(1), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	fixture.replaceHandler()
	_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	generation := ts.sessionManager.clientGeneration
	_, pending := ts.sessionManager.sessionValidationSnapshot(generation)
	require.True(t, pending)
	require.NoError(t, ts.sessionManager.client.Close())
	var lists atomic.Int32
	fixture.onList = func(http.ResponseWriter, *http.Request) bool {
		lists.Add(1)
		return false
	}
	result, err := ts.sessionManager.callTool(ctx, "EOF", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Zero(t, lists.Load(), "a disconnected client must recover before sending a validation probe")
	require.Equal(t, generation+1, ts.sessionManager.clientGeneration)
	_, pending = ts.sessionManager.sessionValidationSnapshot(generation + 1)
	require.False(t, pending)
	require.Equal(t, int32(2), fixture.initializes.Load())
	require.Equal(t, int32(2), fixture.calls.Load())
	require.Equal(t, int32(1), fixture.executions.Load())
}

type recoveryCallerContextKey struct{}

func TestSessionRecovery_ConcurrentRecreationOwnsCancellation(t *testing.T) {
	fixture := &recoveryServer{}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(1), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	fixture.replaceHandler()
	leaderCtx, cancelLeader := context.WithCancel(context.WithValue(ctx, recoveryCallerContextKey{}, "leader"))
	defer cancelLeader()
	followerCtx := context.WithValue(ctx, recoveryCallerContextKey{}, "follower")
	leaderReady, followerReady := make(chan struct{}), make(chan struct{})
	startLeader, startFollower := make(chan struct{}), make(chan struct{})
	followerReleased, initializing := make(chan struct{}), make(chan struct{})
	var leaderOnce, followerOnce sync.Once
	originalDebug := log.DebugfContext
	log.DebugfContext = func(ctx context.Context, format string, args ...any) {
		if strings.HasPrefix(format, "Session expired error detected") {
			switch ctx.Value(recoveryCallerContextKey{}) {
			case "leader":
				leaderOnce.Do(func() {
					close(leaderReady)
					select {
					case <-startLeader:
					case <-ctx.Done():
					}
				})
			case "follower":
				followerOnce.Do(func() {
					close(followerReady)
					select {
					case <-startFollower:
					case <-ctx.Done():
					}
					close(followerReleased)
				})
			}
		}
		originalDebug(ctx, format, args...)
	}
	fixture.onInit = func(_ http.ResponseWriter, r *http.Request, n int32) bool {
		if n == 2 {
			close(initializing)
			<-r.Context().Done()
			return true
		}
		return false
	}
	var callers sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		callers.Wait()
		log.DebugfContext = originalDebug
	})
	leaderResult, followerResult := make(chan error, 1), make(chan error, 1)
	for _, caller := range []struct {
		ctx    context.Context
		result chan error
	}{{leaderCtx, leaderResult}, {followerCtx, followerResult}} {
		callers.Add(1)
		go func(ctx context.Context, result chan<- error) {
			defer callers.Done()
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			result <- err
		}(caller.ctx, caller.result)
	}
	waitForValidationSignal(t, leaderReady, "leader did not reject the old generation")
	waitForValidationSignal(t, followerReady, "follower did not reject the old generation")
	close(startLeader)
	waitForValidationSignal(t, initializing, "leader did not begin replacement initialization")
	close(startFollower)
	waitForValidationSignal(t, followerReleased, "follower did not enter recovery during initialization")
	cancelLeader()
	select {
	case err := <-leaderResult:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	case <-ctx.Done():
		t.Fatal("canceled initialization caller did not finish")
	}
	select {
	case err := <-followerResult:
		require.NoError(t, err, "the live caller must retain its own reconnect attempt")
	case <-ctx.Done():
		t.Fatal("live caller did not take over recovery")
	}
	require.NoError(t, followerCtx.Err())
	require.Equal(t, int32(3), fixture.initializes.Load())
	require.Equal(t, int32(3), fixture.calls.Load())
	require.Equal(t, int32(1), fixture.executions.Load())
}

func TestSessionRecovery_CanceledRecreationWaiterDoesNotReplaceClient(t *testing.T) {
	fixture := &recoveryServer{}
	remote := fixture.start(t)
	manager := newMCPSessionManager(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		[]tmcp.ClientOption{tmcp.WithClientGetSSEEnabled(false)},
		&SessionReconnectConfig{EnableAutoReconnect: true, MaxReconnectAttempts: 1})
	t.Cleanup(func() { require.NoError(t, manager.close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, manager.connect(ctx))
	generation := manager.clientGeneration
	initializing, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	fixture.onInit = func(_ http.ResponseWriter, r *http.Request, n int32) bool {
		if n == 2 {
			close(initializing)
			select {
			case <-release:
			case <-r.Context().Done():
				return true
			}
		}
		return false
	}
	leaderResult := make(chan error, 1)
	go func() {
		_, err := manager.recreateSession(ctx, generation)
		leaderResult <- err
	}()
	waitForValidationSignal(t, initializing, "live caller did not begin replacement initialization")
	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	defer cancelWaiter()
	started, result := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		_, err := manager.recreateSession(waiterCtx, generation)
		result <- err
	}()
	waitForValidationSignal(t, started, "waiter did not start recovery")
	cancelWaiter()
	unblock()
	select {
	case err := <-leaderResult:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("live caller did not complete replacement initialization")
	}
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("canceled waiter did not finish after the lock was released")
	}
	require.Equal(t, generation+1, manager.clientGeneration)
	require.Equal(t, tmcp.StateInitialized, manager.client.GetState())
	require.Equal(t, int32(2), fixture.initializes.Load(), "the canceled waiter must not replace the live caller's client")
	require.Zero(t, fixture.deletes.Load())
	resultTool, err := manager.callTool(ctx, "EOF", nil)
	require.NoError(t, err)
	require.NotNil(t, resultTool)
}
