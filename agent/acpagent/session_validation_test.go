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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	trunner "trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestRunStaleBoundSnapshotCannotRestoreRecreatedSession(t *testing.T) {
	for _, mode := range []string{"load_success", "resume_success"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := integrationContext(t)
			requestLog := t.TempDir() + "/requests"
			workspace := SessionWorkspace{ID: "project", WorkDir: t.TempDir()}
			started, unblock := make(chan struct{}), make(chan struct{})
			var block atomic.Bool
			var release sync.Once
			t.Cleanup(func() { release.Do(func() { close(unblock) }) })
			a := newHelperAgentWithOptions(t, mode, io.Discard, false,
				WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"),
				WithSessionWorkDirResolver(func(ctx context.Context, key session.Key) (SessionWorkspace, error) {
					if block.Swap(false) {
						close(started)
						select {
						case <-unblock:
						case <-ctx.Done():
							return SessionWorkspace{}, ctx.Err()
						}
					}
					return workspace, nil
				}))
			service := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "recreated"}
			r := trunner.NewRunner(key.AppName, a, trunner.WithSessionService(service))
			t.Cleanup(func() { _ = r.Close() })
			out, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("original"))
			require.NoError(t, err)
			requirePromptSuccess(t, collectEventsBounded(t, out))
			original := a.sessions.lookup(key)
			require.NotNil(t, original)
			block.Store(true)
			done := make(chan error, 1)
			go func() {
				out, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("stale"))
				if err == nil {
					collectEvents(out)
				}
				done <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("stale request did not reach workspace resolution")
			}
			require.NoError(t, a.CloseSession(ctx, key))
			require.NoError(t, service.DeleteSession(ctx, key))
			createSessionInNextMillisecond(t, service, key, original.createdAt)
			out, err = r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("replacement"))
			require.NoError(t, err)
			requirePromptSuccess(t, collectEventsBounded(t, out))
			replacement := a.sessions.lookup(key)
			require.NotNil(t, replacement)
			require.NotEqual(t, original.id, replacement.id)
			before := snapshotSessionStateMustLoad(t, service, key, replacement.boundState)
			require.NoError(t, a.CloseSession(ctx, key))
			release.Do(func() { close(unblock) })
			select {
			case err := <-done:
				require.ErrorIs(t, err, ErrSessionInstanceChanged)
			case <-ctx.Done():
				t.Fatal("stale request did not finish")
			}
			require.Nil(t, a.sessions.lookup(key))
			require.Equal(t, before, snapshotSessionStateMustLoad(t, service, key, before))
			methods := readHelperRequests(t, requestLog)
			require.Equal(t, 2, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
			require.Equal(t, 2, countHelperRequests(methods, acpsdk.AgentMethodSessionPrompt))
			require.NotContains(t, methods, acpsdk.AgentMethodSessionLoad)
			require.NotContains(t, methods, acpsdk.AgentMethodSessionResume)
		})
	}
}

func TestAcquireSessionChecksStorageBeforeReuseOrRestore(t *testing.T) {
	for _, mode := range []string{"reuse", "load_success", "resume_success"} {
		mode := mode
		for _, change := range []string{"deleted", "recreated", "identity changed", "identity cleared", "read error"} {
			change := change
			t.Run(mode+"/"+change, func(t *testing.T) {
				t.Parallel()
				ctx := integrationContext(t)
				requestLog := t.TempDir() + "/requests"
				helperMode := mode
				if mode == "reuse" {
					helperMode = "load_success"
				}
				a := newHelperAgentWithOptions(t, helperMode, io.Discard, false,
					WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"))
				service := inmemory.NewSessionService()
				key := session.Key{AppName: "app", UserID: "user", SessionID: "stale"}
				invocation := newSessionInvocation(t, service, key)
				original, err := a.acquireSession(ctx, invocation)
				require.NoError(t, err)
				if mode != "reuse" {
					require.NoError(t, a.CloseSession(ctx, key))
				}
				state := cloneSessionState(original.boundState)
				keys := newACPSessionStateKeys(a.config.Name)
				wantErr := ErrSessionInstanceChanged
				switch change {
				case "deleted", "recreated":
					require.NoError(t, service.DeleteSession(ctx, key))
					if change == "recreated" {
						createSessionInNextMillisecond(t, service, key, original.createdAt)
					}
				case "identity changed":
					state[keys.sessionID] = []byte("new-identity")
					require.NoError(t, service.UpdateSessionState(ctx, key, state))
				case "identity cleared":
					for key := range state {
						state[key] = nil
					}
					require.NoError(t, service.UpdateSessionState(ctx, key, state))
				case "read error":
					wantErr = errors.New("storage unavailable")
					invocation.SessionService = &failingSessionReadService{Service: service, err: wantErr}
				}
				before, err := service.GetSession(ctx, key)
				require.NoError(t, err)
				invocation.Message = model.NewUserMessage("must not be sent")
				out, err := a.Run(ctx, invocation)
				require.Nil(t, out)
				require.ErrorIs(t, err, wantErr)
				if mode == "reuse" {
					require.Same(t, original, a.sessions.lookup(key))
					require.False(t, original.retired.Load())
				} else {
					require.Nil(t, a.sessions.lookup(key))
				}
				if before != nil {
					require.Equal(t, snapshotSessionState(before, state), snapshotSessionStateMustLoad(t, service, key, state))
				} else {
					after, err := service.GetSession(ctx, key)
					require.NoError(t, err)
					require.Nil(t, after)
				}
				require.Equal(t, original.boundState, snapshotSessionState(invocation.Session, original.boundState))
				methods := readHelperRequests(t, requestLog)
				require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
				require.NotContains(t, methods, acpsdk.AgentMethodSessionPrompt)
				require.NotContains(t, methods, acpsdk.AgentMethodSessionLoad)
				require.NotContains(t, methods, acpsdk.AgentMethodSessionResume)
			})
		}
	}
}

func TestRunChecksStorageAfterPromptGateWait(t *testing.T) {
	for _, change := range []string{"deleted", "recreated", "identity changed", "read error"} {
		change := change
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			ctx := integrationContext(t)
			requestLog := t.TempDir() + "/requests"
			a := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
				WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"))
			service := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "queued"}
			invocation := newSessionInvocation(t, service, key)
			original, err := a.acquireSession(ctx, invocation)
			require.NoError(t, err)
			require.NoError(t, original.acquirePrompt(ctx))
			var release sync.Once
			t.Cleanup(func() { release.Do(original.releasePrompt) })
			invocation.Message = model.NewUserMessage("queued")
			out, err := a.Run(ctx, invocation)
			require.NoError(t, err)
			switch change {
			case "deleted", "recreated":
				require.NoError(t, service.DeleteSession(ctx, key))
				if change == "recreated" {
					createSessionInNextMillisecond(t, service, key, original.createdAt)
				}
			case "identity changed":
				state := cloneSessionState(original.boundState)
				state[newACPSessionStateKeys(a.config.Name).sessionID] = []byte("new-identity")
				require.NoError(t, service.UpdateSessionState(ctx, key, state))
			case "read error":
				// The prompt goroutine is held at the gate until this replacement.
				invocation.SessionService = &failingSessionReadService{Service: service, err: errors.New("storage unavailable")}
			}
			release.Do(original.releasePrompt)
			got := collectEventsBounded(t, out)
			require.NotEmpty(t, got)
			require.True(t, got[len(got)-1].IsError())
			if change == "read error" {
				require.Contains(t, got[len(got)-1].Error.Message, "storage unavailable")
			} else {
				require.Contains(t, got[len(got)-1].Error.Message, ErrSessionInstanceChanged.Error())
			}
			methods := readHelperRequests(t, requestLog)
			require.NotContains(t, methods, acpsdk.AgentMethodSessionPrompt)
			require.NoError(t, original.acquirePrompt(ctx))
			original.releasePrompt()
		})
	}
}

func TestRunRechecksBindingAfterPromptCallbacks(t *testing.T) {
	for _, callback := range []string{"workspace", "metadata"} {
		callback := callback
		for _, change := range []string{"recreated", "storage recreated", "retired"} {
			change := change
			t.Run(callback+"/"+change, func(t *testing.T) {
				t.Parallel()
				ctx := integrationContext(t)
				requestLog := t.TempDir() + "/requests"
				workspace := SessionWorkspace{ID: "project", WorkDir: t.TempDir()}
				started, unblock := make(chan struct{}), make(chan struct{})
				var calls atomic.Int32
				var release sync.Once
				t.Cleanup(func() { release.Do(func() { close(unblock) }) })
				block := func(ctx context.Context) error {
					close(started)
					select {
					case <-unblock:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				a := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
					WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"),
					WithSessionWorkDirResolver(func(ctx context.Context, key session.Key) (SessionWorkspace, error) {
						if calls.Add(1) == 3 && callback == "workspace" {
							if err := block(ctx); err != nil {
								return SessionWorkspace{}, err
							}
						}
						return workspace, nil
					}),
					WithMetaProviderFunc(func(ctx context.Context, request MetaRequest) (map[string]any, error) {
						if request.Operation == MetaOperationSessionPrompt && callback == "metadata" {
							return nil, block(ctx)
						}
						return nil, nil
					}))
				service := inmemory.NewSessionService()
				key := session.Key{AppName: "app", UserID: "user", SessionID: "callback"}
				invocation := newSessionInvocation(t, service, key)
				original, err := a.acquireSession(ctx, invocation)
				require.NoError(t, err)
				r := trunner.NewRunner(key.AppName, a, trunner.WithSessionService(service))
				t.Cleanup(func() { _ = r.Close() })
				out, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("held at callback"))
				require.NoError(t, err)
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("prompt callback was not reached")
				}
				replaced := make(chan error, 1)
				if change == "recreated" || change == "storage recreated" {
					require.NoError(t, service.DeleteSession(ctx, key))
					current := createSessionInNextMillisecond(t, service, key, original.createdAt)
					if change == "recreated" {
						go func() {
							_, err := a.acquireSession(ctx, &agent.Invocation{Session: current, SessionService: service})
							replaced <- err
						}()
						require.Eventually(t, original.retired.Load, time.Second, time.Millisecond)
					}
				} else {
					original.retire()
				}
				release.Do(func() { close(unblock) })
				got := collectEventsBounded(t, out)
				if change == "retired" && callback == "workspace" {
					requirePromptSuccess(t, got)
					current := a.sessions.lookup(key)
					require.NotNil(t, current)
					require.NotSame(t, original, current)
					require.Equal(t, original.id, current.id)
				} else {
					require.NotEmpty(t, got)
					var failed bool
					for _, evt := range got {
						failed = failed || evt.IsError()
					}
					require.True(t, failed, "Runner must report the prompt validation error")
					require.NotContains(t, readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionPrompt)
				}
				if change == "recreated" {
					select {
					case err := <-replaced:
						require.NoError(t, err)
					case <-ctx.Done():
						t.Fatal("replacement did not finish after prompt cleanup")
					}
				}
			})
		}
	}
}

func TestAcquireSessionRechecksStorageAfterRetirementWait(t *testing.T) {
	t.Parallel()
	ctx := integrationContext(t)
	requestLog := t.TempDir() + "/requests"
	a := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog, "ACP_HELPER_SKIP_AUTH=1"))
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "retirement"}
	invocation := newSessionInvocation(t, service, key)
	original, err := a.acquireSession(ctx, invocation)
	require.NoError(t, err)
	require.NoError(t, original.acquirePrompt(ctx))
	var release sync.Once
	t.Cleanup(func() { release.Do(original.releasePrompt) })
	require.NoError(t, service.DeleteSession(ctx, key))
	next := createSessionInNextMillisecond(t, service, key, original.createdAt)
	done := make(chan error, 1)
	go func() {
		_, err := a.acquireSession(ctx, &agent.Invocation{Session: next, SessionService: service})
		done <- err
	}()
	require.Eventually(t, original.retired.Load, time.Second, time.Millisecond)
	require.NoError(t, service.DeleteSession(ctx, key))
	current := createSessionInNextMillisecond(t, service, key, next.CreatedAt)
	release.Do(original.releasePrompt)
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrSessionInstanceChanged)
	case <-ctx.Done():
		t.Fatal("stale replacement did not finish")
	}
	require.Nil(t, a.sessions.lookup(key))
	methods := readHelperRequests(t, requestLog)
	require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
	require.NotContains(t, methods, acpsdk.AgentMethodSessionLoad)
	require.NotContains(t, methods, acpsdk.AgentMethodSessionResume)
	stored, err := service.GetSession(ctx, key)
	require.NoError(t, err)
	require.NotNil(t, stored)
	id, err := a.persistedSessionID(stored)
	require.NoError(t, err)
	require.Empty(t, id)
	currentInvocation := &agent.Invocation{Session: current, SessionService: service, Message: model.NewUserMessage("current")}
	out, err := a.Run(ctx, currentInvocation)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEventsBounded(t, out))
}

func TestAcquireSessionSharedWaiterRejectsConflictingIdentity(t *testing.T) {
	t.Parallel()
	ctx := integrationContext(t)
	a := newHelperAgentWithOptions(t, "load_success", io.Discard, false, WithEnv("ACP_HELPER_SKIP_AUTH=1"))
	base := inmemory.NewSessionService()
	service := &blockingSessionStateService{Service: base, started: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(service.release) }) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "shared"}
	first := newSessionInvocation(t, base, key)
	persistRecoveryState(t, a, first, "current-identity")
	second := &agent.Invocation{Session: first.Session.Clone(), SessionService: service}
	second.Session.SetState(newACPSessionStateKeys(a.config.Name).sessionID, []byte("stale-identity"))
	first.SessionService = service
	firstDone := make(chan error, 1)
	go func() { _, err := a.acquireSession(ctx, first); firstDone <- err }()
	select {
	case <-service.started:
	case <-ctx.Done():
		t.Fatal("first acquisition did not reach persistence")
	}
	waiterCtx := &sessionWaiterContext{Context: ctx, waiting: make(chan struct{})}
	secondDone := make(chan error, 1)
	go func() { _, err := a.acquireSession(waiterCtx, second); secondDone <- err }()
	select {
	case <-waiterCtx.waiting:
	case <-ctx.Done():
		t.Fatal("waiter did not join shared acquisition")
	}
	release.Do(func() { close(service.release) })
	select {
	case err := <-firstDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("first acquisition did not finish")
	}
	select {
	case err := <-secondDone:
		require.ErrorIs(t, err, ErrSessionInstanceChanged)
	case <-ctx.Done():
		t.Fatal("waiter did not finish")
	}
	id, err := a.persistedSessionID(second.Session)
	require.NoError(t, err)
	require.Equal(t, acpsdk.SessionId("stale-identity"), id)
	require.Equal(t, acpsdk.SessionId("current-identity"), a.sessions.lookup(key).id)
}
