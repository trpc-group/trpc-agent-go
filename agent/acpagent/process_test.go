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
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"
)

func TestAgentProcessLifecycle(t *testing.T) {
	var stderr bytes.Buffer
	acpAgent := newHelperAgent(t, "wait", &stderr)

	process, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	require.NotNil(t, process)
	require.NotNil(t, process.connection)
	require.NotNil(t, process.activeTurns)
	require.True(t, process.agentDescriptor.agentCapabilities.LoadSession)
	require.Len(t, process.agentDescriptor.authMethods, 2)
	require.Equal(t, acpsdk.AuthMethodId("agent-login"), process.agentDescriptor.authMethods[0].Agent.Id)
	require.Equal(t, acpsdk.AuthMethodId("terminal-login"), process.agentDescriptor.authMethods[1].Terminal.Id)
	require.Equal(t, "helper-agent", process.agentDescriptor.agentInfo.Name)
	require.Equal(t, "1.2.3", process.agentDescriptor.agentInfo.Version)
	require.Equal(t, testConnectionSnapshot{
		state:      lifecycleRunning,
		generation: 1,
		pid:        process.cmd.Process.Pid,
	}, snapshotConnectionManager(acpAgent.connections))

	again, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	require.Same(t, process, again)

	require.NoError(t, acpAgent.Close())
	require.Eventually(t, func() bool {
		select {
		case <-process.done:
			return true
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, testConnectionSnapshot{
		state:      lifecycleStopped,
		generation: 1,
	}, snapshotConnectionManager(acpAgent.connections))
	require.Contains(t, stderr.String(), "acp helper stderr")
}

func TestAgentCloseIsIdempotent(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	options = append(options, WithTerminalAuthHandler(noopTerminalAuth))
	acpAgent, err := New(name, options...)
	require.NoError(t, err)
	require.NoError(t, acpAgent.Close())
	require.NoError(t, acpAgent.Close())

	_, err = acpAgent.connections.connect(context.Background())
	require.ErrorIs(t, err, errAgentClosed)
}

func TestAgentCloseReturnsStableError(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgent(t, "hang", io.Discard)
	acpAgent.connections.closeTimeout = 100 * time.Millisecond
	_, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)

	first := acpAgent.Close()
	require.ErrorIs(t, first, context.DeadlineExceeded)
	second := acpAgent.Close()
	require.EqualError(t, second, first.Error())
}

func TestAgentCloseCancelsHangingInitialize(t *testing.T) {
	acpAgent := newHelperAgent(t, "hang_initialize", io.Discard)
	acpAgent.connections.closeTimeout = time.Second

	connectResult := make(chan error, 1)
	go func() {
		_, err := acpAgent.connections.connect(context.Background())
		connectResult <- err
	}()
	require.Eventually(t, func() bool {
		acpAgent.connections.mu.Lock()
		defer acpAgent.connections.mu.Unlock()
		return acpAgent.connections.startup != nil
	}, time.Second, 10*time.Millisecond)

	closeResult := make(chan error, 1)
	go func() {
		closeResult <- acpAgent.Close()
	}()
	select {
	case err := <-closeResult:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not cancel hanging initialization")
	}

	select {
	case err := <-connectResult:
		require.ErrorIs(t, err, errAgentClosed)
	case <-time.After(time.Second):
		t.Fatal("hanging connect did not stop after Close")
	}
	require.Equal(t, testConnectionSnapshot{
		state: lifecycleStopped,
	}, snapshotConnectionManager(acpAgent.connections))
	acpAgent.connections.mu.Lock()
	current := acpAgent.connections.current
	startup := acpAgent.connections.startup
	acpAgent.connections.mu.Unlock()
	require.Nil(t, current)
	require.Nil(t, startup)
}

func TestAgentStartupWaiterHonorsCancellation(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgentWithOptions(
		t,
		"hang_initialize",
		io.Discard,
		false,
		WithInitializeTimeout(time.Second),
	)
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	t.Cleanup(cancelLeader)
	leaderDone := make(chan error, 1)
	go func() {
		_, err := acpAgent.connections.connect(leaderCtx)
		leaderDone <- err
	}()
	require.Eventually(t, func() bool {
		acpAgent.connections.mu.Lock()
		defer acpAgent.connections.mu.Unlock()
		return acpAgent.connections.startup != nil
	}, time.Second, 10*time.Millisecond)

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	observedWaiterCtx := &observedContext{
		Context:   waiterCtx,
		doneCalls: make(chan struct{}),
	}
	t.Cleanup(cancelWaiter)
	waiterDone := make(chan error, 1)
	go func() {
		_, err := acpAgent.connections.connect(observedWaiterCtx)
		waiterDone <- err
	}()
	select {
	case <-observedWaiterCtx.doneCalls:
	case <-time.After(time.Second):
		t.Fatal("startup waiter did not wait for existing startup")
	}
	cancelWaiter()
	select {
	case err := <-waiterDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(250 * time.Millisecond):
		t.Fatal("startup waiter ignored its context cancellation")
	}
	require.Equal(t, uint64(0),
		snapshotConnectionManager(acpAgent.connections).generation)
	select {
	case err := <-leaderDone:
		t.Fatalf("waiter cancellation stopped startup leader: %v", err)
	default:
	}
	acpAgent.connections.mu.Lock()
	startup := acpAgent.connections.startup
	acpAgent.connections.mu.Unlock()
	require.NotNil(t, startup)

	cancelLeader()
	select {
	case err := <-leaderDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("startup leader did not stop after context cancellation")
	}
	require.NoError(t, acpAgent.Close())
}

func TestPublishStartedProcessRejectsExpiredStartup(t *testing.T) {
	t.Parallel()

	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	processCtx, cancelProcess := context.WithCancel(context.Background())
	process := &processConnection{
		cmd:    cmd,
		stdin:  stdin,
		ctx:    processCtx,
		cancel: cancelProcess,
		done:   make(chan struct{}),
	}
	manager := &connectionManager{state: lifecycleStarting}
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	cancelStartup()

	published, err := manager.publishStartedProcess(
		context.Background(),
		process,
		startupCtx,
	)
	require.Nil(t, published)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, lifecycleStopped, manager.state)
	require.Nil(t, manager.current)
	select {
	case <-process.done:
	case <-time.After(time.Second):
		t.Fatal("expired startup process was not stopped")
	}
}

func TestAgentProcessAbnormalExit(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgent(t, "exit_after_init", io.Discard)
	process, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	<-process.done

	require.Equal(t, testConnectionSnapshot{
		state:      lifecycleStopped,
		generation: 1,
	}, snapshotConnectionManager(acpAgent.connections))
	runErr := acpAgent.connections.processError(process)
	require.Error(t, runErr)
	var exitErr *exec.ExitError
	require.ErrorAs(t, runErr, &exitErr)
	require.Equal(t, 7, exitErr.ExitCode())
	require.ErrorContains(t, runErr, "acp helper stderr")
	require.NoError(t, acpAgent.Close())
}

func TestAgentProcessAbnormalExitDoesNotLogRedirectedStderrTail(t *testing.T) {
	logs := captureACPErrorLogs(t)
	var stderr bytes.Buffer
	acpAgent := newHelperAgent(t, "exit_after_init", &stderr)
	process, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	<-process.done

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "process exited unexpectedly")
	}, time.Second, 10*time.Millisecond)
	require.Contains(t, process.failureError().Error(), "acp helper stderr")
	require.NotContains(t, logs.String(), "acp helper stderr")
	require.NoError(t, acpAgent.Close())
}

func TestAgentProcessStartFailureKeepsManagerStopped(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	options = append(
		options,
		WithCommand(t.TempDir()+"/missing-agent"),
		WithTerminalAuthHandler(noopTerminalAuth),
	)
	acpAgent, err := New(name, options...)
	require.NoError(t, err)

	process, err := acpAgent.connections.connect(context.Background())
	require.Nil(t, process)
	require.ErrorContains(t, err, "start agent process")
	require.Equal(t, testConnectionSnapshot{
		state: lifecycleStopped,
	}, snapshotConnectionManager(acpAgent.connections))
	require.NoError(t, acpAgent.Close())
}

func TestAgentProcessWaitDelayBoundsInheritedStderr(t *testing.T) {
	t.Parallel()

	releaseFile := filepath.Join(t.TempDir(), "release-stderr-holder")
	acpAgent := newHelperAgentWithConfig(
		t,
		"spawn_stderr_holder",
		io.Discard,
		false,
		func(config *processConfig) {
			config.Env = append(
				config.Env,
				"ACP_HELPER_STDERR_RELEASE_FILE="+releaseFile,
			)
		},
	)
	t.Cleanup(func() {
		_ = os.WriteFile(releaseFile, []byte("release"), 0o600)
	})
	started := time.Now()
	type connectResult struct {
		process *processConnection
		err     error
	}
	result := make(chan connectResult, 1)
	go func() {
		process, err := acpAgent.connections.connect(context.Background())
		result <- connectResult{process: process, err: err}
	}()
	var got connectResult
	select {
	case got = <-result:
	case <-time.After(3 * time.Second):
		t.Fatal("inherited stderr was not released by WaitDelay")
	}
	require.Nil(t, got.process)
	require.Error(t, got.err)
	err := got.err
	require.Less(t, time.Since(started), 3*time.Second)
	require.Contains(t, err.Error(), "held stderr open")
	require.Equal(t, testConnectionSnapshot{
		state: lifecycleStopped,
	}, snapshotConnectionManager(acpAgent.connections))
}

func TestAgentProcessRestartIncrementsGeneration(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgent(t, "exit_after_init", io.Discard)
	first, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	<-first.done

	second, err := acpAgent.connections.connect(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(2), second.generation)
	require.NotSame(t, first.activeTurns, second.activeTurns)
	require.Equal(t, uint64(2), snapshotConnectionManager(acpAgent.connections).generation)
	<-second.done
	require.NoError(t, acpAgent.Close())
}

func TestAgentConcurrentConnectSharesProcess(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgent(t, "wait", io.Discard)
	const callers = 8
	processes := make([]*processConnection, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			processes[index], errs[index] = acpAgent.connections.connect(context.Background())
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	for i := 1; i < callers; i++ {
		require.Same(t, processes[0], processes[i])
	}
	require.NoError(t, acpAgent.Close())
}

func TestAgentConcurrentConnectAndClose(t *testing.T) {
	t.Parallel()

	acpAgent := newHelperAgent(t, "wait", io.Discard)
	start := make(chan struct{})
	type connectResult struct {
		process *processConnection
		err     error
	}
	connectResultCh := make(chan connectResult, 1)
	closeResultCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		process, err := acpAgent.connections.connect(context.Background())
		connectResultCh <- connectResult{process: process, err: err}
	}()
	go func() {
		defer wg.Done()
		<-start
		closeResultCh <- acpAgent.Close()
	}()
	close(start)

	waited := make(chan struct{})
	go func() {
		wg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent connect and close did not finish")
	}
	gotConnect := <-connectResultCh
	if gotConnect.err == nil {
		require.NotNil(t, gotConnect.process)
	} else {
		require.ErrorIs(t, gotConnect.err, errAgentClosed)
	}
	require.NoError(t, <-closeResultCh)
	require.Equal(t, lifecycleStopped, snapshotConnectionManager(acpAgent.connections).state)
}

type observedContext struct {
	context.Context
	doneCalls chan struct{}
	once      sync.Once
}

func (c *observedContext) Done() <-chan struct{} {
	c.once.Do(func() {
		close(c.doneCalls)
	})
	return c.Context.Done()
}

func TestConnectionManagerRejectsClosedAndCanceledConnections(t *testing.T) {
	t.Parallel()

	closed := &connectionManager{closed: true}
	process, err := closed.connect(nil)
	require.Nil(t, process)
	require.ErrorIs(t, err, errAgentClosed)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	process, err = (&connectionManager{}).connect(canceledCtx)
	require.Nil(t, process)
	require.ErrorIs(t, err, context.Canceled)
}

func TestConnectionManagerProcessHelpers(t *testing.T) {
	t.Parallel()

	var manager *connectionManager
	require.Nil(t, manager.currentProcess())
	require.Nil(t, (&connectionManager{closed: true}).currentProcess())

	process := &processConnection{done: make(chan struct{})}
	withCurrent := &connectionManager{current: process}
	require.Same(t, process, withCurrent.currentProcess())
	require.Nil(t, withCurrent.processError(process))
	require.NoError(t, process.failureWithin(time.Millisecond))

	var nilProcess *processConnection
	require.ErrorIs(t, nilProcess.failureWithin(time.Millisecond), errProcessDone)
	require.ErrorIs(t, nilProcess.failureError(), errProcessDone)
	require.ErrorIs(t, withCurrent.processError(nil), errProcessDone)

	process.waitErr = io.ErrUnexpectedEOF
	close(process.done)
	require.ErrorIs(t, withCurrent.processError(process), io.ErrUnexpectedEOF)
	require.ErrorIs(t, process.failureWithin(time.Millisecond), io.ErrUnexpectedEOF)
}

func TestProcessConnectionStderrHelpers(t *testing.T) {
	t.Parallel()

	var process *processConnection
	process.flushStderr()
	require.Empty(t, process.stderrTail())
	require.NoError(t, process.withStderr(nil))
	require.ErrorIs(t, process.withStderr(errProcessDone), errProcessDone)

	process = &processConnection{
		stderr: &processStderr{
			tail: stderrTail{
				max: 64,
				buf: []byte("startup failed"),
			},
		},
	}
	err := process.withStderr(errProcessDone)
	require.ErrorIs(t, err, errProcessDone)
	require.ErrorContains(t, err, "startup failed")

	err = processFailureError(nil, "")
	require.ErrorContains(t, err, "process exited")
	err = processFailureError(nil, "fatal detail")
	require.ErrorContains(t, err, "fatal detail")
}

func TestConnectionManagerRetireProcessCancelsProcess(t *testing.T) {
	t.Parallel()

	stdin := newBlockingWriteCloser()
	processCtx, cancelProcess := context.WithCancel(context.Background())
	process := &processConnection{
		stdin:       stdin,
		ctx:         processCtx,
		cancel:      cancelProcess,
		done:        make(chan struct{}),
		activeTurns: newActiveTurnRegistry(),
	}
	manager := &connectionManager{
		state:   lifecycleRunning,
		current: process,
	}

	manager.retireProcess(nil, errProcessDone)
	manager.retireProcess(process, errProcessDone)
	require.Nil(t, manager.current)
	require.Same(t, process, manager.stopping)
	require.Equal(t, lifecycleClosing, manager.state)
	require.ErrorIs(t, processCtx.Err(), context.Canceled)
	select {
	case <-stdin.closed:
	default:
		t.Fatal("retiring a process did not close stdin")
	}
}

func TestConnectionManagerWaitsForRetiredProcessBeforeRestart(t *testing.T) {
	acpAgent := newHelperAgent(t, "wait", io.Discard)
	manager := acpAgent.connections
	process := newRetiringTestProcess(t, manager)
	manager.retireProcess(process, errProcessDone)
	manager.retireProcess(process, errProcessDone)

	const waiters = 4
	results := make(chan *processConnection, waiters)
	errors := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.Cleanup(cancel)
		observed := &observedContext{Context: ctx, doneCalls: make(chan struct{})}
		go func() {
			connected, err := manager.connect(observed)
			results <- connected
			errors <- err
		}()
		select {
		case <-observed.doneCalls:
		case <-time.After(time.Second):
			t.Fatal("connect did not wait for retired process")
		}
	}
	require.Equal(t, testConnectionSnapshot{
		state: lifecycleClosing, generation: 1,
	}, snapshotConnectionManager(manager))
	select {
	case <-results:
		t.Fatal("connect returned before retired process exited")
	default:
	}

	require.NoError(t, process.cmd.Process.Kill())
	var replacement *processConnection
	for i := 0; i < waiters; i++ {
		select {
		case connected := <-results:
			require.NoError(t, <-errors)
			if replacement == nil {
				replacement = connected
			} else {
				require.Same(t, replacement, connected)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("connect did not restart after retired process exited")
		}
	}
	require.Equal(t, uint64(2), replacement.generation)
	manager.retireProcess(process, errProcessDone)
	require.Same(t, replacement, manager.currentProcess())
	manager.mu.Lock()
	stopping := manager.stopping
	manager.mu.Unlock()
	require.Nil(t, stopping)
}

func TestConnectionManagerRetirementWaitHonorsTimeoutAndCancellation(t *testing.T) {
	for _, mode := range []string{"canceled", "deadline", "manager_timeout"} {
		t.Run(mode, func(t *testing.T) {
			acpAgent := newHelperAgent(t, "wait", io.Discard)
			manager := acpAgent.connections
			manager.closeTimeout = time.Second
			process := newRetiringTestProcess(t, manager)
			manager.retireProcess(process, errProcessDone)
			ctx, cancel := context.WithCancel(context.Background())
			if mode == "deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
			} else if mode == "manager_timeout" {
				manager.closeTimeout = 50 * time.Millisecond
			}
			defer cancel()
			observed := &observedContext{Context: ctx, doneCalls: make(chan struct{})}
			result := make(chan error, 1)
			go func() {
				_, err := manager.connect(observed)
				result <- err
			}()
			select {
			case <-observed.doneCalls:
			case <-time.After(time.Second):
				t.Fatal("connect did not wait for retired process")
			}
			if mode == "canceled" {
				cancel()
			}
			select {
			case err := <-result:
				if mode == "canceled" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				require.ErrorContains(t, err, "wait for retired process")
			case <-time.After(time.Second):
				t.Fatal("retirement wait ignored timeout or cancellation")
			}
			manager.mu.Lock()
			require.Nil(t, manager.current)
			require.Nil(t, manager.startup)
			require.Same(t, process, manager.stopping)
			manager.mu.Unlock()
			require.Equal(t, uint64(1), snapshotConnectionManager(manager).generation)
			require.NoError(t, process.cmd.Process.Kill())
			manager.closeTimeout = time.Second
			replacement, err := manager.connect(context.Background())
			require.NoError(t, err)
			require.Equal(t, uint64(2), replacement.generation)
		})
	}
}

func TestConnectionManagerCloseWaitsForRetiredProcess(t *testing.T) {
	acpAgent := newHelperAgent(t, "wait", io.Discard)
	manager := acpAgent.connections
	process := newRetiringTestProcess(t, manager)
	manager.retireProcess(process, errProcessDone)
	result := make(chan error, 1)
	go func() { result <- acpAgent.Close() }()
	require.Eventually(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		return manager.closed
	}, time.Second, time.Millisecond)
	select {
	case <-result:
		t.Fatal("Close returned before retired process exited")
	default:
	}
	_, err := manager.connect(context.Background())
	require.ErrorIs(t, err, errAgentClosed)
	require.NoError(t, process.cmd.Process.Kill())
	select {
	case err := <-result:
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
	case <-time.After(time.Second):
		t.Fatal("Close did not finish after retired process exited")
	}
	require.Equal(t, lifecycleStopped, snapshotConnectionManager(manager).state)
}

func TestConnectionManagerRestartWaitsForSessionCleanup(t *testing.T) {
	acpAgent := newHelperAgent(t, "wait", io.Discard)
	manager := acpAgent.connections
	process := newRetiringTestProcess(t, manager)
	// Let the process exit naturally from the manager's perspective, but hold
	// its Session cleanup to verify that exit alone does not release the barrier.
	manager.sessions.mu.Lock()
	var unlock sync.Once
	release := func() { unlock.Do(manager.sessions.mu.Unlock) }
	t.Cleanup(release)
	require.NoError(t, process.cmd.Process.Kill())
	require.Eventually(t, func() bool {
		return snapshotConnectionManager(manager).state == lifecycleClosing
	}, time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	observed := &observedContext{Context: ctx, doneCalls: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		_, err := manager.connect(observed)
		result <- err
	}()
	select {
	case <-observed.doneCalls:
	case <-time.After(time.Second):
		t.Fatal("connect did not wait for Session cleanup")
	}
	select {
	case <-result:
		t.Fatal("connect returned before Session cleanup completed")
	default:
	}
	release()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("connect did not restart after Session cleanup")
	}
	require.Equal(t, uint64(2), snapshotConnectionManager(manager).generation)
}

func TestConnectionManagerCloseReportsUnconfirmedRetiredProcess(t *testing.T) {
	acpAgent := newHelperAgent(t, "wait", io.Discard)
	manager := acpAgent.connections
	manager.closeTimeout = 50 * time.Millisecond
	process := newRetiringTestProcess(t, manager)
	manager.retireProcess(process, errProcessDone)
	result := make(chan error, 1)
	go func() { result <- acpAgent.Close() }()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualError(t, acpAgent.Close(), err.Error())
	case <-time.After(time.Second):
		t.Fatal("Close blocked indefinitely on retired process")
	}
	manager.mu.Lock()
	require.Same(t, process, manager.stopping)
	manager.mu.Unlock()
	require.Equal(t, lifecycleClosing, snapshotConnectionManager(manager).state)
	_, err := manager.connect(context.Background())
	require.ErrorIs(t, err, errAgentClosed)
}

// newRetiringTestProcess keeps a real subprocess alive after cancellation so
// that the test controls when Wait can confirm its exit.
func newRetiringTestProcess(t *testing.T, manager *connectionManager) *processConnection {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestACPHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_ACP_HELPER=1", "ACP_HELPER_MODE=hang_initialize")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	ctx, cancel := context.WithCancel(context.Background())
	process := &processConnection{
		generation: 1, cmd: cmd, stdin: stdin, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), activeTurns: newActiveTurnRegistry(),
	}
	manager.mu.Lock()
	manager.current = process
	manager.generation = 1
	manager.state = lifecycleRunning
	manager.mu.Unlock()
	go manager.wait(process)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		cancel()
		select {
		case <-process.done:
		case <-time.After(time.Second):
			t.Error("test subprocess did not exit")
		}
	})
	return process
}

type testConnectionSnapshot struct {
	state      lifecycleState
	generation uint64
	pid        int
}

func snapshotConnectionManager(manager *connectionManager) testConnectionSnapshot {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	snapshot := testConnectionSnapshot{
		state:      manager.state,
		generation: manager.generation,
	}
	if manager.current != nil && manager.current.cmd.Process != nil {
		snapshot.pid = manager.current.cmd.Process.Pid
	}
	return snapshot
}

func newHelperAgent(t *testing.T, mode string, stderr io.Writer) *ACPAgent {
	t.Helper()
	return newHelperAgentForTerminalAuth(t, mode, stderr, true)
}

func newHelperAgentForTerminalAuth(
	t *testing.T,
	mode string,
	stderr io.Writer,
	terminalAuth bool,
) *ACPAgent {
	t.Helper()
	return newHelperAgentWithOptions(t, mode, stderr, terminalAuth)
}

func newHelperAgentWithOptions(
	t *testing.T,
	mode string,
	stderr io.Writer,
	terminalAuth bool,
	extraOptions ...Option,
) *ACPAgent {
	t.Helper()
	return newHelperAgentWithConfig(
		t,
		mode,
		stderr,
		terminalAuth,
		nil,
		extraOptions...,
	)
}

func newHelperAgentWithConfig(
	t *testing.T,
	mode string,
	stderr io.Writer,
	terminalAuth bool,
	configure func(*processConfig),
	extraOptions ...Option,
) *ACPAgent {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	terminalAuthValue := "0"
	if terminalAuth {
		terminalAuthValue = "1"
	}
	config := processConfig{
		Name:    "acp-helper",
		Command: executable,
		Args:    []string{"-test.run=^TestACPHelperProcess$"},
		Env: []string{
			"GO_WANT_ACP_HELPER=1",
			"ACP_HELPER_MODE=" + mode,
			"ACP_HELPER_EXPECT_TERMINAL_AUTH=" + terminalAuthValue,
		},
		WorkDirPrefix: t.TempDir(),
	}
	if configure != nil {
		configure(&config)
	}
	options := []Option{
		WithDescription(config.Description),
		WithCommand(config.Command),
		WithArgs(config.Args...),
		WithEnv(config.Env...),
		WithWorkDirPrefix(config.WorkDirPrefix),
		WithStderrWriter(stderr),
	}
	if terminalAuth {
		options = append(options, WithTerminalAuthHandler(noopTerminalAuth))
	}
	options = append(options, extraOptions...)
	acpAgent, err := New(config.Name, options...)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = acpAgent.Close()
	})
	return acpAgent
}
