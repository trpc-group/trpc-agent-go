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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	trunner "trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func readHelperRequests(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.Fields(string(data))
}

func countHelperRequests(methods []string, method string) int {
	var count int
	for _, candidate := range methods {
		if candidate == method {
			count++
		}
	}
	return count
}

func persistRecoveryState(t *testing.T, acpAgent *ACPAgent, invocation *agent.Invocation, id acpsdk.SessionId) session.StateMap {
	t.Helper()
	setPersistedSessionState(t, acpAgent, invocation.Session, id)
	keys := newACPSessionStateKeys(acpAgent.config.Name)
	state := snapshotSessionState(invocation.Session, session.StateMap{
		keys.sessionID: nil, keys.launchFingerprint: nil, keys.agentVersion: nil,
		keys.workspaceID: nil, keys.workspaceWorkDir: nil,
	})
	key := session.Key{AppName: invocation.Session.AppName, UserID: invocation.Session.UserID, SessionID: invocation.Session.ID}
	require.NoError(t, invocation.SessionService.UpdateSessionState(context.Background(), key, state))
	return state
}

func TestRunRecoveryFailureRetainsStateAndNeverCreatesReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode      string
		operation string
		code      int
	}{
		{mode: "new_only"},
		{mode: "resume_unknown", operation: acpsdk.AgentMethodSessionResume, code: -32002},
		{mode: "load_unknown", operation: acpsdk.AgentMethodSessionLoad, code: -32002},
		{mode: "resume_error", operation: acpsdk.AgentMethodSessionResume, code: -32603},
		{mode: "load_error", operation: acpsdk.AgentMethodSessionLoad, code: -32603},
		{mode: "resume_both_error", operation: acpsdk.AgentMethodSessionResume, code: -32603},
	} {
		tc := tc
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			requestLog := filepath.Join(t.TempDir(), "requests")
			acpAgent := newHelperAgentWithOptions(t, tc.mode, io.Discard, false,
				WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
			service := &recordingSessionStateService{Service: inmemory.NewSessionService()}
			invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
			invocation.Message = model.NewUserMessage("must not be sent")
			before := persistRecoveryState(t, acpAgent, invocation, "original-session")
			workspaceDir := string(before[newACPSessionStateKeys(acpAgent.config.Name).workspaceWorkDir])
			file := filepath.Join(workspaceDir, "project.txt")
			require.NoError(t, os.WriteFile(file, []byte("original project"), 0o600))
			for attempt := 0; attempt < 2; attempt++ {
				events, err := acpAgent.Run(integrationContext(t), invocation)
				require.Nil(t, events)
				require.Error(t, err)
				if tc.operation == "" {
					require.ErrorIs(t, err, ErrSessionRecoveryUnsupported)
				} else {
					var rpcErr *sessionRPCError
					require.ErrorAs(t, err, &rpcErr)
					require.Equal(t, tc.operation, string(rpcErr.Operation))
					var requestErr *acpsdk.RequestError
					require.ErrorAs(t, err, &requestErr)
					require.Equal(t, tc.code, requestErr.Code)
				}
				wantCode := ErrorCodeSessionRecoveryFailed
				if tc.operation == "" {
					wantCode = ErrorCodeSessionRecoveryUnsupported
				} else if tc.code == -32002 {
					wantCode = ErrorCodeSessionUnknown
				}
				responseErr := model.ResponseErrorFromError(err, model.ErrorTypeRunError)
				require.NotNil(t, responseErr.Code)
				require.Equal(t, wantCode, *responseErr.Code)
				require.Equal(t, before, loadSessionState(t, service, invocation.Session))
				require.Equal(t, before, snapshotSessionState(invocation.Session, before))
				require.Empty(t, acpAgent.sessions.byKey)
			}
			methods := readHelperRequests(t, requestLog)
			require.NotContains(t, methods, acpsdk.AgentMethodSessionNew)
			require.NotContains(t, methods, acpsdk.AgentMethodSessionPrompt)
			if tc.operation != "" {
				require.Equal(t, 2, countHelperRequests(methods, tc.operation))
			}
			if tc.mode == "resume_both_error" {
				require.NotContains(t, methods, acpsdk.AgentMethodSessionLoad)
			}
			require.Len(t, service.sessionIDUpdates(newACPSessionStateKeys(acpAgent.config.Name).sessionID), 1)
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, "original project", string(data))
		})
	}
}

func TestQueuedRecoveryFailureHasStructuredCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode string
		code string
	}{
		{"new_only", ErrorCodeSessionRecoveryUnsupported},
		{"resume_unknown", ErrorCodeSessionUnknown},
		{"load_unknown", ErrorCodeSessionUnknown},
		{"resume_error", ErrorCodeSessionRecoveryFailed},
		{"load_error", ErrorCodeSessionRecoveryFailed},
		{"launch_mismatch", ErrorCodeSessionLaunchMismatch},
	} {
		tc := tc
		for _, useRunner := range []bool{false, true} {
			useRunner := useRunner
			name := tc.mode + "/agent"
			if useRunner {
				name = tc.mode + "/runner"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				requestLog := filepath.Join(t.TempDir(), "requests")
				acpAgent := newHelperAgentWithOptions(t, tc.mode, io.Discard, false,
					WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
				service := inmemory.NewSessionService()
				key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
				invocation := newSessionInvocation(t, service, key)
				binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
				require.NoError(t, err)
				newRequests := countHelperRequests(readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionNew)
				before := loadSessionState(t, service, invocation.Session)
				require.NoError(t, binding.acquirePrompt(integrationContext(t)))
				invocation.Message = model.NewUserMessage("must not be sent")
				var events <-chan *event.Event
				if useRunner {
					r := trunner.NewRunner(key.AppName, acpAgent, trunner.WithSessionService(service))
					t.Cleanup(func() { require.NoError(t, r.Close()) })
					events, err = r.Run(integrationContext(t), key.UserID, key.SessionID, invocation.Message)
				} else {
					events, err = acpAgent.Run(integrationContext(t), invocation)
				}
				if err != nil {
					binding.releasePrompt()
				}
				require.NoError(t, err)
				// The queued request must restore the retired identity after taking
				// its gate, rather than sending a prompt or creating a replacement.
				if tc.mode == "launch_mismatch" {
					acpAgent.launchFingerprint = "changed-launch"
				}
				binding.retire()
				binding.releasePrompt()
				got := collectEventsBounded(t, events)
				var terminalErrors []*model.ResponseError
				for _, evt := range got {
					if evt.Error != nil {
						terminalErrors = append(terminalErrors, evt.Error)
					}
				}
				require.Len(t, terminalErrors, 1)
				require.NotNil(t, terminalErrors[0].Code)
				require.Equal(t, tc.code, *terminalErrors[0].Code)
				require.Equal(t, model.ErrorTypeRunError, terminalErrors[0].Type)
				if tc.mode == "launch_mismatch" {
					require.Contains(t, terminalErrors[0].Message, ErrSessionLaunchMismatch.Error())
				} else {
					require.Contains(t, terminalErrors[0].Message, "restore session")
				}
				stored, err := service.GetSession(context.Background(), key)
				require.NoError(t, err)
				require.Equal(t, before, snapshotSessionState(stored, before))
				if useRunner {
					var storedErrors []*model.ResponseError
					for _, evt := range stored.Events {
						if evt.Error != nil {
							storedErrors = append(storedErrors, evt.Error)
						}
					}
					require.Equal(t, terminalErrors, storedErrors)
				}
				methods := readHelperRequests(t, requestLog)
				require.Equal(t, newRequests, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
				require.NotContains(t, methods, acpsdk.AgentMethodSessionPrompt)
			})
		}
	}
}

func TestRunnerRecoveryFailurePreservesReturnedCodeAndPersistsMessage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode string
		code string
	}{
		{"new_only", ErrorCodeSessionRecoveryUnsupported},
		{"resume_unknown", ErrorCodeSessionUnknown},
		{"load_error", ErrorCodeSessionRecoveryFailed},
		{"launch_mismatch", ErrorCodeSessionLaunchMismatch},
	} {
		tc := tc
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			acpAgent := newHelperAgentWithOptions(t, tc.mode, io.Discard, false,
				WithAuthMethodSelectorFunc(agentLoginSelector()))
			service := inmemory.NewSessionService()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			invocation := newSessionInvocation(t, service, key)
			before := persistRecoveryState(t, acpAgent, invocation, "original-session")
			if tc.mode == "launch_mismatch" {
				keys := newACPSessionStateKeys(acpAgent.config.Name)
				before[keys.launchFingerprint] = []byte("old-launch")
				require.NoError(t, service.UpdateSessionState(context.Background(), key, before))
			}
			r := trunner.NewRunner(key.AppName, acpAgent, trunner.WithSessionService(service))
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			events, err := r.Run(integrationContext(t), key.UserID, key.SessionID, model.NewUserMessage("must not be sent"))
			require.Nil(t, events)
			require.Error(t, err)
			var coded interface{ ErrorCode() string }
			require.ErrorAs(t, err, &coded)
			require.Equal(t, tc.code, coded.ErrorCode())
			if tc.mode == "launch_mismatch" {
				require.ErrorIs(t, err, ErrSessionLaunchMismatch)
				require.Equal(t, uint64(0), snapshotConnectionManager(acpAgent.connections).generation)
			}
			stored, getErr := service.GetSession(context.Background(), key)
			require.NoError(t, getErr)
			require.Equal(t, before, snapshotSessionState(stored, before))
			var storedErrors []*model.ResponseError
			for _, evt := range stored.Events {
				if evt.Error != nil {
					storedErrors = append(storedErrors, evt.Error)
				}
			}
			require.Len(t, storedErrors, 1)
			require.Equal(t, model.ErrorTypeRunError, storedErrors[0].Type)
			require.Equal(t, err.Error(), storedErrors[0].Message)
			require.Nil(t, storedErrors[0].Code)
		})
	}
}

func TestRunRejectsInvalidPersistedIdentityBeforeProcessStartup(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"fingerprint changed", "fingerprint missing", "session ID missing"} {
		tc := tc
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false)
			service := inmemory.NewSessionService()
			invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
			invocation.Message = model.NewUserMessage("hello")
			state := persistRecoveryState(t, acpAgent, invocation, "original-session")
			keys := newACPSessionStateKeys(acpAgent.config.Name)
			switch tc {
			case "fingerprint changed":
				state[keys.launchFingerprint] = []byte("different")
			case "fingerprint missing":
				state[keys.launchFingerprint] = nil
			case "session ID missing":
				state[keys.sessionID] = nil
			}
			applySessionState(invocation.Session, state)
			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			require.NoError(t, service.UpdateSessionState(context.Background(), key, state))
			before := loadSessionState(t, service, invocation.Session)
			events, err := acpAgent.Run(integrationContext(t), invocation)
			require.Nil(t, events)
			if tc == "session ID missing" {
				require.ErrorContains(t, err, "has no session id")
			} else {
				require.ErrorIs(t, err, ErrSessionLaunchMismatch)
			}
			require.Nil(t, acpAgent.connections.currentProcess())
			require.Equal(t, before, loadSessionState(t, service, invocation.Session))
			require.Equal(t, snapshotSessionState(invocation.Session, before), before)
		})
	}
}

func TestRunLaunchMismatchRetainsActiveBinding(t *testing.T) {
	t.Parallel()
	requestLog := filepath.Join(t.TempDir(), "requests")
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	before := loadSessionState(t, service, invocation.Session)
	invocation.Session.SetState(newACPSessionStateKeys(acpAgent.config.Name).launchFingerprint, []byte("changed"))
	invocation.Message = model.NewUserMessage("must not be sent")
	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.Nil(t, events)
	require.ErrorIs(t, err, ErrSessionLaunchMismatch)
	require.False(t, binding.retired.Load())
	require.Same(t, binding, acpAgent.sessions.lookup(key))
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	require.NotContains(t, readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionPrompt)
}

func TestConcurrentRecoveryFailurePreservesIdentity(t *testing.T) {
	t.Parallel()
	requestLog := filepath.Join(t.TempDir(), "requests")
	acpAgent := newHelperAgentWithOptions(t, "load_unknown", io.Discard, false,
		WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
	before := persistRecoveryState(t, acpAgent, invocation, "original-session")
	const callers = 8
	var wg sync.WaitGroup
	ctx := integrationContext(t)
	errs := make([]error, callers)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = acpAgent.acquireSession(ctx, invocation)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		var requestErr *acpsdk.RequestError
		require.ErrorAs(t, err, &requestErr)
		require.Equal(t, -32002, requestErr.Code)
	}
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	require.Equal(t, before, snapshotSessionState(invocation.Session, before))
	methods := readHelperRequests(t, requestLog)
	require.NotContains(t, methods, acpsdk.AgentMethodSessionNew)
	require.NotContains(t, methods, acpsdk.AgentMethodSessionPrompt)
}

func TestRetiredBindingRestoresOriginalIdentity(t *testing.T) {
	t.Parallel()
	requestLog := filepath.Join(t.TempDir(), "requests")
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	before := loadSessionState(t, service, invocation.Session)
	newRequests := countHelperRequests(readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionNew)
	binding.retire()
	next, err := acpAgent.acquirePromptSession(integrationContext(t), invocation, binding)
	require.NoError(t, err)
	next.releasePrompt()
	require.NotSame(t, binding, next)
	require.Equal(t, binding.id, next.id)
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	methods := readHelperRequests(t, requestLog)
	require.Equal(t, newRequests, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
	require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
}

func TestRecoveryAuthenticationRetriesSameOperation(t *testing.T) {
	t.Parallel()
	requestLog := filepath.Join(t.TempDir(), "requests")
	acpAgent := newHelperAgentWithOptions(t, "load_auth_required", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
	before := persistRecoveryState(t, acpAgent, invocation, "original-session")
	binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	require.Equal(t, acpsdk.SessionId("original-session"), binding.id)
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	methods := readHelperRequests(t, requestLog)
	require.Equal(t, 2, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
	require.Contains(t, methods, acpsdk.AgentMethodAuthenticate)
	require.NotContains(t, methods, acpsdk.AgentMethodSessionNew)
}

func TestRetireUnconfirmedPromptDoesNotOverwriteNewBindingState(t *testing.T) {
	t.Parallel()
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()))
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	invocation := newSessionInvocation(t, service, key)
	old, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	acpAgent.retireSessionProcess(old.process, errProcessDone)
	current, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	before := loadSessionState(t, service, invocation.Session)
	reason := errors.Join(errPromptCancelUnconfirmed, context.DeadlineExceeded)
	require.ErrorIs(t, acpAgent.retireUnconfirmedPrompt(old, reason), errPromptCancelUnconfirmed)
	require.Same(t, current, acpAgent.sessions.lookup(key))
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
}

func TestFirstSessionCanBeCreatedWithoutRecoveryCapabilities(t *testing.T) {
	t.Parallel()
	acpAgent := newHelperAgentWithOptions(t, "new_only", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()))
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
	invocation.Message = model.NewUserMessage("hello")
	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEventsBounded(t, events))
}

func TestRecoveryRollsBackOriginalStateAfterProcessRetirement(t *testing.T) {
	t.Parallel()
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false)
	base := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, base, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
	before := persistRecoveryState(t, acpAgent, invocation, "original-session")
	// A different native version would be persisted on success. Retirement must
	// roll this update back along with all identity and workspace fields.
	keys := newACPSessionStateKeys(acpAgent.config.Name)
	before[keys.agentVersion] = []byte("previous-version")
	applySessionState(invocation.Session, before)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	require.NoError(t, base.UpdateSessionState(context.Background(), key, before))
	service := &blockingSessionStateService{Service: base, started: make(chan struct{}), release: make(chan struct{})}
	invocation.SessionService = service
	ctx := integrationContext(t)
	result := make(chan error, 1)
	go func() { _, err := acpAgent.acquireSession(ctx, invocation); result <- err }()
	select {
	case <-service.started:
	case <-ctx.Done():
		t.Fatal("recovery persistence did not start")
	}
	acpAgent.retireSessionProcess(acpAgent.connections.currentProcess(), errProcessDone)
	close(service.release)
	select {
	case err := <-result:
		require.ErrorIs(t, err, errProcessDone)
	case <-ctx.Done():
		t.Fatal("recovery did not finish after process retirement")
	}
	require.Equal(t, before, loadSessionState(t, base, invocation.Session))
	require.Equal(t, before, snapshotSessionState(invocation.Session, before))
	require.Nil(t, acpAgent.sessions.lookup(key))
}

func TestRecreatedFrameworkSessionRestoresCarriedIdentity(t *testing.T) {
	t.Parallel()
	requestLog := filepath.Join(t.TempDir(), "requests")
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	invocation := newSessionInvocation(t, service, key)
	old, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	before := loadSessionState(t, service, invocation.Session)
	newRequests := countHelperRequests(readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionNew)
	require.NoError(t, service.DeleteSession(context.Background(), key))
	recreated := createSessionInNextMillisecond(t, service, key, invocation.Session.CreatedAt)
	invocation.Session = recreated
	persistRecoveryState(t, acpAgent, invocation, old.id)
	current, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	require.NotSame(t, old, current)
	require.Equal(t, old.id, current.id)
	require.True(t, old.retired.Load())
	require.Equal(t, before, loadSessionState(t, service, recreated))
	methods := readHelperRequests(t, requestLog)
	require.Equal(t, newRequests, countHelperRequests(methods, acpsdk.AgentMethodSessionNew))
	require.Equal(t, 1, countHelperRequests(methods, acpsdk.AgentMethodSessionLoad))
}

func TestPersistedIdentityConflictRetainsLocalBinding(t *testing.T) {
	t.Parallel()
	requestLog := filepath.Join(t.TempDir(), "requests")
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	invocation := newSessionInvocation(t, service, key)
	old, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	before := loadSessionState(t, service, invocation.Session)
	invocation.Session.SetState(newACPSessionStateKeys(acpAgent.config.Name).sessionID, []byte("other-session"))
	invocation.Message = model.NewUserMessage("must not be sent")
	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.Nil(t, events)
	require.ErrorIs(t, err, ErrSessionInstanceChanged)
	require.False(t, old.retired.Load())
	require.Same(t, old, acpAgent.sessions.lookup(key))
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	require.NotContains(t, readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionPrompt)
}

func TestMissingDefaultRecoveryWorkspaceIsNotRecreated(t *testing.T) {
	t.Parallel()
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()))
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
	before := persistRecoveryState(t, acpAgent, invocation, "original-session")
	workDir := string(before[newACPSessionStateKeys(acpAgent.config.Name).workspaceWorkDir])
	require.NoError(t, os.Remove(workDir))
	invocation.Message = model.NewUserMessage("must not be sent")
	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.Nil(t, events)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoDirExists(t, workDir)
	require.Nil(t, acpAgent.connections.currentProcess())
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	require.Equal(t, before, snapshotSessionState(invocation.Session, before))
}

func TestMissingDefaultWorkspaceAfterGateWaitRejectsPrompt(t *testing.T) {
	t.Parallel()
	requestLog := filepath.Join(t.TempDir(), "requests")
	acpAgent := newHelperAgentWithOptions(t, "load_success", io.Discard, false,
		WithAuthMethodSelectorFunc(agentLoginSelector()), WithEnv("ACP_HELPER_REQUEST_LOG="+requestLog))
	service := inmemory.NewSessionService()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	invocation := newSessionInvocation(t, service, key)
	binding, err := acpAgent.acquireSession(integrationContext(t), invocation)
	require.NoError(t, err)
	before := loadSessionState(t, service, invocation.Session)
	require.NoError(t, binding.acquirePrompt(integrationContext(t)))
	invocation.Message = model.NewUserMessage("must not be sent")
	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	require.NoError(t, os.Remove(binding.workspace.WorkDir))
	binding.releasePrompt()
	got := collectEventsBounded(t, events)
	require.True(t, hasEventError(got, "restore workspace directory"))
	require.NoDirExists(t, binding.workspace.WorkDir)
	require.False(t, binding.retired.Load())
	require.Equal(t, before, loadSessionState(t, service, invocation.Session))
	require.NotContains(t, readHelperRequests(t, requestLog), acpsdk.AgentMethodSessionPrompt)
}
