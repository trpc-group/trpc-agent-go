//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestShutdownClosesTimedOutSessionsInParallel(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	closeStarted := make(chan string, 2)
	releaseClose := make(chan struct{})
	releaseClosing := closeOnCleanup(t, releaseClose)
	for _, name := range []string{"first", "second"} {
		protocolAgent.sessions[name] = &sessionState{
			id: name,
			activePrompt: &promptExecution{
				requestID: "request-" + name,
				done:      make(chan struct{}),
			},
			toolSets: []tool.ToolSet{&blockingToolSet{
				name:         name,
				closeStarted: closeStarted,
				releaseClose: releaseClose,
			}},
		}
	}

	shutdownDone := make(chan struct{})
	shutdownTimeout := time.Second
	go func() {
		defer close(shutdownDone)
		protocolAgent.shutdownWithTimeout(shutdownTimeout)
	}()

	started := make(map[string]bool)
	first := receiveWithTimeout(t, closeStarted, "first session MCP close")
	started[first] = true
	select {
	case second := <-closeStarted:
		started[second] = true
	case <-time.After(shutdownTimeout / 2):
		t.Fatal("shutdown started closing sessions serially")
	}
	assert.Equal(t, map[string]bool{"first": true, "second": true}, started)
	releaseClosing()
	select {
	case <-shutdownDone:
	case <-time.After(asyncTestTimeout):
		t.Fatal("shutdown did not finish")
	}
}

func TestCloseSessionForcesMCPCloseAfterPromptTimeout(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	closeStarted := make(chan string, 1)
	releaseClose := make(chan struct{})
	releaseClosing := closeOnCleanup(t, releaseClose)
	session := &sessionState{
		id: "close-session",
		activePrompt: &promptExecution{
			requestID: "request-close-session",
			done:      make(chan struct{}),
		},
		toolSets: []tool.ToolSet{&blockingToolSet{
			name:         "close-session",
			closeStarted: closeStarted,
			releaseClose: releaseClose,
		}},
	}

	closeResult := make(chan error, 1)
	go func() {
		closeResult <- protocolAgent.closeSessionWithTimeout(session, 10*time.Millisecond)
	}()

	select {
	case name := <-closeStarted:
		assert.Equal(t, "close-session", name)
	case <-time.After(time.Second):
		t.Fatal("session close did not force MCP close after timeout")
	}
	releaseClosing()
	closeErr := receiveWithTimeout(t, closeResult, "session close result")
	require.Error(t, closeErr)
	assert.ErrorContains(t, closeErr, "timed out closing")
}

func TestCloseSessionReturnsErrorWhenMCPCloseDoesNotFinish(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	closeStarted := make(chan string, 1)
	releaseClose := make(chan struct{})
	releaseClosing := closeOnCleanup(t, releaseClose)
	session := &sessionState{
		id: "stuck-close",
		toolSets: []tool.ToolSet{&blockingToolSet{
			name:         "stuck-close",
			closeStarted: closeStarted,
			releaseClose: releaseClose,
		}},
	}

	closeResult := make(chan error, 1)
	go func() {
		closeResult <- protocolAgent.closeSessionWithTimeout(session, 10*time.Millisecond)
	}()

	select {
	case name := <-closeStarted:
		assert.Equal(t, "stuck-close", name)
	case <-time.After(time.Second):
		t.Fatal("session close did not start closing MCP tools")
	}
	closeErr := receiveWithTimeout(t, closeResult, "session close result")
	require.Error(t, closeErr)
	assert.ErrorContains(t, closeErr, "timed out closing")
	releaseClosing()
}

func TestCloseSessionPropagatesMCPCloseError(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	closeStarted := make(chan string, 1)
	releaseClose := make(chan struct{})
	close(releaseClose)
	session := &sessionState{
		id: "failed-close",
		toolSets: []tool.ToolSet{&blockingToolSet{
			name:         "failed-close",
			closeStarted: closeStarted,
			releaseClose: releaseClose,
			closeErr:     errors.New("MCP close failed"),
		}},
	}

	closeErr := protocolAgent.closeSessionWithTimeout(session, time.Second)
	require.Error(t, closeErr)
	assert.ErrorContains(t, closeErr, "MCP close failed")
	assert.Equal(t, "failed-close", receiveWithTimeout(t, closeStarted, "MCP close start"))
}

func TestCloseSessionRetainsFailure(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	const sessionID = "retained-close-failure"
	closeState := &sessionCloseState{
		done: make(chan struct{}),
		err:  errors.New("MCP close failed"),
	}
	close(closeState.done)
	protocolAgent.closingSessions[sessionID] = closeState

	for index := 0; index < 2; index++ {
		_, closeErr := protocolAgent.CloseSession(
			context.Background(),
			acpsdk.CloseSessionRequest{SessionId: acpsdk.SessionId(sessionID)},
		)
		var requestError *acpsdk.RequestError
		require.ErrorAs(t, closeErr, &requestError)
		assert.Equal(t, -32603, requestError.Code)
		assert.Equal(t, map[string]any{
			"reason":    "session_close_failed",
			"sessionId": sessionID,
		}, requestError.Data)
	}
}

func TestNewSessionRejectedAfterShutdownStarts(t *testing.T) {
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string { return "session-after-shutdown" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	protocolAgent.shutdownWithTimeout(time.Second)

	_, err = protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{Cwd: t.TempDir()},
	)
	require.ErrorContains(t, err, "shutting down")
	assert.Empty(t, protocolAgent.sessions)
	server.sessionMu.Lock()
	defer server.sessionMu.Unlock()
	assert.Empty(t, server.activeSessionIDs)
}

func TestShutdownWaitsForExplicitSessionClose(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	closeStarted := make(chan string, 2)
	releaseClose := make(chan struct{})
	releaseClosing := closeOnCleanup(t, releaseClose)
	const sessionID = "explicit-close"
	protocolAgent.sessions[sessionID] = &sessionState{
		id: sessionID,
		toolSets: []tool.ToolSet{&blockingToolSet{
			name:         sessionID,
			closeStarted: closeStarted,
			releaseClose: releaseClose,
		}},
	}

	closeResult := make(chan error, 1)
	go func() {
		_, closeErr := protocolAgent.CloseSession(
			context.Background(),
			acpsdk.CloseSessionRequest{SessionId: acpsdk.SessionId(sessionID)},
		)
		closeResult <- closeErr
	}()

	select {
	case name := <-closeStarted:
		assert.Equal(t, sessionID, name)
	case <-time.After(time.Second):
		t.Fatal("explicit session close did not start")
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		protocolAgent.shutdownWithTimeout(time.Second)
	}()
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned while explicit session close was still running")
	case <-time.After(100 * time.Millisecond):
	}
	releaseClosing()
	select {
	case closeErr := <-closeResult:
		require.NoError(t, closeErr)
	case <-time.After(time.Second):
		t.Fatal("explicit session close did not finish")
	}
	select {
	case <-shutdownDone:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not finish after explicit session close")
	}
	select {
	case <-closeStarted:
		t.Fatal("shutdown closed a session that was already closing")
	default:
	}
}

func TestShutdownReleasesFailedSessionCloseIDs(t *testing.T) {
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string { return "failed-session-close" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	sessionID, err := server.reserveSessionID()
	require.NoError(t, err)
	closeState := &sessionCloseState{
		done: make(chan struct{}),
		err:  errors.New("session close failed"),
	}
	close(closeState.done)
	protocolAgent.closingSessions[sessionID] = closeState

	protocolAgent.shutdownWithTimeout(20 * time.Millisecond)

	assert.Empty(t, protocolAgent.closingSessions)
	assert.Zero(t, activeSessionIDCount(server))
}

func TestShutdownCancelsAndWaitsForInFlightMCPSetup(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	setupCtx, finish, err := protocolAgent.beginMCPSetup(context.Background())
	require.NoError(t, err)
	release := make(chan struct{})
	releaseSetup := closeOnCleanup(t, release)
	canceled := make(chan struct{})
	go func() {
		<-setupCtx.Done()
		close(canceled)
		<-release
		finish()
	}()

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		protocolAgent.shutdownWithTimeout(time.Second)
	}()

	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel in-flight MCP setup")
	}
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned before in-flight MCP setup finished")
	default:
	}
	releaseSetup()
	select {
	case <-shutdownDone:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not finish after MCP setup returned")
	}
}

func TestShutdownBoundsInFlightMCPSetup(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	setupCtx, finish, err := protocolAgent.beginMCPSetup(context.Background())
	require.NoError(t, err)
	release := make(chan struct{})
	releaseSetup := closeOnCleanup(t, release)
	canceled := make(chan struct{})
	go func() {
		<-setupCtx.Done()
		close(canceled)
		<-release
		finish()
	}()

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		protocolAgent.shutdownWithTimeout(20 * time.Millisecond)
	}()

	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel in-flight MCP setup")
	}
	select {
	case <-shutdownDone:
	case <-time.After(time.Second):
		t.Fatal("shutdown waited without bound for in-flight MCP setup")
	}
	releaseSetup()
	protocolAgent.mcpSetupWG.Wait()
}

func TestBeginMCPSetupRejectedAfterShutdown(t *testing.T) {
	server, err := New(&testRunner{})
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	protocolAgent.shutdownWithTimeout(time.Second)

	_, finish, err := protocolAgent.beginMCPSetup(context.Background())
	require.ErrorContains(t, err, "shutting down")
	require.Nil(t, finish)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		protocolAgent.shutdownWithTimeout(time.Second)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(time.Second):
		t.Fatal("shutdown waited for MCP setup rejected after shutdown")
	}
}

func TestWaitForPreviousPromptBoundsBlockingManagedCancel(t *testing.T) {
	releaseCancel := make(chan struct{})
	closeOnCleanup(t, releaseCancel)
	cancelStarted := make(chan struct{})
	managed := &blockingCancelRunner{
		started: cancelStarted,
		release: releaseCancel,
	}
	server, err := New(managed)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	protocolAgent.promptStopTimeout = 20 * time.Millisecond
	promptCanceled := make(chan struct{})
	previous := &promptExecution{
		requestID: "previous-request",
		done:      make(chan struct{}),
		cancel: func() {
			close(promptCanceled)
		},
	}

	result := make(chan error, 1)
	go func() {
		result <- protocolAgent.waitForPreviousPrompt(
			context.Background(),
			&sessionState{id: "session-blocking-cancel"},
			previous,
			&promptExecution{requestID: "next-request"},
		)
	}()

	var waitErr error
	select {
	case waitErr = <-result:
	case <-time.After(time.Second):
		t.Fatal("prompt replacement blocked on ManagedRunner.Cancel")
	}
	var requestError *acpsdk.RequestError
	require.ErrorAs(t, waitErr, &requestError)
	assert.Equal(t, -32603, requestError.Code)
	assert.Equal(t, map[string]any{
		"reason":       "previous_prompt_still_stopping",
		"sessionId":    "session-blocking-cancel",
		"sessionState": "unusable",
		"action":       "close_session",
	}, requestError.Data)
	select {
	case <-promptCanceled:
	default:
		t.Fatal("prompt context was not canceled")
	}
	select {
	case <-cancelStarted:
	case <-time.After(time.Second):
		t.Fatal("managed cancel did not start")
	}
	assert.Equal(t, []string{"previous-request"}, managed.requestIDs())
}

func TestWaitForPreviousPromptFinishesWhenManagedCancelReturns(t *testing.T) {
	releaseCancel := make(chan struct{})
	close(releaseCancel)
	cancelStarted := make(chan struct{})
	managed := &blockingCancelRunner{
		started: cancelStarted,
		release: releaseCancel,
	}
	server, err := New(managed)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	protocolAgent.promptStopTimeout = time.Second
	done := make(chan struct{})
	previous := &promptExecution{
		requestID: "previous-request",
		done:      done,
		cancel: func() {
			close(done)
		},
	}

	err = protocolAgent.waitForPreviousPrompt(
		context.Background(),
		&sessionState{id: "session-cancel-returns"},
		previous,
		&promptExecution{requestID: "next-request"},
	)
	require.NoError(t, err)
	select {
	case <-cancelStarted:
	case <-time.After(time.Second):
		t.Fatal("managed cancel did not start")
	}
	assert.Equal(t, []string{"previous-request"}, managed.requestIDs())
}

func TestCloseSessionBoundsBlockingManagedCancel(t *testing.T) {
	releaseCancel := make(chan struct{})
	closeOnCleanup(t, releaseCancel)
	cancelStarted := make(chan struct{})
	managed := &blockingCancelRunner{
		started: cancelStarted,
		release: releaseCancel,
	}
	server, err := New(managed)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	closeStarted := make(chan string, 1)
	releaseClose := make(chan struct{})
	releaseClosing := closeOnCleanup(t, releaseClose)
	session := &sessionState{
		id: "blocking-cancel",
		activePrompt: &promptExecution{
			requestID: "request-blocking-cancel",
			done:      make(chan struct{}),
			cancel:    func() {},
		},
		toolSets: []tool.ToolSet{&blockingToolSet{
			name:         "blocking-cancel",
			closeStarted: closeStarted,
			releaseClose: releaseClose,
		}},
	}

	closeResult := make(chan error, 1)
	go func() {
		closeResult <- protocolAgent.closeSessionWithTimeout(session, 20*time.Millisecond)
	}()

	select {
	case name := <-closeStarted:
		assert.Equal(t, "blocking-cancel", name)
	case <-time.After(time.Second):
		t.Fatal("session close blocked on ManagedRunner.Cancel")
	}
	select {
	case <-cancelStarted:
	case <-time.After(time.Second):
		t.Fatal("managed cancel did not start")
	}
	assert.Equal(t, []string{"request-blocking-cancel"}, managed.requestIDs())
	releaseClosing()
	closeErr := receiveWithTimeout(t, closeResult, "session close result")
	require.Error(t, closeErr)
}

func TestStopPromptDeduplicatesManagedCancel(t *testing.T) {
	releaseCancel := make(chan struct{}, 1)
	closeOnCleanup(t, releaseCancel)
	cancelStarted := make(chan struct{}, 2)
	cancelFinished := make(chan struct{}, 1)
	managed := &blockingCancelRunner{
		started:  cancelStarted,
		release:  releaseCancel,
		finished: cancelFinished,
	}
	server, err := New(managed)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	prompt := &promptExecution{
		requestID: "request-repeat",
		cancel:    func() {},
	}

	protocolAgent.stopPrompt(prompt)
	protocolAgent.stopPrompt(prompt)

	select {
	case <-cancelStarted:
	case <-time.After(time.Second):
		t.Fatal("managed cancel did not start")
	}
	select {
	case <-cancelStarted:
		t.Fatal("managed cancel started more than once while in flight")
	case <-time.After(20 * time.Millisecond):
	}
	releaseCancel <- struct{}{}
	receiveWithTimeout(t, cancelFinished, "managed cancel completion")
	protocolAgent.stopPrompt(prompt)
	select {
	case <-cancelStarted:
		t.Fatal("managed cancel started again after acceptance")
	case <-time.After(20 * time.Millisecond):
	}
	assert.Equal(t, []string{"request-repeat"}, managed.requestIDs())
}

func TestStopPromptRetriesManagedCancelAfterFalse(t *testing.T) {
	cancelStarted := make(chan int, 3)
	cancelFinished := make(chan int, 3)
	managed := &sequencedCancelRunner{
		started:   cancelStarted,
		finished:  cancelFinished,
		responses: []bool{false, true},
	}
	server, err := New(managed)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	prompt := &promptExecution{
		requestID: "request-retry",
		cancel:    func() {},
	}

	protocolAgent.stopPrompt(prompt)
	assert.Equal(t, 1, receiveWithTimeout(t, cancelStarted, "first managed cancel"))
	assert.Equal(t, 1, receiveWithTimeout(t, cancelFinished, "first managed cancel completion"))

	secondStarted := false
	require.Eventually(t, func() bool {
		protocolAgent.stopPrompt(prompt)
		select {
		case call := <-cancelStarted:
			assert.Equal(t, 2, call)
			secondStarted = true
		default:
		}
		return secondStarted
	}, time.Second, 5*time.Millisecond)
	assert.Equal(t, 2, receiveWithTimeout(t, cancelFinished, "second managed cancel completion"))

	for index := 0; index < 5; index++ {
		protocolAgent.stopPrompt(prompt)
	}
	select {
	case call := <-cancelStarted:
		t.Fatalf("managed cancel was called again after acceptance: %d", call)
	case <-time.After(20 * time.Millisecond):
	}
	assert.Equal(t, []string{"request-retry", "request-retry"}, managed.requestIDs())
}

type blockingCancelRunner struct {
	testRunner
	started  chan struct{}
	finished chan<- struct{}
	release  <-chan struct{}

	mu       sync.Mutex
	requests []string
}

func (r *blockingCancelRunner) Cancel(requestID string) bool {
	r.mu.Lock()
	r.requests = append(r.requests, requestID)
	r.mu.Unlock()
	if r.started != nil {
		r.started <- struct{}{}
	}
	<-r.release
	if r.finished != nil {
		r.finished <- struct{}{}
	}
	return true
}

func (*blockingCancelRunner) RunStatus(string) (runner.RunStatus, bool) {
	return runner.RunStatus{}, false
}

func (r *blockingCancelRunner) requestIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requests...)
}

type sequencedCancelRunner struct {
	testRunner
	started   chan<- int
	finished  chan<- int
	responses []bool

	mu       sync.Mutex
	calls    int
	requests []string
}

func (r *sequencedCancelRunner) Cancel(requestID string) bool {
	r.mu.Lock()
	r.calls++
	call := r.calls
	r.requests = append(r.requests, requestID)
	accepted := call <= len(r.responses) && r.responses[call-1]
	r.mu.Unlock()

	r.started <- call
	r.finished <- call
	return accepted
}

func (*sequencedCancelRunner) RunStatus(string) (runner.RunStatus, bool) {
	return runner.RunStatus{}, false
}

func (r *sequencedCancelRunner) requestIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requests...)
}

type blockingToolSet struct {
	name         string
	closeStarted chan<- string
	releaseClose <-chan struct{}
	closeErr     error
}

func (*blockingToolSet) Tools(context.Context) []tool.Tool {
	return nil
}

func (s *blockingToolSet) Close() error {
	s.closeStarted <- s.name
	<-s.releaseClose
	return s.closeErr
}

func (s *blockingToolSet) Name() string {
	return s.name
}
