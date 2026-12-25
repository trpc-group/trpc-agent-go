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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestSessionWorkspaceUsesSessionDirectoriesInSharedProcess(t *testing.T) {
	t.Parallel()
	for _, custom := range []bool{false, true} {
		for _, mode := range []string{"workspace", "load_workspace", "resume_workspace"} {
			t.Run(fmt.Sprintf("%s/custom=%t", mode, custom), func(t *testing.T) {
				root := t.TempDir()
				resolver := func(_ context.Context, key session.Key) (SessionWorkspace, error) {
					require.Equal(t, "app", key.AppName)
					require.Equal(t, "session", key.SessionID)
					return SessionWorkspace{ID: key.UserID, WorkDir: filepath.Join(root, key.UserID)}, nil
				}
				opts := []Option{WithAuthMethodSelectorFunc(agentLoginSelector()), WithWorkDirPrefix(root)}
				if custom {
					opts = append(opts, WithSessionWorkDirResolver(resolver))
				}
				acpAgent := newHelperAgentWithOptions(t, mode, io.Discard, false, opts...)
				service := inmemory.NewSessionService()
				var first *acpSession
				for _, user := range []string{"one", "two"} {
					key := session.Key{AppName: "app", UserID: user, SessionID: "session"}
					workspace, err := acpAgent.resolveSessionWorkspace(integrationContext(t), key)
					require.NoError(t, err)
					workDir := workspace.WorkDir
					require.NoError(t, os.MkdirAll(workDir, 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(workDir, "shared.txt"), []byte(user), 0o600))
					invocation := newSessionInvocation(t, service, key)
					if mode != "workspace" {
						setPersistedSessionState(t, acpAgent, invocation.Session, acpsdk.SessionId("persisted-"+user))
						keys := newACPSessionStateKeys(acpAgent.config.Name)
						invocation.Session.SetState(keys.workspaceID, []byte(workspace.ID))
						invocation.Session.SetState(keys.workspaceWorkDir, []byte(workDir))
					}
					invocation.Message = model.NewUserMessage("read")
					events, err := acpAgent.Run(integrationContext(t), invocation)
					require.NoError(t, err)
					got := collectEventsBounded(t, events)
					requirePromptSuccess(t, got)
					var data map[string]string
					for _, evt := range got {
						if evt.Response != nil && evt.Response.Done && !evt.Response.IsPartial && len(evt.Response.Choices) > 0 {
							require.NoError(t, json.Unmarshal([]byte(evt.Response.Choices[0].Message.Content), &data))
						}
					}
					require.Equal(t, map[string]string{"cwd": workDir, "process_cwd": acpAgent.config.WorkDirPrefix, "content": user}, data)
					binding := acpAgent.sessions.lookup(session.Key{AppName: "app", UserID: user, SessionID: "session"})
					require.NotNil(t, binding)
					if first != nil {
						require.Same(t, first.process, binding.process)
					}
					first = binding
					if mode != "workspace" {
						require.EqualValues(t, "persisted-"+user, binding.id)
					}
					state := loadSessionState(t, service, invocation.Session)
					keys := newACPSessionStateKeys(acpAgent.config.Name)
					require.Equal(t, workspace.ID, string(state[keys.workspaceID]))
					require.Equal(t, workDir, string(state[keys.workspaceWorkDir]))
				}
			})
		}
	}
}

func TestDefaultSessionWorkspaceScopeOwnershipAndReopen(t *testing.T) {
	t.Parallel()
	prefix := filepath.Join(t.TempDir(), "workspaces")
	acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
		WithWorkDirPrefix(prefix), WithSessionWorkDirResolver(nil))
	ctx := integrationContext(t)
	key := session.Key{AppName: "app", UserID: "../user/with/separators", SessionID: "first"}
	first, err := acpAgent.resolveSessionWorkspace(ctx, key)
	require.NoError(t, err)
	require.Equal(t, prefix, filepath.Dir(first.WorkDir))
	require.Len(t, first.ID, 64)
	info, err := os.Stat(first.WorkDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	file := filepath.Join(first.WorkDir, "project.txt")
	require.NoError(t, os.WriteFile(file, []byte("existing project"), 0o600))
	key.SessionID = "second"
	second, err := acpAgent.resolveSessionWorkspace(ctx, key)
	require.NoError(t, err)
	require.Equal(t, first, second)
	for _, otherKey := range []session.Key{
		{AppName: "other-app", UserID: key.UserID, SessionID: key.SessionID},
		{AppName: key.AppName, UserID: "other-user", SessionID: key.SessionID},
	} {
		other, err := acpAgent.resolveSessionWorkspace(ctx, otherKey)
		require.NoError(t, err)
		require.NotEqual(t, first, other)
	}
	firstDistinct, err := acpAgent.resolveSessionWorkspace(ctx, session.Key{AppName: "a", UserID: "bc", SessionID: "other"})
	require.NoError(t, err)
	secondDistinct, err := acpAgent.resolveSessionWorkspace(ctx, session.Key{AppName: "ab", UserID: "c", SessionID: "other"})
	require.NoError(t, err)
	require.NotEqual(t, firstDistinct, secondDistinct)
	require.NoError(t, acpAgent.Close())
	otherAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false, WithWorkDirPrefix(prefix))
	reopened, err := otherAgent.resolveSessionWorkspace(ctx, key)
	require.NoError(t, err)
	require.Equal(t, first, reopened)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "existing project", string(data))
}

func TestDefaultSessionWorkspaceConcurrentInitialization(t *testing.T) {
	t.Parallel()
	acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
		WithWorkDirPrefix(filepath.Join(t.TempDir(), "prefix")))
	ctx := integrationContext(t)
	const count = 8
	workspaces := make([]SessionWorkspace, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range workspaces {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			workspaces[i], errs[i] = acpAgent.resolveSessionWorkspace(ctx, session.Key{
				AppName: "app", UserID: "user", SessionID: fmt.Sprint(i),
			})
		}(i)
	}
	wg.Wait()
	for i := range workspaces {
		require.NoError(t, errs[i])
		require.Equal(t, workspaces[0], workspaces[i])
	}
}

func TestDefaultSessionWorkspaceCanonicalizesPrefix(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	prefix := filepath.Join(root, "prefix")
	data := filepath.Join(root, "data")
	require.NoError(t, os.Mkdir(data, 0o700))
	if err := os.Symlink(data, prefix); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
		WithWorkDirPrefix(prefix), WithAuthMethodSelectorFunc(agentLoginSelector()))
	ctx := integrationContext(t)
	invocation := newSessionInvocation(t, inmemory.NewSessionService(), session.Key{
		AppName: "app", UserID: "user", SessionID: "session",
	})
	binding, err := acpAgent.acquireSession(ctx, invocation)
	require.NoError(t, err)
	realData, err := filepath.EvalSymlinks(data)
	require.NoError(t, err)
	require.Equal(t, realData, filepath.Dir(binding.workspace.WorkDir))
	// Changing a configured prefix alias cannot move an existing binding to
	// another directory, even when the Scope identity is unchanged.
	require.NoError(t, os.Remove(prefix))
	require.NoError(t, os.Symlink(t.TempDir(), prefix))
	_, err = acpAgent.acquireSession(ctx, invocation)
	require.ErrorContains(t, err, "workspace conflicts")
	require.False(t, binding.retired.Load())
}

func TestDefaultSessionWorkspaceRejectsInvalidDirectories(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"prefix file", "scope file", "scope symlink"} {
		t.Run(kind, func(t *testing.T) {
			prefix := t.TempDir()
			acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false, WithWorkDirPrefix(prefix))
			ctx := integrationContext(t)
			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			workspace, err := acpAgent.resolveSessionWorkspace(ctx, key)
			require.NoError(t, err)
			if kind == "prefix file" {
				file := filepath.Join(prefix, "file")
				require.NoError(t, os.WriteFile(file, nil, 0o600))
				acpAgent = newHelperAgentWithOptions(t, "workspace", io.Discard, false, WithWorkDirPrefix(file))
			} else {
				require.NoError(t, os.Remove(workspace.WorkDir))
				if kind == "scope file" {
					require.NoError(t, os.WriteFile(workspace.WorkDir, nil, 0o600))
				} else {
					if err := os.Symlink(t.TempDir(), workspace.WorkDir); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}
				}
			}
			invocation := newSessionInvocation(t, inmemory.NewSessionService(), key)
			_, err = acpAgent.acquireSession(ctx, invocation)
			require.Error(t, err)
			require.Nil(t, acpAgent.connections.currentProcess())
		})
	}
}

func TestSessionWorkspaceRejectsResolutionBeforeStartup(t *testing.T) {
	t.Parallel()
	denied := errors.New("access denied")
	for _, tc := range []struct {
		name      string
		workspace SessionWorkspace
		err       error
	}{
		{name: "denied", err: denied},
		{name: "empty ID", workspace: SessionWorkspace{WorkDir: t.TempDir()}},
		{name: "invalid ID", workspace: SessionWorkspace{ID: "id\x00", WorkDir: t.TempDir()}},
		{name: "relative path", workspace: SessionWorkspace{ID: "id", WorkDir: "relative"}},
		{name: "empty path", workspace: SessionWorkspace{ID: "id"}},
		{name: "invalid path", workspace: SessionWorkspace{ID: "id", WorkDir: "/path\x00"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
				WithSessionWorkDirResolver(func(context.Context, session.Key) (SessionWorkspace, error) { return tc.workspace, tc.err }))
			invocation := newSessionInvocation(t, inmemory.NewSessionService(), session.Key{AppName: "app", UserID: "user", SessionID: "session"})
			invocation.Message = model.NewUserMessage("read")
			events, err := acpAgent.Run(integrationContext(t), invocation)
			require.Error(t, err)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			}
			require.Nil(t, events)
			require.Nil(t, acpAgent.connections.currentProcess())
		})
	}
}

func TestSessionWorkspaceRejectsOldBindingBeforeStartup(t *testing.T) {
	t.Parallel()
	acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
		WithSessionWorkDirResolver(nil))
	invocation := newSessionInvocation(t, inmemory.NewSessionService(), session.Key{
		AppName: "app", UserID: "user", SessionID: "session",
	})
	setPersistedSessionState(t, acpAgent, invocation.Session, "old-session")
	keys := newACPSessionStateKeys(acpAgent.config.Name)
	invocation.Session.SetState(keys.workspaceID, nil)
	invocation.Session.SetState(keys.workspaceWorkDir, nil)
	invocation.Message = model.NewUserMessage("read")
	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.ErrorContains(t, err, "no workspace metadata")
	require.Nil(t, events)
	require.Nil(t, acpAgent.connections.currentProcess())
	id, _ := invocation.Session.GetState(newACPSessionStateKeys(acpAgent.config.Name).sessionID)
	require.Equal(t, "old-session", string(id))
}

func TestSessionWorkspaceResolverCancellation(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
		WithSessionWorkDirResolver(func(ctx context.Context, _ session.Key) (SessionWorkspace, error) {
			close(started)
			<-ctx.Done()
			return SessionWorkspace{}, ctx.Err()
		}))
	invocation := newSessionInvocation(t, inmemory.NewSessionService(), session.Key{
		AppName: "app", UserID: "user", SessionID: "session",
	})
	ctx, cancel := context.WithCancel(integrationContext(t))
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, err := acpAgent.acquireSession(ctx, invocation); finished <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("resolver did not start")
	}
	cancel()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(integrationTestTimeout):
		t.Fatal("resolver did not honor cancellation")
	}
	require.Nil(t, acpAgent.connections.currentProcess())
}

func TestSessionWorkspaceConflictPreservesBinding(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"local ID", "local path", "persisted ID", "persisted path", "missing metadata", "fingerprint conflict", "cleared session ID"} {
		t.Run(tc, func(t *testing.T) {
			workspace := SessionWorkspace{ID: "project", WorkDir: t.TempDir()}
			acpAgent := newHelperAgentWithOptions(t, "load_workspace", io.Discard, false,
				WithAuthMethodSelectorFunc(agentLoginSelector()),
				WithSessionWorkDirResolver(func(context.Context, session.Key) (SessionWorkspace, error) { return workspace, nil }))
			service := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			invocation := newSessionInvocation(t, service, key)
			binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
			require.NoError(t, err)
			before := loadSessionState(t, service, invocation.Session)
			keys := newACPSessionStateKeys(acpAgent.config.Name)
			switch tc {
			case "local ID", "persisted ID", "fingerprint conflict", "cleared session ID":
				workspace.ID = "replaced"
			case "local path", "persisted path":
				workspace.WorkDir = t.TempDir()
			case "missing metadata":
				invocation.Session.SetState(keys.workspaceID, nil)
			}
			if tc == "fingerprint conflict" {
				invocation.Session.SetState(keys.launchFingerprint, []byte("changed"))
			}
			if tc == "cleared session ID" {
				invocation.Session.SetState(keys.sessionID, nil)
			}
			if tc != "local ID" && tc != "local path" {
				acpAgent.sessions.remove(key, binding)
			}
			wasRetired := binding.retired.Load()
			_, err = acpAgent.acquireSession(integrationContext(t), invocation)
			require.ErrorContains(t, err, "workspace")
			require.Equal(t, wasRetired, binding.retired.Load())
			require.Equal(t, before, loadSessionState(t, service, invocation.Session))
			id, _ := invocation.Session.GetState(keys.sessionID)
			if tc == "cleared session ID" {
				require.Empty(t, id)
			} else {
				require.Equal(t, string(binding.id), string(id))
			}
			if tc == "local ID" || tc == "local path" {
				require.Same(t, binding, acpAgent.sessions.lookup(key))
			}
		})
	}
}

func TestSessionWorkspaceParallelSessionsInSameScope(t *testing.T) {
	t.Parallel()
	workspace := SessionWorkspace{ID: "project", WorkDir: t.TempDir()}
	acpAgent := newHelperAgentWithOptions(t, "workspace_parallel", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
		WithWorkDirPrefix(workspace.WorkDir))
	service := inmemory.NewSessionService()
	first := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "first"})
	second := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "second"})
	first.Message = model.NewUserMessage("first")
	second.Message = model.NewUserMessage("second")
	firstEvents, err := acpAgent.Run(integrationContext(t), first)
	require.NoError(t, err)
	// The helper holds the first prompt until it receives a different Session's
	// prompt. Receiving this event establishes overlap without timing sleeps.
	select {
	case evt := <-firstEvents:
		require.NotNil(t, evt)
	case <-time.After(integrationTestTimeout):
		t.Fatal("first prompt did not start")
	}
	secondEvents, err := acpAgent.Run(integrationContext(t), second)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEventsBounded(t, secondEvents))
	requirePromptSuccess(t, collectEventsBounded(t, firstEvents))
}

func TestSessionWorkspaceRechecksAfterPromptGateWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"revoked", "changed"} {
		t.Run(tc, func(t *testing.T) {
			workspace := SessionWorkspace{ID: "project", WorkDir: t.TempDir()}
			var revoked atomic.Bool
			var calls atomic.Int32
			denied := errors.New("access revoked")
			resolver := func(context.Context, session.Key) (SessionWorkspace, error) {
				calls.Add(1)
				if revoked.Load() {
					if tc == "revoked" {
						return SessionWorkspace{}, denied
					}
					return SessionWorkspace{ID: "replaced", WorkDir: workspace.WorkDir}, nil
				}
				return workspace, nil
			}
			acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
				WithAuthMethodSelectorFunc(agentLoginSelector()), WithSessionWorkDirResolver(resolver))
			invocation := newSessionInvocation(t, inmemory.NewSessionService(), session.Key{AppName: "app", UserID: "user", SessionID: "session"})
			invocation.Message = model.NewUserMessage("read")
			binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
			require.NoError(t, err)
			require.NoError(t, binding.acquirePrompt(integrationContext(t)))
			events, err := acpAgent.Run(integrationContext(t), invocation)
			require.NoError(t, err)
			// Run has resolved authorization, but the held gate prevents the second
			// check and any remote prompt from starting.
			revoked.Store(true)
			binding.releasePrompt()
			got := collectEventsBounded(t, events)
			var reported string
			for _, evt := range got {
				if evt.Response != nil && evt.Response.Error != nil {
					reported += evt.Response.Error.Message
				}
			}
			if tc == "revoked" {
				require.Contains(t, reported, denied.Error())
			} else {
				require.Contains(t, reported, "workspace conflicts")
			}
			require.GreaterOrEqual(t, calls.Load(), int32(3))
			require.NoError(t, binding.acquirePrompt(integrationContext(t)))
			binding.releasePrompt()
			require.False(t, binding.retired.Load())
		})
	}
}

func TestSessionWorkspaceChecksCoalescedCaller(t *testing.T) {
	t.Parallel()
	workspace := SessionWorkspace{ID: "project", WorkDir: t.TempDir()}
	type workspaceContextKey struct{}
	followerResolved := make(chan struct{})
	resolver := func(ctx context.Context, _ session.Key) (SessionWorkspace, error) {
		if ctx.Value(workspaceContextKey{}) != nil {
			close(followerResolved)
			return SessionWorkspace{ID: "replacement", WorkDir: workspace.WorkDir}, nil
		}
		return workspace, nil
	}
	service := &blockingSessionStateService{Service: inmemory.NewSessionService(), started: make(chan struct{}), release: make(chan struct{})}
	acpAgent := newHelperAgentWithOptions(t, "workspace", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()), WithSessionWorkDirResolver(resolver))
	invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
	leader := make(chan error, 1)
	ctx := integrationContext(t)
	released := false
	defer func() {
		if !released {
			close(service.release)
		}
	}()
	go func() { _, err := acpAgent.acquireSession(ctx, invocation); leader <- err }()
	select {
	case <-service.started:
	case <-time.After(integrationTestTimeout):
		t.Fatal("leader did not reach persistence")
	}
	// A follower resolves its own workspace even when the leader is still
	// persisting the shared binding.
	followerInvocation := &agent.Invocation{
		Session:        invocation.Session,
		SessionService: invocation.SessionService,
	}
	follower := make(chan error, 1)
	go func() {
		_, err := acpAgent.acquireSession(context.WithValue(ctx, workspaceContextKey{}, true), followerInvocation)
		follower <- err
	}()
	select {
	case <-followerResolved:
	case <-ctx.Done():
		t.Fatal("follower skipped workspace resolution")
	}
	close(service.release)
	released = true
	select {
	case err := <-leader:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("leader did not finish")
	}
	select {
	case err := <-follower:
		require.ErrorContains(t, err, "workspace conflicts")
	case <-ctx.Done():
		t.Fatal("follower did not finish")
	}
}
