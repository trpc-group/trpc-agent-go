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
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"golang.org/x/sync/singleflight"
)

const (
	defaultCloseTimeout     = 5 * time.Second
	defaultProcessWaitDelay = time.Second
	// Let context-aware RPC waits finish before interrupting a blocked SDK write.
	defaultOperationCancelGrace = 100 * time.Millisecond
)

var (
	errAgentClosed    = errors.New("acpagent: agent is closed")
	errProcessDone    = errors.New("acpagent: process is no longer running")
	errConnectionDone = errors.New("acpagent: protocol connection is closed")
)

type lifecycleState uint8

const (
	lifecycleStopped lifecycleState = iota
	lifecycleStarting
	lifecycleRunning
	lifecycleClosing
)

type processConnection struct {
	generation           uint64
	cmd                  *exec.Cmd
	stdin                io.WriteCloser
	connection           *acpsdk.ClientSideConnection
	ctx                  context.Context
	cancel               context.CancelFunc
	done                 chan struct{}
	waitErr              error
	stderr               *processStderr
	stderrToFrameworkLog bool
	startedAt            time.Time
	agentDescriptor      acpAgentDescriptor
	authGroup            singleflight.Group
	activeTurns          *activeTurnRegistry
}

type startupAttempt struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type connectionManager struct {
	config              processConfig
	stderr              io.Writer
	closeTimeout        time.Duration
	initializeTimeout   time.Duration
	sessions            *acpSessionStore
	authSelector        AuthMethodSelector
	terminalAuthHandler TerminalAuthHandler
	metaProvider        MetaProvider
	metaObserver        MetaObserver
	extension           ExtensionMethodHandler
	stderrWriteMu       sync.Mutex

	mu      sync.Mutex
	state   lifecycleState
	current *processConnection
	// stopping blocks replacement until wait completes process and Session cleanup.
	stopping   *processConnection
	startup    *startupAttempt
	generation uint64
	closed     bool
	closeOnce  sync.Once
	closeErr   error
}

func newConnectionManager(
	config processConfig,
	stderr io.Writer,
	sessions *acpSessionStore,
	authSelector AuthMethodSelector,
	terminalAuthHandler TerminalAuthHandler,
	metaProvider MetaProvider,
	metaObserver MetaObserver,
	extension ExtensionMethodHandler,
) *connectionManager {
	return &connectionManager{
		config:              config,
		stderr:              stderr,
		closeTimeout:        defaultCloseTimeout,
		initializeTimeout:   config.InitializeTimeout,
		sessions:            sessions,
		authSelector:        authSelector,
		terminalAuthHandler: terminalAuthHandler,
		metaProvider:        metaProvider,
		metaObserver:        metaObserver,
		extension:           extension,
	}
}

func (m *connectionManager) connect(ctx context.Context) (*processConnection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errAgentClosed
		}
		if stopping := m.stopping; stopping != nil {
			m.mu.Unlock()
			if err := m.waitProcess(ctx, stopping); err != nil {
				return nil, fmt.Errorf("acpagent: wait for retired process: %w", err)
			}
			continue
		}
		if m.current != nil {
			current := m.current
			m.mu.Unlock()
			if current.disconnected() {
				m.retireDisconnectedProcess(current)
				continue
			}
			debugContext(
				ctx,
				"acpagent: reusing process",
				append(processLogFields(current), "agent", m.config.Name)...,
			)
			return current, nil
		}
		if startup := m.startup; startup != nil {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				debugContext(
					ctx,
					"acpagent: process startup wait canceled",
					"agent", m.config.Name,
				)
				return nil, ctx.Err()
			case <-startup.done:
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		startupCtx, startupCancel := context.WithTimeout(ctx, m.initializeTimeout)
		startup := &startupAttempt{
			cancel: startupCancel,
			done:   make(chan struct{}),
		}
		m.startup = startup
		m.state = lifecycleStarting
		m.mu.Unlock()
		return m.connectWithStartup(ctx, startupCtx, startup)
	}
}

func (m *connectionManager) connectWithStartup(
	ctx context.Context,
	startupCtx context.Context,
	startup *startupAttempt,
) (*processConnection, error) {
	debugContext(
		ctx,
		"acpagent: starting connection",
		"agent", m.config.Name,
	)
	defer func() {
		startup.cancel()
		m.mu.Lock()
		if m.startup == startup {
			m.startup = nil
		}
		m.mu.Unlock()
		close(startup.done)
	}()

	process, err := m.startProcess()
	if err != nil {
		m.mu.Lock()
		closed := m.closed
		if !closed {
			m.state = lifecycleStopped
		}
		m.mu.Unlock()
		if closed {
			return nil, errAgentClosed
		}
		return nil, err
	}
	stopInterrupt := m.interruptStalledOperation(startupCtx, process)
	err = m.initialize(startupCtx, process)
	stopInterrupt()
	if err != nil {
		m.stopStartedProcess(process)
		m.mu.Lock()
		closed := m.closed
		if !closed {
			m.state = lifecycleStopped
		}
		m.mu.Unlock()
		if closed {
			return nil, errAgentClosed
		}
		return nil, process.withStderr(err)
	}

	return m.publishStartedProcess(ctx, process, startupCtx)
}

func (m *connectionManager) publishStartedProcess(
	ctx context.Context,
	process *processConnection,
	startupCtx context.Context,
) (*processConnection, error) {
	if err := startupCtx.Err(); err != nil {
		m.stopStartedProcess(process)
		m.mu.Lock()
		closed := m.closed
		if !closed {
			m.state = lifecycleStopped
		}
		m.mu.Unlock()
		if closed {
			return nil, errAgentClosed
		}
		return nil, process.withStderr(err)
	}

	m.mu.Lock()
	if m.closed {
		m.state = lifecycleClosing
		m.mu.Unlock()
		m.stopStartedProcess(process)
		return nil, errAgentClosed
	}
	m.generation++
	process.generation = m.generation
	m.current = process
	m.startup = nil
	m.state = lifecycleRunning
	go m.wait(process)
	go m.monitorConnection(process)
	m.mu.Unlock()
	infoContext(
		ctx,
		"acpagent: process ready",
		append(processLogFields(process), "agent", m.config.Name)...,
	)

	return process, nil
}

func (m *connectionManager) currentProcess() *processConnection {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	current := m.current
	closed := m.closed
	m.mu.Unlock()
	if closed || current == nil {
		return nil
	}
	if current.disconnected() {
		m.retireDisconnectedProcess(current)
		return nil
	}
	return current
}

func (p *processConnection) disconnected() bool {
	if p.connection == nil {
		return false
	}
	select {
	case <-p.connection.Done():
		return true
	default:
		return false
	}
}

func (m *connectionManager) monitorConnection(process *processConnection) {
	select {
	case <-process.done:
	case <-process.connection.Done():
		// EOF commonly races with cmd.Wait. Preserve natural exit diagnostics
		// before interrupting a peer that closed its protocol but remains alive.
		if process.failureWithin(defaultOperationCancelGrace) == nil {
			m.retireDisconnectedProcess(process)
		}
	}
}

func (m *connectionManager) retireDisconnectedProcess(process *processConnection) {
	m.mu.Lock()
	if m.closed || m.current != process {
		m.mu.Unlock()
		return
	}
	m.current = nil
	m.stopping = process
	m.state = lifecycleClosing
	m.mu.Unlock()
	m.stopRetiredProcess(process, process.withStderr(errConnectionDone))
}

// interruptStalledOperation releases writes that the SDK cannot cancel through
// a request context. The operation owner must call the returned function before
// canceling its context on successful completion. A normal RPC timeout keeps
// the process alive; only an operation still blocked after the grace is retired.
func (m *connectionManager) interruptStalledOperation(
	ctx context.Context,
	process *processConnection,
) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(defaultOperationCancelGrace)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-process.ctx.Done():
			return
		case <-timer.C:
		}
		select {
		case <-done:
			return
		default:
			m.retireProcess(process, fmt.Errorf("acpagent: operation did not stop after cancellation: %w", ctx.Err()))
		}
	})
	return func() {
		close(done)
		stop()
	}
}

func (m *connectionManager) startProcess() (*processConnection, error) {
	debug(
		"acpagent: starting process",
		"agent", m.config.Name,
		"command", m.config.Command,
		"work_dir_prefix", m.config.WorkDirPrefix,
		"arg_count", len(m.config.Args),
		"env_count", len(m.config.Env),
	)
	processCtx, cancel := context.WithCancel(context.Background())
	//nolint:gosec // The executable is explicit ACP agent configuration.
	cmd := exec.CommandContext(processCtx, m.config.Command, m.config.Args...)
	cmd.Dir = m.config.WorkDirPrefix
	cmd.Env = mergeEnvironment(os.Environ(), m.config.Env)
	cmd.WaitDelay = defaultProcessWaitDelay
	var stderr *processStderr
	stderrToFrameworkLog := false
	if m.stderr != nil {
		_, stderrToFrameworkLog = m.stderr.(platformStderrWriter)
		stderr = newProcessStderr(m.config.Name, m.stderr, &m.stderrWriteMu)
		cmd.Stderr = stderr
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		err = fmt.Errorf("acpagent: create process stdin: %w", err)
		errorLog("acpagent: failed to create process stdin", "agent", m.config.Name, "error", err)
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		err = fmt.Errorf("acpagent: create process stdout: %w", err)
		errorLog("acpagent: failed to create process stdout", "agent", m.config.Name, "error", err)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		err = fmt.Errorf("acpagent: start agent process: %w", err)
		errorLog("acpagent: failed to start process", "agent", m.config.Name, "error", err)
		return nil, err
	}
	info(
		"acpagent: process started",
		"agent", m.config.Name,
		"pid", cmd.Process.Pid,
	)
	process := &processConnection{
		cmd:                  cmd,
		stdin:                stdin,
		ctx:                  processCtx,
		cancel:               cancel,
		done:                 make(chan struct{}),
		stderr:               stderr,
		stderrToFrameworkLog: stderrToFrameworkLog,
		startedAt:            time.Now(),
		activeTurns:          newActiveTurnRegistry(),
	}
	process.connection = acpsdk.NewClientSideConnection(
		&protocolClient{
			process:      process,
			sessions:     m.sessions,
			metaProvider: m.metaProvider,
			metaObserver: m.metaObserver,
			extension:    m.extension,
		},
		stdin,
		stdout,
	)
	return process, nil
}

func (m *connectionManager) wait(process *processConnection) {
	err := process.cmd.Wait()
	process.flushStderr()
	process.cancel()

	m.mu.Lock()
	process.waitErr = err
	var (
		failureErr error
		duration   time.Duration
		unexpected bool
	)
	if m.current == process || m.stopping == process {
		unexpected = m.current == process && m.state == lifecycleRunning
		failureErr = process.failureError()
		duration = time.Since(process.startedAt)
		if process.activeTurns != nil {
			process.activeTurns.failAll(failureErr)
		}
		if m.current == process {
			m.current = nil
			m.stopping = process
		}
		m.state = lifecycleClosing
	}
	m.mu.Unlock()
	if m.sessions != nil {
		m.sessions.retireProcess(process)
	}
	// Keep the replacement barrier until process and Session cleanup complete.
	m.mu.Lock()
	close(process.done)
	if m.stopping == process {
		m.stopping = nil
		m.state = lifecycleStopped
	}
	m.mu.Unlock()
	if failureErr == nil {
		return
	}
	logFailureErr := failureErr
	if !process.stderrToFrameworkLog {
		logFailureErr = processFailureError(process.waitErr, "")
	}
	fields := append(
		processLogFields(process),
		"agent", m.config.Name,
		"duration", duration,
		"error", logFailureErr,
	)
	if unexpected {
		errorContext(context.Background(), "acpagent: process exited unexpectedly", fields...)
		return
	}
	debugContext(context.Background(), "acpagent: process exited after shutdown", fields...)
}

func (m *connectionManager) stopStartedProcess(process *processConnection) {
	_ = process.stdin.Close()
	process.cancel()
	process.waitErr = process.cmd.Wait()
	process.flushStderr()
	close(process.done)
}

func (m *connectionManager) close() error {
	m.closeOnce.Do(func() {
		debugContext(context.Background(), "acpagent: closing connection", "agent", m.config.Name)
		m.mu.Lock()
		m.closed = true
		process := m.current
		if process != nil {
			m.current = nil
			m.stopping = process
		} else {
			process = m.stopping
		}
		startup := m.startup
		if process != nil || startup != nil {
			m.state = lifecycleClosing
		}
		m.mu.Unlock()

		var closeErr error
		if startup != nil {
			startup.cancel()
			closeErr = errors.Join(closeErr, m.waitStartup(startup))
		}
		if process != nil {
			closeErr = errors.Join(closeErr, m.closeProcess(process))
		}

		m.mu.Lock()
		if m.startup == nil && m.stopping == nil {
			m.state = lifecycleStopped
		}
		m.mu.Unlock()

		switch {
		case process == nil && startup == nil:
			debugContext(context.Background(), "acpagent: closed without a running process", "agent", m.config.Name)
		case process == nil:
			debugContext(context.Background(), "acpagent: closed during startup", "agent", m.config.Name)
		}
		m.closeErr = closeErr
		if closeErr != nil {
			warnContext(
				context.Background(),
				"acpagent: close connection failed",
				append(processLogFields(process), "agent", m.config.Name, "error", closeErr)...,
			)
		} else if process != nil {
			debugContext(
				context.Background(),
				"acpagent: closed process",
				append(processLogFields(process), "agent", m.config.Name)...,
			)
		}
	})
	return m.closeErr
}

func (m *connectionManager) waitStartup(startup *startupAttempt) error {
	if startup == nil {
		return nil
	}
	timer := time.NewTimer(m.closeTimeout)
	defer timer.Stop()
	select {
	case <-startup.done:
		return nil
	case <-timer.C:
		return fmt.Errorf("acpagent: close startup: %w", context.DeadlineExceeded)
	}
}

func (m *connectionManager) closeProcess(process *processConnection) error {
	stdinErr := process.stdin.Close()
	if errors.Is(stdinErr, os.ErrClosed) || errors.Is(stdinErr, io.ErrClosedPipe) {
		stdinErr = nil
	}
	timer := time.NewTimer(m.closeTimeout)
	defer timer.Stop()

	select {
	case <-process.done:
		return errors.Join(stdinErr, process.waitErr)
	case <-timer.C:
		process.cancel()
		// A stalled Wait must not make Close block indefinitely after cancellation.
		if err := m.waitProcess(context.Background(), process); err != nil {
			return errors.Join(stdinErr, fmt.Errorf("acpagent: close process: %w", err))
		}
		return errors.Join(
			stdinErr,
			fmt.Errorf("acpagent: close process: %w", context.DeadlineExceeded),
			process.waitErr,
		)
	}
}

func (m *connectionManager) waitProcess(ctx context.Context, process *processConnection) error {
	ctx, cancel := context.WithTimeout(ctx, m.closeTimeout)
	defer cancel()
	select {
	case <-process.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *connectionManager) retireProcess(process *processConnection, reason error) {
	if process == nil {
		return
	}
	m.mu.Lock()
	if m.current == process {
		m.current = nil
		m.stopping = process
		m.state = lifecycleClosing
	}
	m.mu.Unlock()

	m.stopRetiredProcess(process, reason)
}

func (m *connectionManager) stopRetiredProcess(process *processConnection, reason error) {
	if process.activeTurns != nil {
		process.activeTurns.failAll(reason)
	}
	if m.sessions != nil {
		m.sessions.retireProcess(process)
	}
	_ = process.stdin.Close()
	process.cancel()
}

func (m *connectionManager) processError(process *processConnection) error {
	if process == nil {
		return errProcessDone
	}
	select {
	case <-process.done:
		return process.failureError()
	default:
		return nil
	}
}

func (p *processConnection) failureWithin(timeout time.Duration) error {
	if p == nil {
		return errProcessDone
	}
	select {
	case <-p.done:
		return p.failureError()
	case <-time.After(timeout):
		return nil
	}
}

func mergeEnvironment(base, overrides []string) []string {
	return mergeEnvironmentForOS(
		base,
		overrides,
		environmentNamesCaseInsensitive(),
	)
}

func mergeEnvironmentForOS(
	base []string,
	overrides []string,
	caseInsensitive bool,
) []string {
	merged := append([]string(nil), base...)
	indexes := make(map[string]int, len(merged))
	for i, entry := range merged {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			indexes[normalizeEnvironmentKey(key, caseInsensitive)] = i
		}
	}
	for _, entry := range overrides {
		key, _, _ := strings.Cut(entry, "=")
		normalizedKey := normalizeEnvironmentKey(key, caseInsensitive)
		if index, ok := indexes[normalizedKey]; ok {
			merged[index] = entry
			continue
		}
		indexes[normalizedKey] = len(merged)
		merged = append(merged, entry)
	}
	return merged
}

func normalizeEnvironmentKey(key string, caseInsensitive bool) string {
	if caseInsensitive {
		return strings.ToUpper(key)
	}
	return key
}

func environmentNamesCaseInsensitive() bool {
	return runtime.GOOS == "windows"
}

func (p *processConnection) flushStderr() {
	if p == nil || p.stderr == nil {
		return
	}
	p.stderr.Flush()
}

func (p *processConnection) stderrTail() string {
	if p == nil || p.stderr == nil {
		return ""
	}
	return p.stderr.Tail()
}

func (p *processConnection) failureError() error {
	if p == nil {
		return errProcessDone
	}
	return processFailureError(p.waitErr, p.stderrTail())
}

func (p *processConnection) withStderr(err error) error {
	if err == nil {
		return nil
	}
	stderr := p.stderrTail()
	if stderr == "" {
		return err
	}
	return fmt.Errorf("%w\nacpagent stderr:\n%s", err, stderr)
}

func processFailureError(err error, stderr string) error {
	var failure error
	if err == nil {
		failure = errors.New("acpagent: process exited")
	} else {
		failure = fmt.Errorf("acpagent: process exited: %w", err)
	}
	if stderr == "" {
		return failure
	}
	return fmt.Errorf("%w\nacpagent stderr:\n%s", failure, stderr)
}
