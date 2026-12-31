//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package runner provides the core runner functionality.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/artifact"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/evolution"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/internal/errorcontent"
	"trpc.group/trpc-go/trpc-agent-go/internal/runoutcome"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/hook"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/summaryrestore"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/afteragent"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/barrier"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/flush"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/livesession"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/messageorigin"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryfork"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarytrigger"
	itransfer "trpc.group/trpc-go/trpc-agent-go/internal/transfer"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/appid"
)

// Author types for events.
const (
	authorUser = "user"

	errMsgEmptyRequestID               = "runner: empty request id"
	errMsgNilCancelFunc                = "runner: nil cancel function"
	interruptedAssistantFinishReason   = "cancelled"
	interruptedAssistantExtensionKey   = "trpc_agent.runner.interrupted_assistant"
	cancelledSessionPersistenceTimeout = time.Second
)

var (
	// ErrRunNotFound indicates that the request ID is not active anymore.
	ErrRunNotFound = errors.New("runner: request id not running")
	// ErrQueuedUserMessageUnsupported indicates that the runner does not
	// support safe-boundary user-message enqueue.
	ErrQueuedUserMessageUnsupported = errors.New(
		"runner: queued user messages unsupported",
	)
	// ErrInvalidQueuedUserMessage indicates that the message cannot be
	// inserted as a user steer message.
	ErrInvalidQueuedUserMessage = errors.New(
		"runner: queued message must be a non-empty user message",
	)
)

// Option is a function that configures a Runner.
type Option func(*Options)

// WithSessionService sets the session service to use.
func WithSessionService(service session.Service) Option {
	return func(opts *Options) {
		opts.sessionService = service
	}
}

// AgentFactory creates an agent for a single run.
//
// This enables request-scoped agent construction (for example, building the
// agent with a prompt/model/sandbox that depends on the current request).
type AgentFactory func(ctx context.Context, ro agent.RunOptions) (agent.Agent, error)

// WithMemoryService sets the memory service to use.
func WithMemoryService(service memory.Service) Option {
	return func(opts *Options) {
		opts.memoryService = service
	}
}

// WithSessionIngestor sets the session ingestor that receives completed
// session transcripts for ingestion into an external long-term memory
// platform.
//
// The name is intentionally scoped to "Session" because today the contract
// only operates on completed session transcripts. Keeping the option name
// specific leaves room for additional ingestor flavours (e.g. event-level
// or user-level) without overloading a single option.
func WithSessionIngestor(ingestor session.Ingestor) Option {
	return func(opts *Options) {
		opts.ingestor = ingestor
	}
}

func resolveMemoryReader(
	memoryService memory.Service,
	ingestor session.Ingestor,
) memory.Reader {
	if memoryService != nil {
		return memoryService
	}
	if reader, ok := ingestor.(memory.Reader); ok {
		return reader
	}
	return nil
}

// WithArtifactService sets the artifact service to use.
func WithArtifactService(service artifact.Service) Option {
	return func(opts *Options) {
		opts.artifactService = service
	}
}

// WithEvolutionService sets the evolution service that reviews
// completed sessions and extracts reusable skills.
// The caller owns the service lifecycle; Runner.Close does not close it.
func WithEvolutionService(service evolution.Service) Option {
	return func(opts *Options) {
		opts.evolutionService = service
	}
}

// WithAgent adds an agent to the runner registry for name-based lookup.
func WithAgent(name string, ag agent.Agent) Option {
	return func(opts *Options) {
		opts.agents[name] = ag
	}
}

// WithAgentFactory registers an agent factory for name-based lookup.
//
// When the runner resolves an agent name and no registered agent instance
// exists for that name, it will fall back to this factory and create a new
// agent for the current run.
func WithAgentFactory(name string, factory AgentFactory) Option {
	return func(opts *Options) {
		opts.agentFactories[name] = factory
	}
}

// WithPlugins registers plugins on the runner.
func WithPlugins(plugins ...plugin.Plugin) Option {
	return func(opts *Options) {
		opts.plugins = append(opts.plugins, plugins...)
	}
}

// WithAwaitUserReplyRouting enables one-shot next-user-turn routing from
// session state produced by agent.MarkAwaitingUserReply or the
// await_user_reply framework tool.
//
// When enabled, Runner checks session state before each user turn. If the
// previous turn persisted an await-user-reply route, Runner consumes that
// route once and starts the new run from the recorded agent instead of the
// default agent.
//
// Default: false.
func WithAwaitUserReplyRouting(enabled bool) Option {
	return func(opts *Options) {
		opts.awaitUserReplyRouting = enabled
	}
}

// WithExecutionTraceEnabled sets whether execution tracing is enabled by
// default for every run on the Runner. The default is false. A single run can
// override this default with agent.WithExecutionTraceEnabled.
func WithExecutionTraceEnabled(enabled bool) Option {
	return func(opts *Options) {
		opts.executionTraceEnabledDefault = enabled
	}
}

// WithPersistInterruptedAssistant sets the runner default for whether a
// cancelled streaming run persists already-emitted assistant text as a final
// assistant message. It also applies when LLMAgent interrupts model generation
// for queued user input, marking the persisted message with reason "user_input".
//
// The default is false to preserve cancellation semantics for callers that
// expect cancelled partial text not to affect later turns. A single run can
// override this default with agent.WithPersistInterruptedAssistant.
func WithPersistInterruptedAssistant(enabled bool) Option {
	return func(opts *Options) {
		opts.persistInterruptedAssistantDefault = enabled
	}
}

// WithCandidateSelector enables candidate selection for runner-managed agent runs.
//
// Candidate selection is automatically bypassed for execution-trace and graph
// checkpoint resume runs because candidate selection cannot safely replay those
// execution modes.
func WithCandidateSelector(
	selector CandidateSelector,
	opts ...candidateSelectOption,
) Option {
	return func(options *Options) {
		options.candidateSelector = selector
		for _, opt := range opts {
			if opt != nil {
				opt(&options.candidateSelectOptions)
			}
		}
	}
}

// Runner is the interface for running agents.
type Runner interface {
	Run(
		ctx context.Context,
		userID string,
		sessionID string,
		message model.Message,
		runOpts ...agent.RunOption,
	) (<-chan *event.Event, error)

	// Close closes the runner and releases owned resources.
	// It's safe to call Close multiple times.
	// Only resources created by the runner (not provided by user) will be closed.
	Close() error
}

// ManagedRunner extends Runner with run control APIs.
//
// RequestID is used as the run identifier.
//
// If the caller does not set a request ID via agent.WithRequestID,
// Runner will generate one and inject it into every emitted event.
type ManagedRunner interface {
	Runner

	// Cancel cancels a running invocation by request ID.
	// It returns true if a matching run was found.
	Cancel(requestID string) bool

	// RunStatus returns the current status for a running invocation.
	// It returns false when the request ID is unknown or the run completed.
	RunStatus(requestID string) (RunStatus, bool)
}

// SteerableRunner extends ManagedRunner with safe-boundary user steering.
//
// EnqueueUserMessage never mutates the session immediately. The message is
// queued and then appended by llmflow only after the current tool_call /
// tool_response boundary is complete and before the next model request.
// LLMAgent.WithInterruptOnUserMessage additionally enables preflight request
// rebuilds and uncommitted model-generation preemption; accepted tool batches
// still finish. A nil return means in-memory acceptance, not consumption or
// persistence; consumption is confirmed by the queued user-message event.
// Closed or unknown runs return ErrRunNotFound.
type SteerableRunner interface {
	ManagedRunner

	// EnqueueUserMessage queues a user message for the active request.
	EnqueueUserMessage(requestID string, message model.Message) error
}

// QueuedUserMessagesCanceler is an optional capability detected by the
// package-level CancelQueuedUserMessages helper. It is intentionally independent
// from SteerableRunner so existing steerable runner implementations remain
// compatible.
type QueuedUserMessagesCanceler interface {
	// CancelQueuedUserMessages discards user messages that are queued but not
	// yet consumed for the active request.
	CancelQueuedUserMessages(requestID string) bool
}

type queuedUserMessageEnqueuer interface {
	EnqueueUserMessage(requestID string, message model.Message) error
}

// EnqueueUserMessage queues a user message on runners that support steering.
// The helper detects the EnqueueUserMessage method directly, so custom runners
// do not need to satisfy SteerableRunner by name.
func EnqueueUserMessage(
	r Runner,
	requestID string,
	message model.Message,
) error {
	steerable, ok := r.(queuedUserMessageEnqueuer)
	if !ok {
		return ErrQueuedUserMessageUnsupported
	}
	return steerable.EnqueueUserMessage(requestID, message)
}

// CancelQueuedUserMessages discards queued user messages on runners that
// support steering.
func CancelQueuedUserMessages(r Runner, requestID string) bool {
	cancelable, ok := r.(QueuedUserMessagesCanceler)
	if !ok {
		return false
	}
	return cancelable.CancelQueuedUserMessages(requestID)
}

// RunStatus is a snapshot of a running invocation.
type RunStatus struct {
	RequestID    string
	InvocationID string
	AgentName    string
	SessionKey   session.Key
	StartedAt    time.Time
	LastEventAt  time.Time
	EventCount   int
}

// runner runs agents.
type runner struct {
	appName                            string
	defaultAgentName                   string
	agents                             map[string]agent.Agent
	agentFactories                     map[string]AgentFactory
	sessionService                     session.Service
	memoryService                      memory.Service
	ingestor                           session.Ingestor
	artifactService                    artifact.Service
	evolutionService                   evolution.Service
	pluginManager                      agent.PluginManager
	ralphLoop                          *RalphLoopConfig
	candidateSelector                  CandidateSelector
	candidateSelectOptions             candidateSelectOptions
	awaitUserReplyRouting              bool
	executionTraceEnabledDefault       bool
	persistInterruptedAssistantDefault bool

	// Resource management fields.
	ownedSessionService bool      // Indicates if sessionService was created by this runner.
	closeOnce           sync.Once // Ensures Close is called only once.

	runsMu sync.RWMutex
	runs   map[string]*runHandle
}

type runHandle struct {
	cancel context.CancelFunc
	queue  *steer.Queue

	mu     sync.RWMutex
	status RunStatus
}

// Options is the options for the Runner.
type Options struct {
	sessionService                     session.Service
	memoryService                      memory.Service
	ingestor                           session.Ingestor
	artifactService                    artifact.Service
	evolutionService                   evolution.Service
	agents                             map[string]agent.Agent
	agentFactories                     map[string]AgentFactory
	plugins                            []plugin.Plugin
	ralphLoop                          *RalphLoopConfig
	candidateSelector                  CandidateSelector
	candidateSelectOptions             candidateSelectOptions
	awaitUserReplyRouting              bool
	executionTraceEnabledDefault       bool
	persistInterruptedAssistantDefault bool
}

// newOptions creates a new Options.
func newOptions(opt ...Option) Options {
	opts := Options{
		agents:         make(map[string]agent.Agent),
		agentFactories: make(map[string]AgentFactory),
		candidateSelectOptions: candidateSelectOptions{
			attempts: defaultCandidateAttempts,
		},
	}
	for _, o := range opt {
		o(&opts)
	}
	return opts
}

// NewRunner creates a new Runner.
func NewRunner(appName string, ag agent.Agent, opts ...Option) Runner {
	options := newOptions(opts...)
	// Track if we created the session service.
	var ownedSessionService bool
	if options.sessionService == nil {
		options.sessionService = inmemory.NewSessionService()
		ownedSessionService = true
	}
	agents := options.agents
	agents[ag.Info().Name] = ag
	if options.ralphLoop != nil {
		wrapAgentsWithRalphLoop(agents, *options.ralphLoop)
	}
	var pm agent.PluginManager
	if len(options.plugins) > 0 {
		pm = plugin.MustNewManager(options.plugins...)
	}
	// Register the default agent for observability defaults.
	appid.RegisterRunner(appName, ag.Info().Name)
	// Register all runner identities for observability fallback.
	for _, a := range agents {
		appid.RegisterRunner(appName, a.Info().Name)
	}
	return &runner{
		appName:                            appName,
		defaultAgentName:                   ag.Info().Name,
		agents:                             agents,
		agentFactories:                     options.agentFactories,
		sessionService:                     options.sessionService,
		memoryService:                      options.memoryService,
		ingestor:                           options.ingestor,
		artifactService:                    options.artifactService,
		evolutionService:                   options.evolutionService,
		pluginManager:                      pm,
		ralphLoop:                          options.ralphLoop,
		candidateSelector:                  options.candidateSelector,
		candidateSelectOptions:             options.candidateSelectOptions,
		awaitUserReplyRouting:              options.awaitUserReplyRouting,
		executionTraceEnabledDefault:       options.executionTraceEnabledDefault,
		persistInterruptedAssistantDefault: options.persistInterruptedAssistantDefault,
		ownedSessionService:                ownedSessionService,
	}
}

// NewRunnerWithAgentFactory creates a Runner whose default agent is created
// on demand for each run.
//
// This is useful when agent configuration depends on the current request
// (prompt, model, sandbox instance, etc.), and you want to avoid
// initializing a heavy agent at service startup.
func NewRunnerWithAgentFactory(
	appName string,
	defaultAgentName string,
	factory AgentFactory,
	opts ...Option,
) Runner {
	options := newOptions(opts...)

	var ownedSessionService bool
	if options.sessionService == nil {
		options.sessionService = inmemory.NewSessionService()
		ownedSessionService = true
	}

	options.agentFactories[defaultAgentName] = factory

	if options.ralphLoop != nil {
		wrapAgentsWithRalphLoop(options.agents, *options.ralphLoop)
	}

	var pm agent.PluginManager
	if len(options.plugins) > 0 {
		pm = plugin.MustNewManager(options.plugins...)
	}

	appid.RegisterRunner(appName, defaultAgentName)
	for _, a := range options.agents {
		appid.RegisterRunner(appName, a.Info().Name)
	}

	return &runner{
		appName:                            appName,
		defaultAgentName:                   defaultAgentName,
		agents:                             options.agents,
		agentFactories:                     options.agentFactories,
		sessionService:                     options.sessionService,
		memoryService:                      options.memoryService,
		ingestor:                           options.ingestor,
		artifactService:                    options.artifactService,
		evolutionService:                   options.evolutionService,
		pluginManager:                      pm,
		ralphLoop:                          options.ralphLoop,
		candidateSelector:                  options.candidateSelector,
		candidateSelectOptions:             options.candidateSelectOptions,
		awaitUserReplyRouting:              options.awaitUserReplyRouting,
		executionTraceEnabledDefault:       options.executionTraceEnabledDefault,
		persistInterruptedAssistantDefault: options.persistInterruptedAssistantDefault,
		ownedSessionService:                ownedSessionService,
	}
}

// Close closes the runner and cleans up owned resources.
// It's safe to call Close multiple times.
// User-provided evolution services registered via WithEvolutionService are
// borrowed and remain owned by the caller.
func (r *runner) Close() error {
	var closeErr error
	r.closeOnce.Do(func() {
		r.cancelAllRuns()
		if r.pluginManager != nil {
			if err := r.pluginManager.Close(context.Background()); err != nil {
				closeErr = err
				log.Errorf("close plugins failed: %v", err)
			}
		}
		// Only close resources that we own (created by this runner).
		if r.ownedSessionService && r.sessionService != nil {
			if err := r.sessionService.Close(); err != nil {
				closeErr = err
				log.Errorf("close session service failed: %v", err)
			}
		}
	})
	return closeErr
}

func (r *runner) cancelAllRuns() {
	r.runsMu.Lock()
	if len(r.runs) == 0 {
		r.runsMu.Unlock()
		return
	}
	cancels := make([]context.CancelFunc, 0, len(r.runs))
	for requestID, handle := range r.runs {
		if handle != nil && handle.cancel != nil {
			cancels = append(cancels, handle.cancel)
		}
		delete(r.runs, requestID)
	}
	r.runsMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
}

// Run runs the agent.
func (r *runner) Run(
	ctx context.Context,
	userID string,
	sessionID string,
	message model.Message,
	runOpts ...agent.RunOption,
) (out <-chan *event.Event, err error) {
	requestStartedAt := time.Now().UTC()
	if message.Role == "" && model.HasPayload(message) {
		log.WarnfContext(
			ctx,
			"runner.Run received a message with empty role; defaulting to user",
		)
		message.Role = model.RoleUser
	}

	ro := agent.RunOptions{
		RequestID:             uuid.NewString(),
		ExecutionTraceEnabled: r.executionTraceEnabledDefault,
	}
	for _, opt := range runOpts {
		opt(&ro)
	}
	if ro.RequestID == "" {
		ro.RequestID = uuid.NewString()
	}
	r.applyRunnerRunDefaults(&ro)
	globalAfterRun := prepareGlobalAfterRunState()
	var executionTraceInput *trace.Snapshot
	if ro.ExecutionTraceEnabled {
		executionTraceInput = executionTraceInputSnapshot(message, ro)
	}

	// Resolve per-request app name override. When the caller provides an
	// AppName via RunOption, it takes precedence over the runner default so
	// that a single runner can isolate session/memory data across projects.
	effectiveAppName := r.appName
	if ro.AppName != "" {
		effectiveAppName = ro.AppName
	}
	ctx, runSpan, runStarted := startRunnerRunOptionsLatencySpan(
		ctx,
		ro,
		runnerLatencySpanRun,
		runnerRunAttrs(effectiveAppName, userID, sessionID, message, ro)...,
	)
	defer func() {
		finishRunnerLatencySpan(runSpan, runStarted, err)
	}()

	execCtx, execCancel := r.newExecutionContext(ctx, ro)
	execCtx = summarytrigger.ContextWithRequestStart(
		execCtx,
		summarytrigger.RequestStart{
			RequestID: ro.RequestID,
			StartedAt: requestStartedAt,
		},
	)

	// Resolve or create the session for this user and conversation.
	sessionKey := session.Key{
		AppName:   effectiveAppName,
		UserID:    userID,
		SessionID: sessionID,
	}

	sessionCtx, sessionSpan, sessionStarted := startRunnerRunOptionsLatencySpan(
		execCtx,
		ro,
		runnerLatencySpanGetSession,
		runnerSessionAttrs(sessionKey, nil)...,
	)
	sessionCtx = summaryrestore.ContextWithFilterKey(
		sessionCtx,
		sessionRestoreFilterKey(effectiveAppName, ro),
	)
	sessionCtx, loadedHistory := hook.WithLoadedHistoryCapture(sessionCtx, sessionKey)
	sess, err := r.getOrCreateSession(sessionCtx, ro, sessionKey)
	if sessionStarted && sess != nil {
		sessionSpan.SetAttributes(runnerSessionAttrs(sessionKey, sess)...)
	}
	finishRunnerLatencySpan(sessionSpan, sessionStarted, err)
	if err != nil {
		execCancel()
		return nil, err
	}

	awaitCtx, awaitSpan, awaitStarted := startRunnerRunOptionsLatencySpan(
		execCtx,
		ro,
		runnerLatencySpanAwaitRoute,
	)
	ro, awaitUserReplyRootName, awaitUserReplyLookupPath, err := r.applyAwaitUserReplyRoute(
		awaitCtx,
		sessionKey,
		sess,
		message,
		ro,
	)
	finishRunnerLatencySpan(awaitSpan, awaitStarted, err)
	if err != nil {
		execCancel()
		return nil, err
	}

	selectCtx, selectSpan, selectStarted := startRunnerRunOptionsLatencySpan(
		execCtx,
		ro,
		runnerLatencySpanSelectAgent,
	)
	ag, err := r.selectAgentForRun(selectCtx, ro)
	if selectStarted && ag != nil {
		selectSpan.SetAttributes(attribute.String("runner.agent", ag.Info().Name))
	}
	finishRunnerLatencySpan(selectSpan, selectStarted, err)
	if err != nil {
		execCancel()
		return nil, err
	}
	resolveCtx, resolveSpan, resolveStarted := startRunnerRunOptionsLatencySpan(
		execCtx,
		ro,
		runnerLatencySpanResolveMessages,
	)
	invocationMessage, persistedCurrentTurnMessages, err := r.resolveCurrentTurnMessages(
		resolveCtx,
		effectiveAppName,
		userID,
		sessionID,
		message,
		ro,
	)
	if resolveStarted {
		resolveSpan.SetAttributes(
			attribute.Int(
				"runner.messages.persisted_current_turn",
				len(persistedCurrentTurnMessages),
			),
		)
	}
	finishRunnerLatencySpan(resolveSpan, resolveStarted, err)
	if err != nil {
		execCancel()
		return nil, err
	}

	invocation := r.newRunInvocation(
		sess,
		invocationMessage,
		ag,
		ro,
		effectiveAppName,
		awaitUserReplyRootName,
		awaitUserReplyLookupPath,
	)
	summaryview.AttachLoadedHistory(invocation, loadedHistory.History())
	globalAfterRun.attach(invocation)
	currentTurnSession, err := sessionroute.ResolveCurrentTurnSession(
		execCtx,
		r.sessionService,
		sess,
		ag,
	)
	if err != nil {
		execCancel()
		return nil, err
	}

	queuedUserMessages := r.attachRunSteering(invocation, ag)
	eventReceipts := receipt.NewTracker()
	receipt.Attach(invocation, eventReceipts)
	persistedEvents := &eventPersistenceDeduper{}

	registerCtx, registerSpan, registerStarted := startRunnerLatencySpan(
		execCtx,
		invocation,
		runnerLatencySpanRegisterRun,
		runnerInvocationAttrs(invocation)...,
	)
	handle, err := r.registerRun(
		ro.RequestID,
		RunStatus{
			RequestID:    ro.RequestID,
			InvocationID: invocation.InvocationID,
			AgentName:    ag.Info().Name,
			SessionKey:   sessionKey,
			StartedAt:    time.Now(),
		},
		execCancel,
		queuedUserMessages,
	)
	finishRunnerLatencySpan(registerSpan, registerStarted, err)
	_ = registerCtx
	if err != nil {
		execCancel()
		return nil, err
	}

	persistCtx, persistSpan, persistStarted := startRunnerLatencySpan(
		execCtx,
		invocation,
		runnerLatencySpanPersistTurn,
		runnerSessionAttrs(sessionKey, currentTurnSession)...,
	)
	if err := r.persistCurrentTurnMessages(
		persistCtx,
		currentTurnSession,
		invocation,
		ag,
		message,
		persistedCurrentTurnMessages,
		ro,
	); err != nil {
		finishRunnerLatencySpan(persistSpan, persistStarted, err)
		receipt.Clear(invocation)
		steer.Clear(invocation)
		r.unregisterRun(ro.RequestID)
		execCancel()
		return nil, err
	}
	finishRunnerLatencySpan(persistSpan, persistStarted, nil)

	// Ensure the invocation can be accessed by downstream components (e.g., tools)
	// by embedding it into the context. This is necessary for tools like
	// transfer_to_agent that rely on agent.InvocationFromContext(ctx).
	execCtx = agent.NewInvocationContext(execCtx, invocation)
	execCtx = graph.WithGraphCompletionCapture(execCtx)

	// Create flush channel and attach flusher before agent.Run to ensure cloned invocations inherit it.
	flushChan := make(chan *flush.FlushRequest)
	flush.Attach(execCtx, invocation, flushChan)
	r.attachSessionAppenderWithDeduper(invocation, sess, persistedEvents)
	// Expose the live session pointer so that downstream components (such
	// as AgentTool sub-agents) can restore it after the function-call
	// processor clones the session for state-delta isolation.
	livesession.Attach(invocation, sess)
	barrier.Enable(invocation)

	// Run the agent and get the event channel.
	startCtx, startSpan, startStarted := startRunnerLatencySpan(
		execCtx,
		invocation,
		runnerLatencySpanStartAgent,
		runnerInvocationAttrs(invocation)...,
	)
	agentEventCh, err := agent.RunWithPlugins(startCtx, invocation, ag)
	finishRunnerLatencySpan(startSpan, startStarted, err)
	if err != nil {
		r.persistAgentRunError(execCtx, currentTurnSession, invocation, ag, err)
		receipt.Clear(invocation)
		steer.Clear(invocation)
		r.unregisterRun(ro.RequestID)
		execCancel()
		invocation.CleanupNotice(execCtx)
		return nil, err
	}
	executionTraceInput = resolveExecutionTraceInvocationInputSnapshot(invocation, executionTraceInput)

	// Process the agent events and emit them to the output channel.
	return r.processAgentEventsWithDeduper(
		execCtx,
		sess,
		invocation,
		agentEventCh,
		flushChan,
		handle,
		executionTraceInput,
		globalAfterRun,
		persistedEvents,
	), nil
}

func (r *runner) newRunInvocation(
	sess *session.Session,
	message model.Message,
	ag agent.Agent,
	ro agent.RunOptions,
	effectiveAppName string,
	awaitUserReplyRootName string,
	awaitUserReplyLookupPath string,
) *agent.Invocation {
	eventFilterKey := sessionRestoreFilterKey(effectiveAppName, ro)
	invocationOpts := []agent.InvocationOptions{
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(r.sessionService),
		agent.WithInvocationMessage(message),
		agent.WithInvocationAgent(ag),
		agent.WithInvocationRunOptions(ro),
		agent.WithInvocationStructuredOutput(ro.StructuredOutput),
		agent.WithInvocationStructuredOutputType(ro.StructuredOutputType),
		agent.WithInvocationMemoryService(r.memoryService),
		agent.WithInvocationArtifactService(r.artifactService),
		agent.WithInvocationEventFilterKey(eventFilterKey),
		agent.WithInvocationPlugins(combineRunPlugins(r.pluginManager, ro.Plugins)),
	}
	if awaitUserReplyLookupPath != "" {
		invocationOpts = append(
			invocationOpts,
			agent.WithInvocationBranch(awaitUserReplyLookupPath),
		)
	}
	invocation := agent.NewInvocation(invocationOpts...)
	invocation.MemoryReader = resolveMemoryReader(r.memoryService, r.ingestor)
	if rootLookupName := r.selectedRootLookupName(
		ro,
		awaitUserReplyRootName,
	); rootLookupName != "" {
		agent.SetAwaitUserReplyRootLookupName(invocation, rootLookupName)
	}
	return invocation
}

func sessionRestoreFilterKey(effectiveAppName string, ro agent.RunOptions) string {
	if ro.EventFilterKey != "" {
		return ro.EventFilterKey
	}
	return effectiveAppName
}

func (r *runner) attachSessionAppender(
	invocation *agent.Invocation,
	defaultSession *session.Session,
) {
	r.attachSessionAppenderWithDeduper(invocation, defaultSession, nil)
}

func (r *runner) attachSessionAppenderWithDeduper(
	invocation *agent.Invocation,
	defaultSession *session.Session,
	deduper *eventPersistenceDeduper,
) {
	appender.Attach(invocation, func(ctx context.Context, e *event.Event) error {
		if e == nil {
			return nil
		}
		if appender.IsActiveDispatch(ctx) && deduper != nil {
			return r.persistActiveFallbackEvent(ctx, invocation, defaultSession, e, deduper)
		}
		persistSession, ok := sessionroute.RouteEvent(invocation, e)
		if !ok || persistSession == nil {
			persistSession = defaultSession
		}
		appendFn := func() error {
			appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
				ctx,
				invocation,
				runnerLatencySpanPersistEvent,
				runnerEventAttrs(e)...,
			)
			err := r.sessionService.AppendEvent(appendCtx, persistSession, e)
			finishRunnerLatencySpan(appendSpan, appendStarted, err)
			return err
		}
		if deduper == nil {
			return appendFn()
		}
		return deduper.do(ctx, appender.DedupeKey(ctx, e.ID), appendFn)
	})
}

func (r *runner) persistAgentRunError(
	ctx context.Context,
	currentTurnSession *session.Session,
	invocation *agent.Invocation,
	ag agent.Agent,
	runErr error,
) {
	persistCtx, cancel := sessionPersistenceContext(ctx)
	defer cancel()
	errorEvent := event.NewErrorEvent(
		invocation.InvocationID,
		ag.Info().Name,
		agentRunErrorType(ctx, runErr),
		runErr.Error(),
	)
	agent.InjectIntoEvent(invocation, errorEvent)
	ensureErrorEventContent(errorEvent)
	errorEvent = r.applyEventPlugins(persistCtx, invocation, errorEvent)
	appendErr := r.sessionService.AppendEvent(
		persistCtx,
		currentTurnSession,
		errorEvent,
	)
	if appendErr != nil {
		log.Errorf("failed to append agent run error event: %v", appendErr)
	}
}

func agentRunErrorType(ctx context.Context, runErr error) string {
	if isAgentRunCancellationError(ctx, runErr) {
		return model.ErrorTypeCancelled
	}
	return model.ErrorTypeRunError
}

func isAgentRunCancellationError(ctx context.Context, runErr error) bool {
	if errors.Is(runErr, context.Canceled) ||
		errors.Is(runErr, context.DeadlineExceeded) {
		return true
	}
	if ctx == nil || ctx.Err() == nil {
		return false
	}
	cause := context.Cause(ctx)
	return errors.Is(runErr, cause) || errors.Is(cause, runErr)
}

func (r *runner) applyRunnerRunDefaults(ro *agent.RunOptions) {
	if ro == nil || ro.PersistInterruptedAssistant != nil {
		return
	}
	persistInterruptedAssistant := r.persistInterruptedAssistantDefault
	ro.PersistInterruptedAssistant = &persistInterruptedAssistant
}

// seedSessionHistory persists caller-supplied history messages into an empty
// session so that subsequent turns and tool calls build on the same canonical
// transcript. It is a no-op when no messages are provided or the session
// already contains events.
func (r *runner) seedSessionHistory(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	ag agent.Agent,
	message model.Message,
	ro agent.RunOptions,
) (bool, error) {
	if len(ro.Messages) == 0 || sess.GetEventCount() != 0 {
		return false, nil
	}
	messages := pendingSeedMessages(
		ro.Messages,
		coveredSeedUserMessageIndex(message, ro.Messages),
	)
	if err := r.appendMessagesAsSessionEvents(
		ctx,
		sess,
		invocation,
		ag,
		messages,
	); err != nil {
		return false, err
	}
	return true, nil
}

type pendingSessionMessage struct {
	message       model.Message
	seededHistory bool
	currentTurn   bool
}

// appendSessionMessages persists messages into the session transcript in the
// provided order.
func (r *runner) appendSessionMessages(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	ag agent.Agent,
	messages []model.Message,
) error {
	pending := make([]pendingSessionMessage, 0, len(messages))
	for _, message := range messages {
		pending = append(pending, pendingSessionMessage{
			message:     message,
			currentTurn: true,
		})
	}
	return r.appendMessagesAsSessionEvents(ctx, sess, invocation, ag, pending)
}

// appendMessagesAsSessionEvents persists messages into session events in the
// provided order.
func (r *runner) appendMessagesAsSessionEvents(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	ag agent.Agent,
	messages []pendingSessionMessage,
) error {
	var idIndex *sessionEventIDIndex
	if shouldTrackInitialTurnEvents(invocation, ag) {
		idIndex = newSessionEventIDIndex(sess)
	}
	for _, pending := range messages {
		msg := pending.message
		author := ag.Info().Name
		if msg.Role == model.RoleUser {
			author = authorUser
		}
		current := msg
		evt := event.NewResponseEvent(
			invocation.InvocationID,
			author,
			&model.Response{Done: false, Choices: []model.Choice{{Index: 0, Message: current}}},
		)
		agent.InjectIntoEvent(invocation, evt)
		var err error
		evt, err = r.appendInitialTurnEventWithIndex(
			ctx,
			sess,
			invocation,
			ag,
			evt,
			pending.currentTurn,
			pending.seededHistory,
			idIndex,
		)
		if err != nil {
			return err
		}
		if pending.seededHistory {
			messageorigin.MarkSeedHistory(invocation, evt.ID)
		}
		if pending.currentTurn {
			messageorigin.MarkCurrentTurn(invocation, evt.ID)
		}
	}
	return nil
}

// appendIncomingMessage appends the user's incoming message to the session
// when it carries a payload and is not already covered by the seeded history.
func (r *runner) appendIncomingMessage(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	ag agent.Agent,
	message model.Message,
	ro agent.RunOptions,
	historySeeded bool,
) error {
	if !model.HasPayload(message) {
		return nil
	}
	if historySeeded && !shouldAppendUserMessage(message, ro.Messages) {
		return nil
	}
	evt := event.NewResponseEvent(
		invocation.InvocationID,
		authorUser,
		&model.Response{Done: false, Choices: []model.Choice{{Index: 0, Message: message}}},
	)
	agent.InjectIntoEvent(invocation, evt)
	_, err := r.appendInitialTurnEventWithIndex(ctx, sess, invocation, ag, evt, true, false, nil)
	return err
}

func (r *runner) appendInitialTurnEventWithIndex(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	ag agent.Agent,
	evt *event.Event,
	required bool,
	seededHistory bool,
	idIndex *sessionEventIDIndex,
) (*event.Event, error) {
	if !shouldTrackInitialTurnEvents(invocation, ag) {
		evt = r.applyEventPlugins(ctx, invocation, evt)
		if err := r.sessionService.AppendEvent(ctx, sess, evt); err != nil {
			return nil, err
		}
		return evt, nil
	}
	trackInitial := required || seededHistory
	rawNeedsHistory := required || eventRequiresSessionHistory(evt)
	expected := snapshotEventHistoryExpectation(evt, rawNeedsHistory)
	if !steer.Enabled(invocation) {
		return r.appendInitialTurnEventDefault(ctx, sess, invocation, evt, trackInitial, expected, idIndex)
	}
	return r.appendInitialTurnEventActive(ctx, sess, invocation, evt, trackInitial, expected, idIndex)
}

func (r *runner) appendInitialTurnEventDefault(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	evt *event.Event,
	trackInitial bool,
	expected eventHistoryExpectation,
	idIndex *sessionEventIDIndex,
) (*event.Event, error) {
	evt = r.applyEventPlugins(ctx, invocation, evt)
	var preErr error
	var publicID, reqID, invID string
	if evt != nil {
		publicID = evt.ID
		reqID = evt.RequestID
		invID = evt.InvocationID
	}
	if trackInitial {
		preErr = validateInitialTurnEventAfterPluginsWithIndex(sess, idIndex, evt, expected)
	}
	if err := r.sessionService.AppendEvent(ctx, sess, evt); err != nil {
		return nil, err
	}
	if trackInitial {
		recordRequiredInitialEvent(invocation, requiredInitialEvent{
			sess:         sess,
			eventID:      publicID,
			requestID:    reqID,
			invocationID: invID,
			expectation:  expected,
			err:          preErr,
		})
	}
	return evt, nil
}

func (r *runner) appendInitialTurnEventActive(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	evt *event.Event,
	trackInitial bool,
	expected eventHistoryExpectation,
	idIndex *sessionEventIDIndex,
) (*event.Event, error) {
	originalID := ""
	if evt != nil {
		originalID = evt.ID
	}
	var err error
	evt, err = r.applyEventPluginsStrict(ctx, invocation, evt)
	if err != nil {
		return nil, err
	}
	if evt == nil {
		return nil, fmt.Errorf("required initial turn input filtered by plugin: %s", originalID)
	}
	publicID := evt.ID
	reqID := evt.RequestID
	invID := evt.InvocationID
	if trackInitial {
		if err := validateInitialTurnEventAfterPluginsWithIndex(sess, idIndex, evt, expected); err != nil {
			return nil, err
		}
	}
	probe := hook.NewAppendAttemptProbe(sess, evt)
	if trackInitial {
		probe.SetPreFinalValidator(newInitialEventPreFinalValidatorWithIndex(
			sess,
			idIndex,
			publicID,
			reqID,
			invID,
			expected,
		))
	}
	probedCtx := hook.WithAppendAttemptProbe(ctx, probe)
	if err := r.sessionService.AppendEvent(probedCtx, sess, evt); err != nil {
		return nil, err
	}
	if err := probe.ValidationErr(); err != nil {
		return nil, err
	}
	if !trackInitial {
		return evt, nil
	}
	if expected.needsHistory {
		if probe.Observed() && !probe.EnteredFinal() {
			return nil, fmt.Errorf("required initial turn input skipped by session hook: %s", publicID)
		}
		if evt.ID != publicID {
			return nil, fmt.Errorf("session hook altered initial turn input ID from %q to %q", publicID, evt.ID)
		}
		req := requiredInitialEvent{
			sess:         sess,
			eventID:      publicID,
			requestID:    reqID,
			invocationID: invID,
			expectation:  expected,
		}
		if _, found := findVerifiedSessionEventIndex(req); !found {
			return nil, fmt.Errorf("required initial turn input missing from session: %s", publicID)
		}
		recordRequiredInitialEvent(invocation, req)
	}
	return evt, nil
}

func (r *runner) Cancel(requestID string) bool {
	cancel := r.lookupCancel(requestID)
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

func (r *runner) RunStatus(requestID string) (RunStatus, bool) {
	handle := r.lookupRun(requestID)
	if handle == nil {
		return RunStatus{}, false
	}
	handle.mu.RLock()
	defer handle.mu.RUnlock()
	return handle.status, true
}

func (r *runner) EnqueueUserMessage(
	requestID string,
	message model.Message,
) error {
	if requestID == "" {
		return fmt.Errorf(errMsgEmptyRequestID)
	}

	message, err := normalizeQueuedUserMessage(message)
	if err != nil {
		return err
	}

	handle := r.lookupRun(requestID)
	if handle == nil {
		return ErrRunNotFound
	}
	if handle.queue == nil || !handle.queue.Enqueue(message) {
		return ErrRunNotFound
	}
	return nil
}

func (r *runner) CancelQueuedUserMessages(requestID string) bool {
	handle := r.lookupRun(requestID)
	if handle == nil || handle.queue == nil {
		return false
	}
	handle.queue.Discard()
	return true
}

func (r *runner) newExecutionContext(
	ctx context.Context,
	ro agent.RunOptions,
) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}

	timeout := ro.MaxRunDuration
	hasTimeout := timeout > 0
	deadline, ok := ctx.Deadline()
	if ok {
		remaining := time.Until(deadline)
		if remaining < 0 {
			remaining = 0
		}
		if !hasTimeout || remaining < timeout {
			timeout = remaining
		}
		hasTimeout = true
	}

	execCtx := agent.CloneContext(ctx)
	if ro.DetachedCancel {
		execCtx = context.WithoutCancel(execCtx)
	}
	if hasTimeout {
		return context.WithTimeout(execCtx, timeout)
	}
	return context.WithCancel(execCtx)
}

func (r *runner) registerRun(
	requestID string,
	status RunStatus,
	cancel context.CancelFunc,
	queue *steer.Queue,
) (*runHandle, error) {
	if requestID == "" {
		return nil, fmt.Errorf(errMsgEmptyRequestID)
	}
	if cancel == nil {
		return nil, fmt.Errorf(errMsgNilCancelFunc)
	}

	r.runsMu.Lock()
	defer r.runsMu.Unlock()
	if r.runs == nil {
		r.runs = make(map[string]*runHandle)
	}
	if _, ok := r.runs[requestID]; ok {
		return nil, fmt.Errorf(
			"runner: request id %q already running",
			requestID,
		)
	}
	handle := &runHandle{
		cancel: cancel,
		queue:  queue,
		status: status,
	}
	r.runs[requestID] = handle
	return handle, nil
}

func (r *runner) unregisterRun(requestID string) {
	if requestID == "" {
		return
	}
	r.runsMu.Lock()
	defer r.runsMu.Unlock()
	delete(r.runs, requestID)
}

func (r *runner) lookupRun(requestID string) *runHandle {
	if requestID == "" {
		return nil
	}
	r.runsMu.RLock()
	defer r.runsMu.RUnlock()
	return r.runs[requestID]
}

func (r *runner) lookupCancel(requestID string) context.CancelFunc {
	handle := r.lookupRun(requestID)
	if handle == nil {
		return nil
	}
	return handle.cancel
}

// selectAgentForRun resolves the selected agent and validates capabilities
// that must be known before the invocation is constructed.
func (r *runner) selectAgentForRun(
	ctx context.Context,
	ro agent.RunOptions,
) (agent.Agent, error) {
	ag, err := r.selectAgent(ctx, ro)
	if err != nil {
		return nil, fmt.Errorf("select agent: %w", err)
	}
	if len(ro.SkillLoads) == 0 {
		return ag, nil
	}
	support, ok := ag.(agent.InvocationSkillLoadSupport)
	if !ok || !support.SupportsInvocationSkillLoads() {
		return ag, fmt.Errorf(
			"%w: %s",
			agent.ErrSkillLoadingUnsupported,
			ag.Info().Name,
		)
	}
	return ag, nil
}

// resolveAgent decides which agent to use for this run.
func (r *runner) selectAgent(
	ctx context.Context,
	ro agent.RunOptions,
) (agent.Agent, error) {
	if ro.Agent != nil {
		selected := r.wrapSelectedAgent(ro.Agent)
		appid.RegisterRunner(r.appName, selected.Info().Name)
		return selected, nil
	}

	agentName := r.defaultAgentName
	if ro.AgentByName != "" {
		agentName = ro.AgentByName
	}

	if ag, ok, err := r.loadRegisteredAgent(ctx, agentName, ro); err != nil {
		return nil, err
	} else if ok {
		selected := r.wrapSelectedAgent(ag)
		appid.RegisterRunner(r.appName, selected.Info().Name)
		return selected, nil
	}
	return nil, fmt.Errorf("runner: agent %q not found", agentName)
}

func (r *runner) selectedRootLookupName(
	ro agent.RunOptions,
	awaitUserReplyRootName string,
) string {
	if awaitUserReplyRootName != "" {
		return awaitUserReplyRootName
	}
	if ro.Agent != nil {
		return ""
	}
	if ro.AgentByName != "" {
		return ro.AgentByName
	}
	return r.defaultAgentName
}

func (r *runner) wrapSelectedAgent(ag agent.Agent) agent.Agent {
	if ag == nil {
		return nil
	}
	selected := ag
	if r.ralphLoop != nil {
		selected = wrapAgentWithRalphLoop(selected, *r.ralphLoop)
	}
	if r.candidateSelector != nil {
		selected = wrapAgentWithCandidateSelector(
			selected,
			r.candidateSelector,
			r.candidateSelectOptions,
		)
	}
	return selected
}

// getOrCreateSession returns an existing session or creates a new one.
func (r *runner) getOrCreateSession(
	ctx context.Context,
	ro agent.RunOptions,
	key session.Key,
) (*session.Session, error) {
	readCtx, readSpan, readStarted := startRunnerRunOptionsLatencySpan(
		ctx,
		ro,
		runnerLatencySpanSessionRead,
		runnerSessionAttrs(key, nil)...,
	)
	sess, err := r.sessionService.GetSession(readCtx, key)
	if readStarted {
		readSpan.SetAttributes(
			attribute.Bool(runnerAttrSessionHit, err == nil && sess != nil),
		)
		if sess != nil {
			readSpan.SetAttributes(runnerSessionAttrs(key, sess)...)
		}
	}
	finishRunnerLatencySpan(readSpan, readStarted, err)
	if err != nil {
		return nil, err
	}
	if sess != nil {
		return sess, nil
	}
	createCtx, createSpan, createStarted := startRunnerRunOptionsLatencySpan(
		ctx,
		ro,
		runnerLatencySpanSessionCreate,
		runnerSessionAttrs(key, nil)...,
	)
	sess, err = r.sessionService.CreateSession(
		createCtx,
		key,
		session.StateMap{},
	)
	if createStarted && sess != nil {
		createSpan.SetAttributes(runnerSessionAttrs(key, sess)...)
	}
	finishRunnerLatencySpan(createSpan, createStarted, err)
	return sess, err
}

// eventLoopContext bundles all channels and state required by the event loop.
type eventLoopContext struct {
	sess                               *session.Session
	invocation                         *agent.Invocation
	agentEventCh                       <-chan *event.Event
	flushChan                          chan *flush.FlushRequest
	processedEventCh                   chan *event.Event
	runHandle                          *runHandle
	baselineFinalResponseID            string
	priorAssistantResponseIDs          map[string]struct{}
	finalStateDelta                    map[string][]byte
	finalChoices                       []model.Choice
	fallbackChoices                    []model.Choice
	fallbackResponseID                 string
	fallbackStateDelta                 map[string][]byte
	finalError                         *model.ResponseError
	executionTraceInput                *trace.Snapshot
	globalAfterRun                     *globalAfterRunState
	graphCompletionSeen                bool
	freshAssistantContentProduced      bool
	persistedAssistantResponseIDs      map[string]struct{}
	persistedAssistantChoiceSignatures map[string]struct{}
	emittedAssistantChoiceSignatures   map[string]struct{}
	visibleCompletionResponseIDs       map[string]struct{}
	visibleCompletionChoiceSignatures  map[string]struct{}
	persistedEvents                    eventPersistenceDeduper
	sharedPersistedEvents              *eventPersistenceDeduper
	verifiedInitialInputs              bool
	transferReplies                    map[string]itransfer.Reply
	transferFailed                     bool
	sawTerminalError                   bool
	steerPluginRejected                bool
	streamFilter                       graph.StreamModeFilter
	interruptedAssistants              map[string]*interruptedAssistantAccumulator
	interruptedAssistantSequence       int64
	// emittedAssistantResponseIDs tracks response IDs that already produced a
	// non-partial assistant message event during this run.
	//
	// It is used to avoid echoing the same final assistant message again in the
	// runner-completion event when graph final model responses are emitted.
	emittedAssistantResponseIDs map[string]struct{}

	processedEventCount int
	partialEventCount   int
	doneEventCount      int
	errorEventCount     int
	emittedEventCount   int
	detailSpanCount     int
}

func (l *eventLoopContext) persistenceDeduper() *eventPersistenceDeduper {
	if l != nil && l.sharedPersistedEvents != nil {
		return l.sharedPersistedEvents
	}
	if l == nil {
		return nil
	}
	return &l.persistedEvents
}

// eventPersistenceDeduper coordinates event persistence within one runner
// event loop. Successful IDs remain recorded for the loop lifetime, while a
// failed append releases the ID so another delivery can retry it. A panicking
// append settles waiters with an error and is not retried.
type eventPersistenceDeduper struct {
	mu sync.Mutex
	// records tracks in-flight and completed persistence by event ID. A nil
	// record marks an event that was persisted successfully.
	records map[string]*eventPersistenceRecord
	// plugins coordinates single-flight OnEvent plugin execution and snapshot
	// reuse between Runner's normal event loop and active-steering fallbacks.
	plugins map[string]*pluginCoordRecord
}

type eventPersistenceRecord struct {
	done     chan struct{}
	panicked bool
	terminal bool
	err      error
}

func (d *eventPersistenceDeduper) start(
	ctx context.Context,
	eventID string,
) (record *eventPersistenceRecord, proceed bool) {
	record, proceed, _, _ = d.startStatus(ctx, eventID)
	return record, proceed
}

func (d *eventPersistenceDeduper) startStatus(
	ctx context.Context,
	eventID string,
) (record *eventPersistenceRecord, proceed bool, alreadyPersisted bool, err error) {
	if d == nil || eventID == "" {
		return nil, true, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		d.mu.Lock()
		if d.records == nil {
			d.records = make(map[string]*eventPersistenceRecord)
		}
		record, ok := d.records[eventID]
		if !ok {
			record = &eventPersistenceRecord{}
			d.records[eventID] = record
			d.mu.Unlock()
			return record, true, false, nil
		}
		if record == nil {
			d.mu.Unlock()
			return nil, false, true, nil
		}
		if record.panicked || record.terminal {
			termErr := record.err
			d.mu.Unlock()
			return nil, false, false, termErr
		}
		if record.done == nil {
			record.done = make(chan struct{})
		}
		done := record.done
		d.mu.Unlock()

		select {
		case <-done:
		case <-ctx.Done():
			return nil, false, false, ctx.Err()
		}
	}
}

func (d *eventPersistenceDeduper) finish(
	eventID string,
	record *eventPersistenceRecord,
	persisted bool,
) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.records[eventID] != record {
		return
	}
	if persisted {
		d.records[eventID] = nil
	} else {
		delete(d.records, eventID)
	}
	if record.done != nil {
		close(record.done)
	}
}

func (d *eventPersistenceDeduper) finishPanicked(
	eventID string,
	record *eventPersistenceRecord,
	err error,
) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.records[eventID] != record {
		return
	}
	record.panicked = true
	record.err = err
	if record.done != nil {
		close(record.done)
	}
}

func (d *eventPersistenceDeduper) do(
	ctx context.Context,
	eventID string,
	fn func() error,
) (err error) {
	record, proceed, _, startErr := d.startStatus(ctx, eventID)
	if startErr != nil {
		return startErr
	}
	if !proceed {
		return nil
	}
	returned := false
	if record != nil {
		defer func() {
			if !returned {
				d.finishPanicked(eventID, record, fmt.Errorf("event persistence callback panicked: %s", eventID))
				return
			}
			d.finish(eventID, record, err == nil)
		}()
	}
	err = fn()
	returned = true
	return err
}

type interruptedAssistantAccumulator struct {
	sess                               *session.Session
	sequence                           int64
	responseID                         string
	author                             string
	invocationID                       string
	parentInvocationID                 string
	branch                             string
	filterKey                          string
	requestID                          string
	created                            int64
	choiceContent                      map[int]*strings.Builder
	persistedAssistantResponseIDs      map[string]struct{}
	persistedAssistantChoiceSignatures map[string]struct{}
}

// processAgentEvents consumes agent events, persists to session, and emits.
func (r *runner) processAgentEvents(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	agentEventCh <-chan *event.Event,
	flushChan chan *flush.FlushRequest,
	handle *runHandle,
	executionTraceInput *trace.Snapshot,
	globalAfterRun *globalAfterRunState,
) chan *event.Event {
	return r.processAgentEventsWithDeduper(
		ctx,
		sess,
		invocation,
		agentEventCh,
		flushChan,
		handle,
		executionTraceInput,
		globalAfterRun,
		nil,
	)
}

func (r *runner) processAgentEventsWithDeduper(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	agentEventCh <-chan *event.Event,
	flushChan chan *flush.FlushRequest,
	handle *runHandle,
	executionTraceInput *trace.Snapshot,
	globalAfterRun *globalAfterRunState,
	persistedEvents *eventPersistenceDeduper,
) chan *event.Event {
	processedEventCh := make(chan *event.Event, cap(agentEventCh))
	loop := &eventLoopContext{
		sess:                      sess,
		invocation:                invocation,
		agentEventCh:              agentEventCh,
		flushChan:                 flushChan,
		processedEventCh:          processedEventCh,
		runHandle:                 handle,
		executionTraceInput:       executionTraceInput,
		globalAfterRun:            globalAfterRun,
		sharedPersistedEvents:     persistedEvents,
		baselineFinalResponseID:   baselineFinalResponseID(sess, invocation.RunOptions.RuntimeState),
		priorAssistantResponseIDs: collectPriorAssistantResponseIDs(sess),
		streamFilter: graph.NewStreamModeFilter(
			invocation.RunOptions.StreamModeEnabled,
			invocation.RunOptions.StreamModes,
		),
	}
	runCtx := agent.CloneContext(ctx)
	go r.runEventLoop(runCtx, loop)
	return processedEventCh
}

// runEventLoop drives the main event processing loop for a single invocation.
func (r *runner) runEventLoop(ctx context.Context, loop *eventLoopContext) {
	ctx, span, started := startRunnerLatencySpan(
		ctx,
		loop.invocation,
		runnerLatencySpanEventLoop,
		runnerInvocationAttrs(loop.invocation)...,
	)
	defer func() {
		if started {
			span.SetAttributes(
				attribute.Int(
					"runner.events.processed_count",
					loop.processedEventCount,
				),
				attribute.Int(
					"runner.events.partial_count",
					loop.partialEventCount,
				),
				attribute.Int(
					"runner.events.done_count",
					loop.doneEventCount,
				),
				attribute.Int(
					"runner.events.error_count",
					loop.errorEventCount,
				),
				attribute.Int(
					"runner.events.emitted_count",
					loop.emittedEventCount,
				),
				attribute.Int(
					"runner.events.detail_span_count",
					loop.detailSpanCount,
				),
			)
		}
		finishRunnerLatencySpan(span, started, nil)
		if rr := recover(); rr != nil {
			log.Errorf(log.PanicPrefix+" panic in runner event loop: %v\n%s", rr, string(debug.Stack()))
		}
		// Agent event stream completed. Close steer queue and receipt tracker
		// before potentially blocking completion emission so stranded Flow
		// waiters (including blocked emits) exit immediately.
		steer.Close(loop.invocation)
		receipt.Close(loop.invocation, receipt.ErrTrackerClosed)
		r.safePersistInterruptedAssistant(ctx, loop)
		r.safeEmitRunnerCompletion(ctx, loop)
		// Disable further flush requests for this invocation.
		flush.Clear(loop.invocation)
		appender.Clear(loop.invocation)
		livesession.Clear(loop.invocation)
		receipt.Clear(loop.invocation)
		steer.Clear(loop.invocation)
		clearRequiredInitialEvents(loop.invocation)
		r.unregisterRun(loop.invocation.RunOptions.RequestID)
		close(loop.processedEventCh)
		loop.invocation.CleanupNotice(ctx)
		if loop.runHandle != nil {
			loop.runHandle.cancel()
		}
	}()
	for {
		select {
		case agentEvent, ok := <-loop.agentEventCh:
			if !ok {
				return
			}
			if err := r.processSingleAgentEvent(ctx, loop, agentEvent); err != nil {
				log.Errorf("process single agent event: %v", err)
				return
			}
		case req, ok := <-loop.flushChan:
			// Flush channel closed, disable further flush handling.
			if !ok {
				loop.flushChan = nil
				continue
			}
			if req == nil || req.ACK == nil {
				log.Errorf("flush request is nil or ACK is nil")
				continue
			}
			// Handle the flush request.
			if err := r.handleFlushRequest(ctx, loop, req); err != nil {
				log.Errorf("handle flush request: %v", err)
			}
		case <-ctx.Done():
			return
		}
	}
}

// processSingleAgentEvent handles a single agent event.
func (r *runner) processSingleAgentEvent(
	ctx context.Context,
	loop *eventLoopContext,
	agentEvent *event.Event,
) (err error) {
	recordRunnerEventStats(loop, agentEvent)
	traceDetails := runnerTraceEventDetails(agentEvent)
	var span oteltrace.Span
	started := false
	if traceDetails {
		loop.detailSpanCount++
		ctx, span, started = startRunnerLatencySpan(
			ctx,
			loop.invocation,
			runnerLatencySpanProcessEvent,
			runnerEventAttrs(agentEvent)...,
		)
	}
	defer func() {
		if !started && err != nil {
			_, span, started = startRunnerLatencySpan(
				ctx,
				loop.invocation,
				runnerLatencySpanProcessEvent,
				runnerEventAttrs(agentEvent)...,
			)
		}
		finishRunnerLatencySpan(span, started, err)
	}()
	if agentEvent == nil {
		// Preserve existing behavior: skip nil events without failing the loop.
		log.Errorf("agentEvent is nil")
		return nil
	}
	originalID := agentEvent.ID
	originalRequiresCompletion := agentEvent.RequiresCompletion
	steerReceipt := r.claimSteeredEvent(loop, agentEvent)
	defer func() {
		r.settleOnExit(ctx, loop, steerReceipt, originalID, originalRequiresCompletion, recover(), &err)
	}()
	r.prepareSteeredEvent(ctx, loop, agentEvent, steerReceipt)
	hasToolResultRoundMarker := toolresultround.HasMarker(agentEvent)
	toolResultRoundIncomplete := toolresultround.IsIncomplete(agentEvent)
	if toolResultRoundIncomplete {
		summaryfork.Invalidate(loop.invocation)
	}
	dynamicWorkflowChild := isDynamicWorkflowChildEvent(agentEvent)
	routeEvent := sessionroute.SnapshotEventIdentity(agentEvent)
	transfer := loop.beginTransferReply(agentEvent, dynamicWorkflowChild)
	persistSession, routedEvent := sessionroute.RouteEvent(
		loop.invocation,
		routeEvent,
	)
	r.recordPrePluginInterruptedAssistantDelta(loop, agentEvent, persistSession, steerReceipt)
	agentEvent = cloneTerminalErrorForPlugins(loop.invocation, agentEvent)
	var accepted bool
	agentEvent, accepted = r.applyPluginsForLoopEvent(
		ctx,
		loop,
		agentEvent,
		steerReceipt,
		hasToolResultRoundMarker,
		toolResultRoundIncomplete,
		traceDetails,
	)
	if !accepted {
		return nil
	}
	r.recordSteeredInterruptedAssistantDelta(loop, agentEvent, persistSession, steerReceipt)
	agentEvent = errorEventWithContent(agentEvent)
	excludeRootCompletion := shouldExcludeRootCompletion(
		routedEvent,
		persistSession,
		loop.sess,
		dynamicWorkflowChild,
	)
	deferStateFallbackCapture := r.capturePrePersistCompletionState(
		loop,
		agentEvent,
		steerReceipt,
		excludeRootCompletion,
	)
	r.markCompletionSnapshotOnly(loop, agentEvent)
	if shouldSuppressGraphCompletionEvent(loop, agentEvent) {
		loop.recordTransferReply(transfer, agentEvent, false)
		return nil
	}
	if shouldSuppressGraphExecutorBarrierEvent(loop, agentEvent) {
		if agentEvent.RequiresCompletion {
			completionID := agent.GetAppendEventNoticeKey(agentEvent.ID)
			loop.invocation.NotifyCompletion(ctx, completionID)
		}
		return nil
	}
	shouldForwardEvent := loop.streamFilter.Allows(agentEvent)

	// Append qualifying events to session and trigger summarization.
	persisted, confirmed, shouldForwardEvent, receiptPayload := r.persistAgentEventForLoop(
		ctx,
		loop,
		persistSession,
		agentEvent,
		steerReceipt,
		shouldForwardEvent,
	)
	if deferStateFallbackCapture && steer.Err(loop.invocation) == nil &&
		(!r.shouldPersistEvent(agentEvent) || confirmed) {
		r.captureCompletionFallback(loop, agentEvent)
	}
	if !excludeRootCompletion {
		r.recordPersistedAssistantEvent(
			loop,
			agentEvent,
			persisted,
		)
	}
	r.recordPersistedInterruptedAssistantSessionEvent(
		loop,
		persistSession,
		agentEvent,
		persisted,
	)

	// Notify completion and settle active-steering receipt before writing to
	// processedEventCh so slow client readers cannot cause false receipt
	// timeouts.
	shouldForwardEvent = r.settleAndNotifyEventCompletion(
		ctx,
		loop,
		steerReceipt,
		agentEvent,
		originalID,
		originalRequiresCompletion,
		receiptPayload,
		shouldForwardEvent,
	)
	loop.recordTransferReply(transfer, agentEvent, shouldForwardEvent)

	r.recordRunEvent(loop)
	if !shouldForwardEvent {
		return nil
	}

	if !excludeRootCompletion {
		r.recordEmittedAssistantResponseID(loop, agentEvent)
		r.recordVisibleCompletionEmission(loop, agentEvent)
	}

	// Emit event to output channel.
	emitCtx := ctx
	var emitSpan oteltrace.Span
	emitStarted := false
	if traceDetails {
		emitCtx, emitSpan, emitStarted = startRunnerLatencySpan(
			ctx,
			loop.invocation,
			runnerLatencySpanEmitEvent,
			runnerEventAttrs(agentEvent)...,
		)
	}
	if err := event.EmitEvent(emitCtx, loop.processedEventCh, agentEvent); err != nil {
		if !emitStarted {
			_, emitSpan, emitStarted = startRunnerLatencySpan(
				ctx,
				loop.invocation,
				runnerLatencySpanEmitEvent,
				runnerEventAttrs(agentEvent)...,
			)
		}
		finishRunnerLatencySpan(emitSpan, emitStarted, err)
		return fmt.Errorf("emit event to output channel: %w", err)
	}
	loop.emittedEventCount++
	finishRunnerLatencySpan(emitSpan, emitStarted, nil)

	return nil
}

func restoreToolResultRoundMarker(evt *event.Event, hasMarker, incomplete bool) {
	if !hasMarker {
		return
	}
	toolresultround.Mark(evt, incomplete)
}

func isDynamicWorkflowChildEvent(evt *event.Event) bool {
	return evt != nil &&
		evt.ParentMetadata != nil &&
		evt.ParentMetadata.TriggerType == agent.TriggerTypeDynamicWorkflow
}

func shouldExcludeRootCompletion(
	routedEvent bool,
	persistSession *session.Session,
	rootSession *session.Session,
	dynamicWorkflowChild bool,
) bool {
	return dynamicWorkflowChild ||
		(routedEvent && !sameSession(persistSession, rootSession))
}

func recordRunnerEventStats(loop *eventLoopContext, evt *event.Event) {
	if loop == nil {
		return
	}
	loop.processedEventCount++
	if evt == nil {
		return
	}
	if evt.Response == nil {
		return
	}
	if evt.IsPartial {
		loop.partialEventCount++
	}
	if evt.Done {
		loop.doneEventCount++
	}
	if evt.Response != nil && evt.Response.Error != nil {
		loop.errorEventCount++
	}
}

func (r *runner) recordPersistedAssistantEvent(
	loop *eventLoopContext,
	agentEvent *event.Event,
	persisted bool,
) {
	if loop == nil || agentEvent == nil || !persisted {
		return
	}
	if isGraphCompletionEvent(agentEvent) {
		return
	}
	if !eventHasAssistantMessageContent(agentEvent) {
		return
	}
	if agentEvent.Response == nil {
		return
	}
	if !isSnapshotOnlyVisibleGraphCompletion(agentEvent) {
		loop.freshAssistantContentProduced = true
	}
	if loop.persistedAssistantResponseIDs == nil {
		loop.persistedAssistantResponseIDs = make(map[string]struct{})
	}
	if agentEvent.Response.ID != "" {
		loop.persistedAssistantResponseIDs[agentEvent.Response.ID] = struct{}{}
	}
	if graph.IsVisibleGraphCompletionEvent(agentEvent) {
		if responseID := finalResponseIDFromStateDelta(agentEvent.StateDelta); responseID != "" {
			loop.persistedAssistantResponseIDs[responseID] = struct{}{}
		}
	}
	signature := assistantChoiceSignature(agentEvent.Response.Choices)
	if signature == "" {
		return
	}
	if loop.persistedAssistantChoiceSignatures == nil {
		loop.persistedAssistantChoiceSignatures = make(map[string]struct{})
	}
	loop.persistedAssistantChoiceSignatures[signature] = struct{}{}
}

func (r *runner) recordPersistedInterruptedAssistantSessionEvent(
	loop *eventLoopContext,
	persistSession *session.Session,
	agentEvent *event.Event,
	persisted bool,
) {
	acc := getInterruptedAssistantAccumulatorForEvent(loop, persistSession, agentEvent)
	if acc == nil {
		return
	}
	recordPersistedAssistantOnAccumulator(acc, agentEvent, persisted)
}

func recordPersistedAssistantOnAccumulator(
	acc *interruptedAssistantAccumulator,
	agentEvent *event.Event,
	persisted bool,
) {
	if acc == nil || agentEvent == nil || !persisted {
		return
	}
	if isGraphCompletionEvent(agentEvent) {
		return
	}
	if !eventHasAssistantMessageContent(agentEvent) || agentEvent.Response == nil {
		return
	}
	if acc.persistedAssistantResponseIDs == nil {
		acc.persistedAssistantResponseIDs = make(map[string]struct{})
	}
	if agentEvent.Response.ID != "" {
		acc.persistedAssistantResponseIDs[agentEvent.Response.ID] = struct{}{}
	}
	if graph.IsVisibleGraphCompletionEvent(agentEvent) {
		if responseID := finalResponseIDFromStateDelta(agentEvent.StateDelta); responseID != "" {
			acc.persistedAssistantResponseIDs[responseID] = struct{}{}
		}
	}
	signature := interruptedAssistantSignatureKey(
		acc.requestID,
		acc.invocationID,
		agentEvent.Response.Choices,
	)
	if signature == "" {
		return
	}
	if acc.persistedAssistantChoiceSignatures == nil {
		acc.persistedAssistantChoiceSignatures = make(map[string]struct{})
	}
	acc.persistedAssistantChoiceSignatures[signature] = struct{}{}
}

func (r *runner) recordVisibleCompletionEmission(
	loop *eventLoopContext,
	agentEvent *event.Event,
) {
	if loop == nil ||
		agentEvent == nil ||
		!graph.IsVisibleGraphCompletionEvent(agentEvent) ||
		!eventHasAssistantMessageContent(agentEvent) {
		return
	}
	if responseID := finalResponseIDFromStateDelta(agentEvent.StateDelta); responseID != "" {
		if loop.visibleCompletionResponseIDs == nil {
			loop.visibleCompletionResponseIDs = make(map[string]struct{})
		}
		loop.visibleCompletionResponseIDs[responseID] = struct{}{}
	}
	signature := assistantChoiceSignature(agentEvent.Response.Choices)
	if signature == "" {
		return
	}
	if loop.visibleCompletionChoiceSignatures == nil {
		loop.visibleCompletionChoiceSignatures = make(map[string]struct{})
	}
	loop.visibleCompletionChoiceSignatures[signature] = struct{}{}
}

func (r *runner) recordRunEvent(loop *eventLoopContext) {
	if loop == nil || loop.runHandle == nil {
		return
	}
	handle := loop.runHandle
	handle.mu.Lock()
	defer handle.mu.Unlock()
	handle.status.LastEventAt = time.Now()
	handle.status.EventCount++
}

// OnEvent may rewrite a terminal error in place while the flow, agent
// callbacks, and telemetry still read the original response.
func cloneTerminalErrorForPlugins(invocation *agent.Invocation, e *event.Event) *event.Event {
	if invocation == nil || invocation.Plugins == nil || !e.IsTerminalError() {
		return e
	}
	out := *e
	out.Response = e.Response.Clone()
	if e.Choices == nil {
		out.Choices = nil // Preserve null choices on the wire.
	} else if len(out.Choices) > 0 {
		// Keep the cloned provider data and isolate nested fields such as FinishReason.
		out.Choices = cloneChoices(out.Choices)
	}
	out.Error = cloneResponseError(e.Error)
	return &out
}

func (r *runner) applyEventPlugins(
	ctx context.Context,
	invocation *agent.Invocation,
	e *event.Event,
) *event.Event {
	return r.applyEventPluginsWithLatencySpan(ctx, invocation, e, true)
}

func (r *runner) applyEventPluginsWithLatencySpan(
	ctx context.Context,
	invocation *agent.Invocation,
	e *event.Event,
	traceDetails bool,
) *event.Event {
	updated, _ := r.applyEventPluginsWithLatencySpanResult(ctx, invocation, e, traceDetails)
	return updated
}

func (r *runner) applyEventPluginsWithLatencySpanResult(
	ctx context.Context,
	invocation *agent.Invocation,
	e *event.Event,
	traceDetails bool,
) (*event.Event, error) {
	if !traceDetails {
		return r.applyEventPluginsNoSpanResult(ctx, invocation, e)
	}
	ctx, span, started := startRunnerLatencySpan(
		ctx,
		invocation,
		runnerLatencySpanEventPlugins,
		runnerEventAttrs(e)...,
	)
	var err error
	defer func() {
		finishRunnerLatencySpan(span, started, err)
	}()
	updated, pluginErr := r.applyEventPluginsNoSpanResult(ctx, invocation, e)
	err = pluginErr
	return updated, pluginErr
}

func (r *runner) applyEventPluginsNoSpan(
	ctx context.Context,
	invocation *agent.Invocation,
	e *event.Event,
) *event.Event {
	updated, _ := r.applyEventPluginsNoSpanResult(ctx, invocation, e)
	return updated
}

func (r *runner) applyEventPluginsNoSpanResult(
	ctx context.Context,
	invocation *agent.Invocation,
	e *event.Event,
) (result *event.Event, pluginErr error) {
	if e == nil {
		return nil, nil
	}
	if invocation == nil || invocation.Plugins == nil {
		return e, nil
	}
	defer func() {
		if v := recover(); v != nil {
			log.ErrorfContext(ctx, log.PanicPrefix+" panic in plugin OnEvent: %v\n%s", v, debug.Stack())
			pluginErr = fmt.Errorf("event plugin panicked: %v", v)
			steer.Fail(invocation, pluginErr)
			result = e
		}
	}()
	updated, err := invocation.Plugins.OnEvent(ctx, invocation, e)
	if err != nil {
		log.ErrorfContext(ctx, "plugin OnEvent failed: %v", err)
		pluginErr = fmt.Errorf("event plugin: %w", err)
		steer.Fail(invocation, pluginErr)
		return e, pluginErr
	}
	if updated == nil {
		return e, nil
	}
	backfillEventMetadata(updated, e)
	return updated, nil
}

func (r *runner) applyAfterRunPlugins(
	ctx context.Context,
	invocation *agent.Invocation,
	completionEvent *event.Event,
) {
	if invocation == nil || invocation.Plugins == nil || completionEvent == nil {
		return
	}
	hooks, ok := invocation.Plugins.(afterRunManager)
	if !ok {
		return
	}
	completionSnapshot := cloneAfterRunCompletionEvent(completionEvent)
	args := &plugin.AfterRunArgs{
		Invocation:      invocation,
		CompletionEvent: completionSnapshot,
	}
	if err := hooks.AfterRun(context.WithoutCancel(ctx), args); err != nil {
		log.ErrorfContext(ctx, "plugin AfterRun failed: %v", err)
	}
}

// cloneAfterRunCompletionEvent returns an observer-owned copy of a finalized
// completion event. Event.Clone deep-copies the event envelope and execution
// trace, while cloneChoices covers nested response message/tool data that is
// mutable through slices, pointers, and maps.
func cloneAfterRunCompletionEvent(completionEvent *event.Event) *event.Event {
	if completionEvent == nil {
		return nil
	}
	completionSnapshot := completionEvent.Clone()
	if completionSnapshot == nil {
		return nil
	}
	completionSnapshot.ID = completionEvent.ID
	if completionEvent.Response != nil {
		completionSnapshot.Response.Choices = cloneChoices(
			completionEvent.Response.Choices,
		)
		completionSnapshot.Response.Error = cloneResponseError(
			completionEvent.Response.Error,
		)
	}
	return completionSnapshot
}

func backfillEventMetadata(dst *event.Event, src *event.Event) {
	if dst == nil || src == nil {
		return
	}
	if dst.RequestID == "" {
		dst.RequestID = src.RequestID
	}
	if dst.ID == "" {
		dst.ID = src.ID
	}
	if dst.InvocationID == "" {
		dst.InvocationID = src.InvocationID
	}
	if dst.ParentInvocationID == "" {
		dst.ParentInvocationID = src.ParentInvocationID
	}
	if dst.Branch == "" {
		dst.Branch = src.Branch
	}
	if dst.FilterKey == "" {
		dst.FilterKey = src.FilterKey
	}
	if dst.RunOutcome == nil && src.RunOutcome != nil {
		dst.RunOutcome = &event.RunOutcome{
			Status: src.RunOutcome.Status,
		}
	}
}

func (r *runner) markCompletionSnapshotOnly(
	loop *eventLoopContext,
	agentEvent *event.Event,
) {
	if loop == nil || agentEvent == nil {
		return
	}
	if !isGraphCompletionSnapshotEvent(agentEvent) {
		return
	}
	if !shouldMarkCompletionSnapshotOnly(
		loop,
		agentEvent.Response.Choices,
		agentEvent.StateDelta,
	) {
		return
	}
	graph.SetCompletionSnapshotOnlyInStateDelta(agentEvent.StateDelta, true)
}

func (r *runner) recordEmittedAssistantResponseID(
	loop *eventLoopContext,
	e *event.Event,
) {
	if loop == nil {
		return
	}
	if loop.invocation == nil {
		return
	}
	if !loop.invocation.RunOptions.GraphEmitFinalModelResponses {
		return
	}
	if isGraphCompletionEvent(e) {
		return
	}
	if !eventHasAssistantMessageContent(e) {
		return
	}
	if e.Response.ID != "" {
		if loop.emittedAssistantResponseIDs == nil {
			loop.emittedAssistantResponseIDs = make(map[string]struct{})
		}
		loop.emittedAssistantResponseIDs[e.Response.ID] = struct{}{}
	}
	signature := assistantChoiceSignature(e.Response.Choices)
	if signature == "" {
		return
	}
	if loop.emittedAssistantChoiceSignatures == nil {
		loop.emittedAssistantChoiceSignatures = make(map[string]struct{})
	}
	loop.emittedAssistantChoiceSignatures[signature] = struct{}{}
}

func eventHasAssistantMessageContent(e *event.Event) bool {
	if e == nil || e.Response == nil || e.IsPartial || !e.IsValidContent() {
		return false
	}
	for _, choice := range e.Response.Choices {
		msg := choice.Message
		if msg.Role == model.RoleAssistant && model.HasPayload(msg) {
			return true
		}
	}
	return false
}

type interruptedAssistantMetadata struct {
	Reason string `json:"reason,omitempty"`
}

func interruptedAssistantAccumulatorForSession(
	loop *eventLoopContext,
	persistSession *session.Session,
) *interruptedAssistantAccumulator {
	return interruptedAssistantAccumulatorForLineage(loop, persistSession, "")
}

func interruptedAssistantAccumulatorForEvent(
	loop *eventLoopContext,
	persistSession *session.Session,
	agentEvent *event.Event,
) *interruptedAssistantAccumulator {
	return interruptedAssistantAccumulatorForLineage(
		loop,
		persistSession,
		interruptedAssistantLineageKey(loop, agentEvent),
	)
}

func interruptedAssistantAccumulatorForLineage(
	loop *eventLoopContext,
	persistSession *session.Session,
	lineageKey string,
) *interruptedAssistantAccumulator {
	if loop == nil {
		return nil
	}
	if persistSession == nil {
		persistSession = loop.sess
	}
	key := interruptedAssistantAccumulatorKey(persistSession, lineageKey)
	if loop.interruptedAssistants == nil {
		loop.interruptedAssistants = make(map[string]*interruptedAssistantAccumulator)
	}
	if acc := loop.interruptedAssistants[key]; acc != nil {
		return acc
	}
	loop.interruptedAssistantSequence++
	acc := &interruptedAssistantAccumulator{
		sequence: loop.interruptedAssistantSequence,
		sess:     persistSession,
		persistedAssistantResponseIDs: collectPriorAssistantResponseIDsForLineage(
			loop,
			persistSession,
			lineageKey,
		),
		persistedAssistantChoiceSignatures: collectPriorAssistantChoiceSignaturesForLineage(
			loop,
			persistSession,
			lineageKey,
		),
	}
	loop.interruptedAssistants[key] = acc
	return acc
}

func getInterruptedAssistantAccumulatorForEvent(
	loop *eventLoopContext,
	persistSession *session.Session,
	agentEvent *event.Event,
) *interruptedAssistantAccumulator {
	if loop == nil || len(loop.interruptedAssistants) == 0 {
		return nil
	}
	if persistSession == nil {
		persistSession = loop.sess
	}
	key := interruptedAssistantAccumulatorKey(
		persistSession,
		interruptedAssistantLineageKey(loop, agentEvent),
	)
	return loop.interruptedAssistants[key]
}

func getInterruptedAssistantAccumulator(
	loop *eventLoopContext,
	persistSession *session.Session,
) *interruptedAssistantAccumulator {
	if loop == nil || len(loop.interruptedAssistants) == 0 {
		return nil
	}
	if persistSession == nil {
		persistSession = loop.sess
	}
	prefix := interruptedAssistantAccumulatorKeyPrefix(persistSession)
	var matched *interruptedAssistantAccumulator
	for key, acc := range loop.interruptedAssistants {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if matched != nil {
			return nil
		}
		matched = acc
	}
	return matched
}

func defaultInterruptedAssistantAccumulator(
	loop *eventLoopContext,
) *interruptedAssistantAccumulator {
	return getInterruptedAssistantAccumulator(loop, nil)
}

func interruptedAssistantSessionKey(sess *session.Session) string {
	if sess == nil {
		return ""
	}
	return sess.AppName + "\x00" + sess.UserID + "\x00" + sess.ID
}

func interruptedAssistantAccumulatorKeyPrefix(sess *session.Session) string {
	return interruptedAssistantSessionKey(sess) + "\x00"
}

func interruptedAssistantAccumulatorKey(sess *session.Session, lineageKey string) string {
	return interruptedAssistantAccumulatorKeyPrefix(sess) + lineageKey
}

func interruptedAssistantLineageKey(
	loop *eventLoopContext,
	agentEvent *event.Event,
) string {
	if agentEvent == nil {
		return ""
	}
	responseID := ""
	if agentEvent.Response != nil {
		responseID = agentEvent.Response.ID
	}
	invocationID := agentEvent.InvocationID
	parentInvocationID := agentEvent.ParentInvocationID
	branch := agentEvent.Branch
	filterKey := agentEvent.FilterKey
	requestID := agentEvent.RequestID
	author := agentEvent.Author
	if loop != nil && loop.invocation != nil {
		inv := loop.invocation
		if invocationID == "" {
			invocationID = inv.InvocationID
		}
		if parentInvocationID == "" {
			if parent := inv.GetParentInvocation(); parent != nil {
				parentInvocationID = parent.InvocationID
			}
		}
		if branch == "" {
			branch = inv.Branch
		}
		if filterKey == "" {
			filterKey = inv.GetEventFilterKey()
		}
		if requestID == "" {
			requestID = inv.RunOptions.RequestID
		}
		if author == "" {
			author = inv.AgentName
		}
	}
	if responseID != "" {
		return strings.Join([]string{
			"response",
			responseID,
			requestID,
			invocationID,
			parentInvocationID,
			branch,
			filterKey,
		}, "\x00")
	}
	return strings.Join([]string{
		"fallback",
		requestID,
		invocationID,
		parentInvocationID,
		branch,
		filterKey,
		author,
	}, "\x00")
}

func (r *runner) recordInterruptedAssistantDelta(
	loop *eventLoopContext,
	agentEvent *event.Event,
	persistSession *session.Session,
) {
	if loop == nil || agentEvent == nil || agentEvent.Response == nil {
		return
	}
	rsp := agentEvent.Response
	if !rsp.IsPartial || rsp.IsToolCallResponse() || rsp.IsToolResultResponse() {
		return
	}
	if !interruptedAssistantHasTextDelta(rsp) {
		return
	}
	acc := interruptedAssistantAccumulatorForEvent(loop, persistSession, agentEvent)
	if acc == nil {
		return
	}
	responseID := rsp.ID
	if responseID == "" {
		responseID = acc.responseID
	}
	if responseID == "" {
		responseID = "interrupted-assistant-" + uuid.NewString()
	}
	resetSteeredAccumulator(loop, acc, responseID)
	recorded := false
	for _, choice := range rsp.Choices {
		if choice.Delta.Role != "" && choice.Delta.Role != model.RoleAssistant {
			continue
		}
		if choice.Delta.Content == "" {
			continue
		}
		if acc.choiceContent == nil {
			acc.choiceContent = make(map[int]*strings.Builder)
		}
		content := acc.choiceContent[choice.Index]
		if content == nil {
			content = &strings.Builder{}
			acc.choiceContent[choice.Index] = content
		}
		content.WriteString(choice.Delta.Content)
		recorded = true
	}
	if !recorded {
		return
	}
	acc.responseID = responseID
	acc.author = agentEvent.Author
	captureInterruptedAssistantEventIdentity(acc, agentEvent)
	fillInterruptedAssistantRequestID(acc, loop)
	if rsp.Created > 0 {
		acc.created = rsp.Created
	}
}

func interruptedAssistantHasTextDelta(rsp *model.Response) bool {
	if rsp == nil {
		return false
	}
	for _, choice := range rsp.Choices {
		if choice.Delta.Role != "" && choice.Delta.Role != model.RoleAssistant {
			continue
		}
		if choice.Delta.Content != "" {
			return true
		}
	}
	return false
}

func captureInterruptedAssistantEventIdentity(
	acc *interruptedAssistantAccumulator,
	agentEvent *event.Event,
) {
	if acc == nil || agentEvent == nil {
		return
	}
	if agentEvent.InvocationID != "" {
		acc.invocationID = agentEvent.InvocationID
	}
	if agentEvent.ParentInvocationID != "" {
		acc.parentInvocationID = agentEvent.ParentInvocationID
	}
	if agentEvent.Branch != "" {
		acc.branch = agentEvent.Branch
	}
	if agentEvent.FilterKey != "" {
		acc.filterKey = agentEvent.FilterKey
	}
	if agentEvent.RequestID != "" {
		acc.requestID = agentEvent.RequestID
	}
}

func fillInterruptedAssistantRequestID(
	acc *interruptedAssistantAccumulator,
	loop *eventLoopContext,
) {
	if acc == nil || acc.requestID != "" || loop == nil || loop.invocation == nil {
		return
	}
	acc.requestID = loop.invocation.RunOptions.RequestID
}

func injectInterruptedAssistantEventIdentity(
	inv *agent.Invocation,
	acc *interruptedAssistantAccumulator,
	evt *event.Event,
) {
	if evt == nil || acc == nil {
		return
	}
	if acc.invocationID != "" {
		evt.InvocationID = acc.invocationID
	}
	if acc.parentInvocationID != "" {
		evt.ParentInvocationID = acc.parentInvocationID
	}
	if acc.branch != "" {
		evt.Branch = acc.branch
	}
	if acc.filterKey != "" {
		evt.FilterKey = acc.filterKey
	}
	if evt.RequestID != "" {
		return
	}
	if acc.requestID != "" {
		evt.RequestID = acc.requestID
		return
	}
	if inv == nil {
		return
	}
	evt.RequestID = inv.RunOptions.RequestID
}

// safePersistInterruptedAssistant guards cancellation-time partial persistence
// against panics from session services.
func (r *runner) safePersistInterruptedAssistant(ctx context.Context, loop *eventLoopContext) {
	ctx, span, started := startRunnerLatencySpan(
		ctx,
		loop.invocation,
		runnerLatencySpanInterrupted,
	)
	defer func() {
		finishRunnerLatencySpan(span, started, nil)
		if rr := recover(); rr != nil {
			log.Errorf(log.PanicPrefix+" panic persisting interrupted assistant: %v\n%s", rr, string(debug.Stack()))
		}
	}()
	r.persistInterruptedAssistant(ctx, loop)
}

func (r *runner) persistInterruptedAssistant(ctx context.Context, loop *eventLoopContext) {
	if ctx.Err() == nil ||
		loop == nil ||
		!shouldPersistInterruptedAssistant(loop) {
		return
	}
	persistCtx, cancel := sessionPersistenceContext(ctx)
	defer cancel()
	type persistTarget struct {
		key string
		acc *interruptedAssistantAccumulator
	}
	targets := make([]persistTarget, 0, len(loop.interruptedAssistants))
	for key, acc := range loop.interruptedAssistants {
		if acc == nil {
			continue
		}
		targets = append(targets, persistTarget{key: key, acc: acc})
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].acc.sequence != targets[j].acc.sequence {
			return targets[i].acc.sequence < targets[j].acc.sequence
		}
		return targets[i].key < targets[j].key
	})
	for _, target := range targets {
		acc := target.acc
		persistSession := acc.sess
		if persistSession == nil {
			persistSession = loop.sess
		}
		if persistSession == nil {
			continue
		}
		interruptedEvent := r.interruptedAssistantEventForAccumulator(ctx, loop, acc)
		if interruptedEvent == nil {
			continue
		}
		var pluginErr error
		interruptedEvent, pluginErr = r.applyEventPluginsWithLatencySpanResult(
			persistCtx,
			loop.invocation,
			interruptedEvent,
			true,
		)
		if interruptedEvent == nil || (pluginErr != nil && steer.Enabled(loop.invocation)) {
			continue
		}
		if interruptedEvent.Response != nil &&
			r.interruptedAssistantAlreadyPersistedForAccumulator(
				acc,
				interruptedEvent.Response.Choices,
			) {
			continue
		}
		if !r.handleEventPersistenceOnce(
			persistCtx,
			loop.invocation,
			loop.sess,
			persistSession,
			interruptedEvent,
			loop.persistenceDeduper(),
		) {
			continue
		}
		recordPersistedAssistantOnAccumulator(acc, interruptedEvent, true)
		if sameSession(persistSession, loop.sess) {
			r.recordPersistedAssistantEvent(loop, interruptedEvent, true)
		}
	}
}

func (r *runner) interruptedAssistantEvent(
	ctx context.Context,
	loop *eventLoopContext,
) *event.Event {
	return r.interruptedAssistantEventForAccumulator(
		ctx,
		loop,
		defaultInterruptedAssistantAccumulator(loop),
	)
}

func (r *runner) interruptedAssistantEventForAccumulator(
	ctx context.Context,
	loop *eventLoopContext,
	acc *interruptedAssistantAccumulator,
) *event.Event {
	choices := interruptedAssistantChoicesFromAccumulator(acc)
	if len(choices) == 0 {
		return nil
	}
	if r.interruptedAssistantAlreadyPersistedForAccumulator(acc, choices) {
		return nil
	}
	created := acc.created
	if created == 0 {
		created = time.Now().Unix()
	}
	author := acc.author
	if author == "" && loop.invocation != nil {
		author = loop.invocation.AgentName
	}
	invocationID := acc.invocationID
	if invocationID == "" && loop.invocation != nil {
		invocationID = loop.invocation.InvocationID
	}
	evt := event.NewResponseEvent(
		invocationID,
		author,
		&model.Response{
			ID:        acc.responseID,
			Object:    model.ObjectTypeChatCompletion,
			Created:   created,
			Done:      true,
			IsPartial: false,
			Choices:   choices,
		},
	)
	injectInterruptedAssistantEventIdentity(loop.invocation, acc, evt)
	if reason := contextDoneReason(ctx); reason != "" {
		if payload, err := json.Marshal(
			interruptedAssistantMetadata{Reason: reason},
		); err == nil {
			evt.Extensions = map[string]json.RawMessage{
				interruptedAssistantExtensionKey: payload,
			}
		}
	}
	return evt
}

func interruptedAssistantChoices(loop *eventLoopContext) []model.Choice {
	return interruptedAssistantChoicesFromAccumulator(
		defaultInterruptedAssistantAccumulator(loop),
	)
}

func interruptedAssistantChoicesFromAccumulator(
	acc *interruptedAssistantAccumulator,
) []model.Choice {
	if acc == nil || len(acc.choiceContent) == 0 {
		return nil
	}
	indexes := make([]int, 0, len(acc.choiceContent))
	for index := range acc.choiceContent {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	finishReason := interruptedAssistantFinishReason
	choices := make([]model.Choice, 0, len(indexes))
	for _, index := range indexes {
		content := acc.choiceContent[index]
		if content == nil || content.Len() == 0 {
			continue
		}
		choices = append(choices, model.Choice{
			Index:        index,
			Message:      model.NewAssistantMessage(content.String()),
			FinishReason: &finishReason,
		})
	}
	return choices
}

func (r *runner) interruptedAssistantAlreadyPersisted(
	loop *eventLoopContext,
	choices []model.Choice,
) bool {
	return r.interruptedAssistantAlreadyPersistedForAccumulator(
		defaultInterruptedAssistantAccumulator(loop),
		choices,
	)
}

func (r *runner) interruptedAssistantAlreadyPersistedForAccumulator(
	acc *interruptedAssistantAccumulator,
	choices []model.Choice,
) bool {
	if acc == nil {
		return false
	}
	if acc.responseID != "" {
		if _, ok := acc.persistedAssistantResponseIDs[acc.responseID]; ok {
			return true
		}
	}
	signature := interruptedAssistantSignatureKey(
		acc.requestID,
		acc.invocationID,
		choices,
	)
	if signature == "" {
		return false
	}
	_, ok := acc.persistedAssistantChoiceSignatures[signature]
	return ok
}

func shouldPersistInterruptedAssistant(loop *eventLoopContext) bool {
	if loop == nil || loop.invocation == nil {
		return false
	}
	enabled := loop.invocation.RunOptions.PersistInterruptedAssistant
	return enabled != nil && *enabled
}

func contextDoneReason(ctx context.Context) string {
	if cause := context.Cause(ctx); cause != nil {
		return cause.Error()
	}
	return ""
}

func sessionPersistenceContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(
		context.WithoutCancel(ctx),
		cancelledSessionPersistenceTimeout,
	)
}

// safeEmitRunnerCompletion guards emitRunnerCompletion against panics from session services.
func (r *runner) safeEmitRunnerCompletion(ctx context.Context, loop *eventLoopContext) {
	ctx, span, started := startRunnerLatencySpan(
		ctx,
		loop.invocation,
		runnerLatencySpanCompletion,
	)
	defer func() {
		finishRunnerLatencySpan(span, started, nil)
		if rr := recover(); rr != nil {
			log.Errorf(log.PanicPrefix+" panic emitting runner completion: %v\n%s", rr, string(debug.Stack()))
		}
	}()
	r.emitRunnerCompletion(ctx, loop)
}

// handleFlushRequest drains buffered agent events when a flush request arrives and closes the request's ACK channel
// once all events currently buffered in the agent event channel have been processed.
func (r *runner) handleFlushRequest(
	ctx context.Context,
	loop *eventLoopContext,
	req *flush.FlushRequest,
) (err error) {
	ctx, span, started := startRunnerLatencySpan(
		ctx,
		loop.invocation,
		runnerLatencySpanFlush,
	)
	defer func() {
		finishRunnerLatencySpan(span, started, err)
	}()
	defer close(req.ACK)
	for {
		select {
		case agentEvent, ok := <-loop.agentEventCh:
			if !ok {
				return nil
			}
			if err := r.processSingleAgentEvent(ctx, loop, agentEvent); err != nil {
				return fmt.Errorf("process single agent event: %w", err)
			}
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
}

// handleEventPersistenceOnce coordinates persistence by event ID. Successful
// persistence is not repeated within the deduper's lifetime, while failed
// attempts remain retryable.
func (r *runner) handleEventPersistenceOnce(
	ctx context.Context,
	invocation *agent.Invocation,
	sess *session.Session,
	persistSession *session.Session,
	agentEvent *event.Event,
	deduper *eventPersistenceDeduper,
) bool {
	persisted, _, _ := r.handleEventPersistenceOnceWithStatus(
		ctx,
		invocation,
		sess,
		persistSession,
		agentEvent,
		deduper,
	)
	return persisted
}

func (r *runner) handleEventPersistenceOnceWithStatus(
	ctx context.Context,
	invocation *agent.Invocation,
	sess *session.Session,
	persistSession *session.Session,
	agentEvent *event.Event,
	deduper *eventPersistenceDeduper,
) (persisted bool, alreadyPersisted bool, err error) {
	return r.handleEventPersistenceOnceWithVerify(
		ctx,
		invocation,
		sess,
		persistSession,
		agentEvent,
		deduper,
		nil,
	)
}

func (r *runner) handleEventPersistenceOnceWithVerify(
	ctx context.Context,
	invocation *agent.Invocation,
	sess *session.Session,
	persistSession *session.Session,
	agentEvent *event.Event,
	deduper *eventPersistenceDeduper,
	postVerify func() error,
) (persisted bool, alreadyPersisted bool, err error) {
	eventID := ""
	if agentEvent != nil {
		eventID = appender.DedupeKey(ctx, agentEvent.ID)
	}
	record, proceed, already, startErr := deduper.startStatus(ctx, eventID)
	if !proceed {
		return false, already, startErr
	}
	returned := false
	retryable := false
	verifiedOK := false
	var appendErr error
	var verifyErr error
	if record != nil {
		defer func() {
			if !returned {
				deduper.finishPanicked(eventID, record, fmt.Errorf("event persistence callback panicked: %s", eventID))
				deduper.releasePluginSnapshot(eventID)
				return
			}
			if verifiedOK {
				deduper.finish(eventID, record, true)
				deduper.releasePluginSnapshot(eventID)
				return
			}
			if verifyErr != nil {
				deduper.finishTerminal(eventID, record, verifyErr)
				deduper.releasePluginSnapshot(eventID)
				return
			}
			if appendErr != nil && !retryable {
				deduper.finishTerminal(eventID, record, appendErr)
				deduper.releasePluginSnapshot(eventID)
				return
			}
			deduper.finish(eventID, record, false)
		}()
	}
	persisted, retryable, appendErr = r.handleEventPersistenceWithOutcome(
		ctx,
		invocation,
		sess,
		persistSession,
		agentEvent,
	)
	if appendErr != nil {
		returned = true
		return false, false, appendErr
	}
	if persisted && postVerify != nil {
		if verifyErr = postVerify(); verifyErr != nil {
			returned = true
			return false, false, verifyErr
		}
	}
	if persisted {
		verifiedOK = true
	}
	returned = true
	return persisted, false, nil
}

// handleEventPersistence appends qualifying events to the session and triggers
// asynchronous summarization.
func (r *runner) handleEventPersistence(
	ctx context.Context,
	invocation *agent.Invocation,
	sess *session.Session,
	persistSession *session.Session,
	agentEvent *event.Event,
) bool {
	persisted, _, _ := r.handleEventPersistenceWithOutcome(
		ctx,
		invocation,
		sess,
		persistSession,
		agentEvent,
	)
	return persisted
}

func (r *runner) handleEventPersistenceWithOutcome(
	ctx context.Context,
	invocation *agent.Invocation,
	sess *session.Session,
	persistSession *session.Session,
	agentEvent *event.Event,
) (bool, bool, error) {
	// Ensure error events have content so they are valid for persistence.
	agentEvent = errorEventWithContent(agentEvent)
	toolResultRoundIncomplete := toolresultround.IsIncomplete(agentEvent)

	// Append event to session if it's complete (not partial).
	if !r.shouldPersistEvent(agentEvent) {
		return false, false, nil
	}
	if persistSession == nil {
		persistSession = sess
	}

	persistEvent := agentEvent
	if isGraphCompletionSnapshotEvent(agentEvent) {
		eventCopy := *agentEvent
		if isGraphCompletionEvent(agentEvent) {
			eventCopy.Response = agentEvent.Response.Clone()
			eventCopy.Response.Choices = nil
		}
		eventCopy.StateDelta = graphCompletionSessionStateDelta(agentEvent.StateDelta)
		persistEvent = &eventCopy
	}

	appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
		ctx,
		invocation,
		runnerLatencySpanPersistEvent,
		runnerEventAttrs(persistEvent)...,
	)
	if retryable, err := r.appendEventWithSteerProbe(
		ctx,
		appendCtx,
		invocation,
		persistSession,
		persistEvent,
	); err != nil {
		finishRunnerLatencySpan(appendSpan, appendStarted, err)
		log.Errorf("Failed to append event to session: %v", err)
		steer.Fail(invocation, fmt.Errorf("persist event %s: %w", persistEvent.ID, err))
		return false, retryable, err
	}
	finishRunnerLatencySpan(appendSpan, appendStarted, nil)
	if shouldAppendSummaryForkResponse(agentEvent) {
		summaryfork.AppendResponse(invocation, agentEvent.Response)
	}

	// Skip user messages, tool call events, error events, and invalid content.
	// These should not trigger summarization.
	if agentEvent.IsUserMessage() ||
		agentEvent.IsToolCallResponse() ||
		agentEvent.IsError() ||
		!agentEvent.IsValidContent() {
		return true, false, nil
	}

	// Trigger summary check after tool results to handle long tool call
	// sequences (ReAct loops). The existing ShouldSummarize checker
	// (event count / token threshold) decides whether to actually run.
	// Also trigger after final assistant text responses as before.
	// Skip if the event explicitly opts out of summarization.
	if agentEvent.Actions != nil &&
		agentEvent.Actions.SkipSummarization {
		return true, false, nil
	}
	if toolResultRoundIncomplete {
		return true, false, nil
	}

	// When sync intra-run summary is active for this
	// invocation, the flow already summarises between LLM
	// iterations. Skip redundant async enqueue for intermediate
	// tool-result events but still allow the final assistant
	// response to trigger an async job so the session summary
	// is up-to-date at turn end.
	if syncSummaryIntraRun, ok := agent.GetStateValue[bool](
		invocation, agent.SyncSummaryIntraRunStateKey,
	); ok && syncSummaryIntraRun && agentEvent.IsToolResultResponse() {
		return true, false, nil
	}

	r.enqueueAsyncAfterAppend(ctx, invocation, persistSession, agentEvent)
	// Full-session cascade and automatic memory extraction remain separate.
	return true, false, nil
}

func (r *runner) enqueueAsyncAfterAppend(ctx context.Context, invocation *agent.Invocation, persistSession *session.Session, agentEvent *event.Event) {
	// Use EnqueueSummaryJob for true asynchronous processing.
	// Prefer filter-specific summarization to avoid scanning all filters.
	summaryCtx, summarySpan, summaryStarted := startRunnerLatencySpan(
		ctx,
		invocation,
		runnerLatencySpanEnqueueSummary,
		runnerEventAttrs(agentEvent)...,
	)
	if parentRequest, ok := summaryfork.Request(invocation); ok {
		summaryCtx = summary.ContextWithCacheSafeForkRequest(
			summaryCtx,
			parentRequest,
		)
	}
	summaryCtx = summaryview.ContextForAsyncSummary(summaryCtx, invocation)
	if err := r.sessionService.EnqueueSummaryJob(
		summaryCtx, persistSession, agentEvent.FilterKey, false,
	); err != nil {
		finishRunnerLatencySpan(summarySpan, summaryStarted, err)
		log.DebugfContext(ctx, "Auto summarize after append skipped or failed: %v.", err)
	} else {
		finishRunnerLatencySpan(summarySpan, summaryStarted, nil)
	}
}

func shouldAppendSummaryForkResponse(agentEvent *event.Event) bool {
	if agentEvent == nil ||
		agentEvent.Response == nil ||
		agentEvent.Response.IsPartial ||
		agentEvent.IsUserMessage() ||
		!agentEvent.IsValidContent() {
		return false
	}
	return true
}

// shouldPersistEvent determines if an event should be persisted to the session.
// Events are persisted if they contain state deltas or are complete, valid
// responses.
func (r *runner) shouldPersistEvent(agentEvent *event.Event) bool {
	return len(agentEvent.StateDelta) > 0 ||
		(agentEvent.Response != nil && !agentEvent.IsPartial && agentEvent.IsValidContent())
}

func isGraphCompletionEvent(agentEvent *event.Event) bool {
	if agentEvent == nil || agentEvent.Response == nil {
		return false
	}
	return agentEvent.Done &&
		agentEvent.Object == graph.ObjectTypeGraphExecution
}

func isGraphCompletionSnapshotEvent(agentEvent *event.Event) bool {
	return isGraphCompletionEvent(agentEvent) ||
		graph.IsVisibleGraphCompletionEvent(agentEvent)
}

func shouldSuppressGraphCompletionEvent(
	loop *eventLoopContext,
	agentEvent *event.Event,
) bool {
	if loop == nil || loop.invocation == nil {
		return false
	}
	if !agent.IsGraphCompletionEventDisabled(loop.invocation) {
		return false
	}
	return isGraphCompletionEvent(agentEvent)
}

func shouldSuppressGraphExecutorBarrierEvent(
	loop *eventLoopContext,
	agentEvent *event.Event,
) bool {
	if loop == nil || loop.invocation == nil || agentEvent == nil {
		return false
	}
	if !agent.IsGraphExecutorEventsDisabled(loop.invocation) {
		return false
	}
	return agentEvent.Object == graph.ObjectTypeGraphNodeBarrier ||
		agentEvent.Object == graph.ObjectTypeGraphBarrier
}

// captureGraphCompletion captures the final state delta and choices from a
// graph execution completion event.
func (r *runner) captureGraphCompletion(
	agentEvent *event.Event,
) (map[string][]byte, []model.Choice) {
	finalStateDelta := mergeStateDelta(nil, agentEvent.StateDelta)

	var finalChoices []model.Choice
	if agentEvent.Response != nil && len(agentEvent.Response.Choices) > 0 {
		finalChoices = cloneChoices(agentEvent.Response.Choices)
	}
	return finalStateDelta, finalChoices
}

func (r *runner) captureCompletionFallback(
	loop *eventLoopContext,
	agentEvent *event.Event,
) {
	if loop == nil || agentEvent == nil {
		return
	}
	graphEvent := isGraphCompletionSnapshotEvent(agentEvent)
	if !graphEvent && len(agentEvent.StateDelta) > 0 {
		loop.fallbackStateDelta = mergeCompletionFallbackStateDelta(
			loop.fallbackStateDelta,
			agentEvent.StateDelta,
		)
	}
	if agentEvent.Response == nil || agentEvent.IsPartial {
		return
	}
	hasAssistantPayload := eventHasAssistantMessageContent(agentEvent)
	// Any later complete non-graph response invalidates the captured graph
	// result. Only a new assistant payload switches output selection to fallback.
	if loop.graphCompletionSeen && !graphEvent {
		loop.finalStateDelta = nil
		loop.finalChoices = nil
		if hasAssistantPayload {
			loop.graphCompletionSeen = false
		}
	}
	if !graphEvent &&
		len(agentEvent.Response.Choices) > 0 &&
		hasAssistantPayload {
		loop.fallbackChoices = cloneChoices(agentEvent.Response.Choices)
		loop.fallbackResponseID = agentEvent.Response.ID
	}
	// The last non-partial response wins so the completion event reflects
	// the terminal outcome seen by the runner.
	loop.finalError = cloneResponseError(agentEvent.Response.Error)
	loop.sawTerminalError = agentEvent.IsTerminalError()
}

func (r *runner) captureRoutedCompletionError(
	loop *eventLoopContext,
	agentEvent *event.Event,
) {
	if loop == nil || agentEvent == nil {
		return
	}
	if agentEvent.Response == nil || agentEvent.IsPartial {
		return
	}
	if agentEvent.Response.Error != nil {
		loop.finalError = cloneResponseError(agentEvent.Response.Error)
	}
	loop.sawTerminalError = agentEvent.IsTerminalError()
}

func sameSession(a *session.Session, b *session.Session) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.AppName == b.AppName && a.UserID == b.UserID && a.ID == b.ID
}

func mergeCompletionFallbackStateDelta(
	dst map[string][]byte,
	src map[string][]byte,
) map[string][]byte {
	if len(src) == 0 {
		return dst
	}
	for k, v := range src {
		if !shouldPropagateFallbackStateKey(k) {
			continue
		}
		if dst == nil {
			dst = make(map[string][]byte, len(src))
		}
		if v == nil {
			dst[k] = nil
			continue
		}
		vv := make([]byte, len(v))
		copy(vv, v)
		dst[k] = vv
	}
	return dst
}

func shouldPropagateFallbackStateKey(key string) bool {
	switch key {
	case graph.MetadataKeyNode,
		graph.MetadataKeyPregel,
		graph.MetadataKeyChannel,
		graph.MetadataKeyState,
		graph.MetadataKeyCompletion,
		graph.MetadataKeyTool,
		graph.MetadataKeyModel,
		graph.MetadataKeyCheckpoint,
		graph.MetadataKeyCacheHit,
		graph.MetadataKeyNodeEmitter,
		graph.MetadataKeyNodeCustom:
		return false
	default:
		return true
	}
}

func mergeStateDelta(
	dst map[string][]byte,
	src map[string][]byte,
) map[string][]byte {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string][]byte, len(src))
	}
	for k, v := range src {
		if v == nil {
			dst[k] = nil
			continue
		}
		vv := make([]byte, len(v))
		copy(vv, v)
		dst[k] = vv
	}
	return dst
}

func cloneResponseError(err *model.ResponseError) *model.ResponseError {
	if err == nil {
		return nil
	}
	clone := *err
	if err.Param != nil {
		param := *err.Param
		clone.Param = &param
	}
	if err.Code != nil {
		code := *err.Code
		clone.Code = &code
	}
	return &clone
}

func shouldPropagateFallbackState(err *model.ResponseError) bool {
	if err == nil {
		return false
	}
	return err.Type != agent.ErrorTypeStopAgentError
}

type transferInput struct {
	invocationID string
	parentID     string
	original     *model.Response
	excluded     bool
}

// Capture control flow before OnEvent can rewrite the notification or mask an error.
func (loop *eventLoopContext) beginTransferReply(evt *event.Event, dynamicWorkflowChild bool) transferInput {
	if dynamicWorkflowChild {
		return transferInput{excluded: true}
	}
	if evt.IsTerminalError() {
		loop.transferFailed = true
	}
	if evt.Response != nil && evt.Object == model.ObjectTypeTransfer && evt.InvocationID != "" {
		if loop.transferReplies == nil {
			loop.transferReplies = make(map[string]itransfer.Reply)
		}
		// The notice itself carries an assistant message, but is never a reply.
		delete(loop.transferReplies, evt.InvocationID)
		return transferInput{}
	}
	if loop.transferReplies == nil || evt.InvocationID == "" {
		return transferInput{}
	}
	input := transferInput{invocationID: evt.InvocationID, parentID: evt.ParentInvocationID}
	if afteragent.IsTransferReply(evt.Response) {
		// Invalidate the earlier reply even if OnEvent clears this one.
		loop.transferReplies[evt.InvocationID] = itransfer.Reply{}
	} else {
		input.original = evt.Response
	}
	return input
}

// A transfer target may deliver its reply from an isolated session. Use the
// original invocation for ownership and the post-plugin event ID for delivery.
func (loop *eventLoopContext) recordTransferReply(input transferInput, evt *event.Event, visible bool) {
	if input.excluded {
		return
	}
	if evt.IsError() {
		loop.transferFailed = true
		return
	}
	if input.invocationID == "" || !afteragent.IsTransferReply(evt.Response) {
		return
	}
	msg := evt.Choices[0].Message
	reply := itransfer.Reply{Original: input.original}
	if evt.IsFinalResponse() && msg.Role == model.RoleAssistant &&
		(strings.TrimSpace(msg.Content) != "" || len(msg.ContentParts) > 0) {
		if visible {
			reply.EventID = evt.ID
			reply.ParentID = input.parentID
			reply.ResponseID = evt.Response.ID
			if reply.ResponseID == "" && agent.IsGraphCompletionEventDisabled(loop.invocation) {
				reply.ChoiceSignature = assistantChoiceSignature(evt.Choices)
			}
		} else if isGraphCompletionEvent(evt) {
			reply.EventID = loop.graphNodeReplyID(input.invocationID, evt)
		}
	}
	loop.transferReplies[input.invocationID] = reply
}

// A graph node and its graph have different invocation IDs. Only use a
// delivered node event that uniquely matches the hidden completion snapshot.
func (loop *eventLoopContext) graphNodeReplyID(graphID string, snapshot *event.Event) string {
	responseID := finalResponseIDFromStateDelta(snapshot.StateDelta)
	var signature, id string
	if responseID == "" {
		signature = assistantChoiceSignature(snapshot.Choices)
	}
	for _, node := range loop.transferReplies {
		if node.ParentID != graphID || node.EventID == "" || node.ResponseID != responseID {
			continue
		}
		if responseID == "" && (signature == "" || node.ChoiceSignature != signature) {
			continue
		}
		if id != "" {
			return ""
		}
		id = node.EventID
	}
	return id
}

func (loop *eventLoopContext) transferReplyID(ctx context.Context, completion *event.Event) string {
	if loop.transferReplies == nil || loop.transferFailed || loop.finalError != nil || ctx.Err() != nil {
		return ""
	}
	if completion.RunOutcome != nil || completion.IsError() || completion.IsFinalResponse() ||
		(completion.ExecutionTrace != nil && completion.ExecutionTrace.Status != trace.TraceStatusCompleted) {
		return ""
	}
	if _, replaced := loop.transferReplies[loop.invocation.InvocationID]; replaced {
		return ""
	}
	return itransfer.FinalResponseEventID(loop.invocation, loop.transferReplies)
}

// emitRunnerCompletion creates and emits the final runner completion event,
// optionally propagating graph-level completion data.
func (r *runner) emitRunnerCompletion(ctx context.Context, loop *eventLoopContext) {
	// Resolve per-request app name override for the completion Author.
	completionAuthor := r.appName
	if ro := loop.invocation.RunOptions; ro.AppName != "" {
		completionAuthor = ro.AppName
	}

	// Create runner completion event.
	runnerCompletionEvent := event.NewResponseEvent(
		loop.invocation.InvocationID,
		completionAuthor,
		&model.Response{
			ID:        "runner-completion-" + uuid.New().String(),
			Object:    model.ObjectTypeRunnerCompletion,
			Created:   time.Now().Unix(),
			Done:      true,
			IsPartial: false,
		},
	)
	if loop.finalError != nil &&
		!loop.sawTerminalError &&
		runnerCompletionEvent.Response != nil {
		runnerCompletionEvent.Response.Error = cloneResponseError(
			loop.finalError,
		)
	}

	agent.InjectIntoEvent(loop.invocation, runnerCompletionEvent)
	switch {
	case runoutcome.IsExplicitCancel(ctx):
		runnerCompletionEvent.RunOutcome = &event.RunOutcome{
			Status: event.RunOutcomeStatusCancelled,
		}
	case runoutcome.IsTimedOut(ctx):
		runnerCompletionEvent.RunOutcome = &event.RunOutcome{
			Status: event.RunOutcomeStatusTimedOut,
		}
	}
	runnerCompletionEvent = r.applyEventPlugins(
		ctx,
		loop.invocation,
		runnerCompletionEvent,
	)
	r.applySteerPluginFailureOutcome(loop, runnerCompletionEvent)

	propagateFallbackState := shouldPropagateFallbackState(
		loop.finalError,
	)
	finalStateDelta := loop.finalStateDelta
	if len(finalStateDelta) == 0 && propagateFallbackState {
		finalStateDelta = loop.fallbackStateDelta
	}
	finalChoices := r.completionChoicesForRunner(loop, finalStateDelta)

	// Propagate graph-level completion data if available.
	if len(finalStateDelta) > 0 {
		echoFinalChoices := r.shouldEchoFinalChoicesInCompletion(
			loop,
			finalChoices,
			finalStateDelta,
		)
		r.propagateGraphCompletion(
			runnerCompletionEvent,
			finalStateDelta,
			finalChoices,
			echoFinalChoices,
		)
	}
	if shouldMarkCompletionSnapshotOnly(
		loop,
		runnerCompletionEvent.Response.Choices,
		runnerCompletionEvent.StateDelta,
	) {
		graph.SetCompletionSnapshotOnlyInStateDelta(
			runnerCompletionEvent.StateDelta,
			true,
		)
	}
	executionTraceStatus := resolveExecutionTraceStatus(loop, ctx.Err())
	runnerCompletionEvent.ExecutionTrace = agent.BuildExecutionTrace(
		loop.invocation,
		executionTraceStatus,
	)
	if runnerCompletionEvent.ExecutionTrace != nil {
		traceSnapshotOnly := graph.CompletionSnapshotOnlyFromStateDelta(
			runnerCompletionEvent.StateDelta,
		) || shouldMarkCompletionSnapshotOnly(
			loop,
			finalChoices,
			finalStateDelta,
		)
		runnerCompletionEvent.ExecutionTrace.Input = loop.executionTraceInput
		runnerCompletionEvent.ExecutionTrace.Output = executionTraceOutputSnapshot(
			loop,
			executionTraceStatus,
			finalStateDelta,
			traceSnapshotOnly,
		)
	}
	r.applyAfterRunPlugins(ctx, loop.invocation, runnerCompletionEvent)
	applyGlobalAfterRunHooks(
		ctx,
		loop.globalAfterRun,
		loop.invocation,
		runnerCompletionEvent,
	)

	// Append runner completion event to session.
	persistRunnerCompletionEvent := runnerCompletionEvent
	if shouldClearRunnerCompletionChoicesInSession(
		loop,
		finalChoices,
		finalStateDelta,
	) {
		persistRunnerCompletionEvent = runnerCompletionEvent.Clone()
		if persistRunnerCompletionEvent.Response != nil {
			persistRunnerCompletionEvent.Response.Choices = nil
		}
	}
	if len(loop.finalStateDelta) > 0 {
		if persistRunnerCompletionEvent == runnerCompletionEvent {
			persistRunnerCompletionEvent = runnerCompletionEvent.Clone()
		}
		persistRunnerCompletionEvent.StateDelta = graphCompletionSessionStateDelta(
			persistRunnerCompletionEvent.StateDelta,
		)
	}
	func() {
		persistCtx, persistCancel := sessionPersistenceContext(ctx)
		defer persistCancel()
		if err := r.sessionService.AppendEvent(
			persistCtx,
			loop.sess,
			persistRunnerCompletionEvent,
		); err != nil {
			log.Errorf("Failed to append runner completion event to session: %v", err)
		}
	}()

	// Only the outgoing completion references the reply. Keep the persisted
	// event and its extensions unchanged.
	if id := loop.transferReplyID(ctx, runnerCompletionEvent); id != "" {
		out := *runnerCompletionEvent
		out.Extensions = maps.Clone(out.Extensions)
		_ = event.SetExtension(&out, "trpc_agent.final_response_event_id", id)
		runnerCompletionEvent = &out
	}

	// Use a context to deliver runner-completion after cancellation without blocking cleanup indefinitely.
	func() {
		emitCtx, emitCancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			time.Second,
		)
		defer emitCancel()
		if err := agent.EmitEvent(
			emitCtx, loop.invocation, loop.processedEventCh, runnerCompletionEvent,
		); err != nil {
			log.Errorf("Failed to emit runner completion event: %v", err)
		}
	}()

	// Enqueue auto memory extraction job if memory service is configured.
	r.enqueueAutoMemoryJob(ctx, loop.sess)

	// Enqueue evolution learning job if the evolution service is configured.
	r.enqueueEvolutionLearningJob(ctx, loop.sess)

	// Enqueue external session ingestion if configured.
	r.enqueueSessionIngest(ctx, loop.sess, loop.invocation)
}

func graphCompletionSessionStateDelta(stateDelta map[string][]byte) map[string][]byte {
	if len(stateDelta) == 0 {
		return nil
	}
	filtered := make(map[string][]byte, len(stateDelta))
	for key, value := range stateDelta {
		if shouldDropGraphCompletionSessionStateKey(key) {
			continue
		}
		if value == nil {
			filtered[key] = nil
			continue
		}
		vv := make([]byte, len(value))
		copy(vv, value)
		filtered[key] = vv
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func shouldDropGraphCompletionSessionStateKey(key string) bool {
	switch key {
	case graph.StateKeyMessages,
		graph.StateKeyUserInput,
		graph.StateKeyLastResponse,
		graph.StateKeyLastToolResponse,
		graph.StateKeyNodeResponses,
		graph.MetadataKeyCompletion:
		return true
	default:
		return false
	}
}

func resolveExecutionTraceStatus(loop *eventLoopContext, ctxErr error) trace.TraceStatus {
	if loop != nil && loop.finalError != nil {
		if loop.finalError.Type == agent.ErrorTypeStopAgentError {
			return trace.TraceStatusCompleted
		}
		return trace.TraceStatusFailed
	}
	_, isWaitNoticeTimeout := agent.AsWaitNoticeTimeoutError(ctxErr)
	if ctxErr != nil && !isWaitNoticeTimeout {
		return trace.TraceStatusIncomplete
	}
	return trace.TraceStatusCompleted
}

func executionTraceMessageSnapshot(message model.Message) *trace.Snapshot {
	data, err := json.Marshal(message)
	if err != nil {
		return nil
	}
	return &trace.Snapshot{Text: string(data)}
}

func executionTraceInputSnapshot(message model.Message, ro agent.RunOptions) *trace.Snapshot {
	if len(ro.Messages) == 0 {
		return executionTraceMessageSnapshot(message)
	}
	messages := append([]model.Message(nil), ro.Messages...)
	if model.HasPayload(message) && shouldAppendUserMessage(message, ro.Messages) {
		messages = append(messages, message)
	}
	data, err := json.Marshal(messages)
	if err != nil {
		return nil
	}
	return &trace.Snapshot{Text: string(data)}
}

func resolveExecutionTraceInvocationInputSnapshot(
	invocation *agent.Invocation,
	current *trace.Snapshot,
) *trace.Snapshot {
	if current != nil {
		return current
	}
	if invocation == nil || !invocation.RunOptions.ExecutionTraceEnabled {
		return nil
	}
	return executionTraceMessageSnapshot(invocation.Message)
}

func executionTraceOutputSnapshot(
	loop *eventLoopContext,
	status trace.TraceStatus,
	finalStateDelta map[string][]byte,
	traceSnapshotOnly bool,
) *trace.Snapshot {
	if loop == nil || status != trace.TraceStatusCompleted || traceSnapshotOnly {
		return nil
	}
	if loop.graphCompletionSeen {
		if snapshot := executionTraceChoicesSnapshot(loop.finalChoices); snapshot != nil {
			return snapshot
		}
		if finalText := finalResponseTextFromStateDelta(loop.finalStateDelta); finalText != "" {
			return executionTraceMessageSnapshot(model.NewAssistantMessage(finalText))
		}
		return nil
	}
	if finalText := finalResponseTextFromStateDelta(finalStateDelta); finalText != "" {
		return executionTraceMessageSnapshot(model.NewAssistantMessage(finalText))
	}
	return executionTraceChoicesSnapshot(loop.fallbackChoices)
}

func executionTraceChoicesSnapshot(choices []model.Choice) *trace.Snapshot {
	for _, choice := range choices {
		if choice.Message.Role != model.RoleAssistant ||
			!model.HasPayload(choice.Message) {
			continue
		}
		return executionTraceMessageSnapshot(choice.Message)
	}
	return nil
}

// propagateGraphCompletion propagates graph-level completion data (state delta
// and final choices) to the runner completion event.
func (r *runner) propagateGraphCompletion(
	runnerCompletionEvent *event.Event,
	finalStateDelta map[string][]byte,
	finalChoices []model.Choice,
	echoFinalChoices bool,
) {
	// Initialize state delta map if needed.
	if runnerCompletionEvent.StateDelta == nil {
		runnerCompletionEvent.StateDelta = make(map[string][]byte, len(finalStateDelta))
	}

	// Copy state delta with byte ownership.
	runnerCompletionEvent.StateDelta = mergeStateDelta(
		runnerCompletionEvent.StateDelta,
		finalStateDelta,
	)

	// Optionally echo the final text as a non-streaming assistant message
	// if graph provided it in its completion.
	if echoFinalChoices &&
		runnerCompletionEvent.Response != nil &&
		len(runnerCompletionEvent.Response.Choices) == 0 &&
		len(finalChoices) > 0 {
		runnerCompletionEvent.Response.Choices = cloneChoices(finalChoices)
	}
}

func shouldClearRunnerCompletionChoicesInSession(
	loop *eventLoopContext,
	finalChoices []model.Choice,
	finalStateDelta map[string][]byte,
) bool {
	if loop == nil {
		return false
	}
	finalResponseID := finalResponseIDFromStateDelta(finalStateDelta)
	if finalResponseID != "" {
		if _, ok := loop.persistedAssistantResponseIDs[finalResponseID]; ok {
			return true
		}
		return false
	}
	if loop.invocation == nil ||
		!agent.IsGraphCompletionEventDisabled(loop.invocation) {
		return false
	}
	signature := assistantChoiceSignature(finalChoices)
	if signature == "" {
		return false
	}
	if _, ok := loop.persistedAssistantChoiceSignatures[signature]; ok {
		return true
	}
	return false
}

func (r *runner) completionChoicesForRunner(
	loop *eventLoopContext,
	finalStateDelta map[string][]byte,
) []model.Choice {
	if loop == nil {
		return nil
	}
	if len(loop.finalChoices) > 0 {
		return loop.finalChoices
	}
	finalResponseID := finalResponseIDFromStateDelta(finalStateDelta)
	if finalResponseID != "" {
		if finalResponseID == loop.fallbackResponseID {
			return loop.fallbackChoices
		}
		return nil
	}
	if len(loop.fallbackChoices) == 0 {
		return nil
	}
	finalResponseText := finalResponseTextFromStateDelta(finalStateDelta)
	if finalResponseText == "" {
		return nil
	}
	if assistantChoicePrimaryContent(loop.fallbackChoices) != finalResponseText {
		return nil
	}
	return loop.fallbackChoices
}

// shouldEchoFinalChoicesInCompletion decides whether Runner should copy the
// graph's final assistant message into the runner-completion event.
//
// Default behavior: Graph Large Language Model (LLM) nodes do not emit the
// final (Done=true) assistant response event. In that mode, Runner must echo
// the final choices so clients can reliably read the final answer.
//
// When GraphEmitFinalModelResponses is enabled, graph LLM nodes emit final
// (Done=true) assistant response events. In that mode, Runner will skip
// echoing final choices if it can match the graph's last response identifier
// (ID) to a response ID that was already emitted, avoiding duplicates.
func (r *runner) shouldEchoFinalChoicesInCompletion(
	loop *eventLoopContext,
	finalChoices []model.Choice,
	finalStateDelta map[string][]byte,
) bool {
	if loop == nil {
		return true
	}
	if len(finalChoices) == 0 {
		return false
	}
	if loop.invocation != nil &&
		agent.IsGraphCompletionEventDisabled(loop.invocation) &&
		visibleCompletionAlreadyEmitted(loop, finalChoices, finalStateDelta) {
		return false
	}
	if loop.invocation == nil {
		return true
	}

	if !loop.invocation.RunOptions.GraphEmitFinalModelResponses {
		return true
	}

	finalResponseID := finalResponseIDFromStateDelta(finalStateDelta)
	if finalResponseID != "" {
		_, alreadyEmitted := loop.emittedAssistantResponseIDs[finalResponseID]
		return !alreadyEmitted
	}
	if !agent.IsGraphCompletionEventDisabled(loop.invocation) {
		return true
	}
	signature := assistantChoiceSignature(finalChoices)
	if signature == "" {
		return true
	}
	_, alreadyEmitted := loop.emittedAssistantChoiceSignatures[signature]
	return !alreadyEmitted
}

func visibleCompletionAlreadyEmitted(
	loop *eventLoopContext,
	finalChoices []model.Choice,
	finalStateDelta map[string][]byte,
) bool {
	if loop == nil {
		return false
	}
	finalResponseID := finalResponseIDFromStateDelta(finalStateDelta)
	if finalResponseID != "" {
		_, alreadyVisible := loop.visibleCompletionResponseIDs[finalResponseID]
		return alreadyVisible
	}
	signature := assistantChoiceSignature(finalChoices)
	if signature == "" {
		return false
	}
	_, alreadyVisible := loop.visibleCompletionChoiceSignatures[signature]
	return alreadyVisible
}

func shouldMarkCompletionSnapshotOnly(
	loop *eventLoopContext,
	choices []model.Choice,
	finalStateDelta map[string][]byte,
) bool {
	if loop == nil || len(choices) == 0 {
		return false
	}
	if !isResumeRun(loop) {
		return false
	}
	if runProducedAssistantContent(loop) {
		return false
	}
	currentFinalResponseID := finalResponseIDFromStateDelta(finalStateDelta)
	if currentFinalResponseID == "" {
		return false
	}
	if _, ok := loop.priorAssistantResponseIDs[currentFinalResponseID]; ok {
		return true
	}
	if loop.baselineFinalResponseID == "" {
		return false
	}
	return currentFinalResponseID == loop.baselineFinalResponseID
}

func isResumeRun(loop *eventLoopContext) bool {
	if loop == nil || loop.invocation == nil || loop.invocation.RunOptions.RuntimeState == nil {
		return false
	}
	switch cmd := loop.invocation.RunOptions.RuntimeState[graph.StateKeyCommand].(type) {
	case *graph.Command:
		return cmd != nil && (cmd.Resume != nil || len(cmd.ResumeMap) > 0)
	case graph.Command:
		return cmd.Resume != nil || len(cmd.ResumeMap) > 0
	case *graph.ResumeCommand:
		return cmd != nil && (cmd.Resume != nil || len(cmd.ResumeMap) > 0)
	case graph.ResumeCommand:
		return cmd.Resume != nil || len(cmd.ResumeMap) > 0
	default:
		return false
	}
}

func runProducedAssistantContent(loop *eventLoopContext) bool {
	if loop == nil {
		return false
	}
	return loop.freshAssistantContentProduced
}

func isSnapshotOnlyVisibleGraphCompletion(e *event.Event) bool {
	return e != nil &&
		graph.IsVisibleGraphCompletionEvent(e) &&
		graph.CompletionSnapshotOnlyFromStateDelta(e.StateDelta)
}

func cloneChoices(choices []model.Choice) []model.Choice {
	if len(choices) == 0 {
		return nil
	}
	cloned := make([]model.Choice, len(choices))
	for i, choice := range choices {
		cloned[i] = choice
		cloned[i].Message = cloneMessage(choice.Message)
		cloned[i].Delta = cloneMessage(choice.Delta)
		if choice.FinishReason != nil {
			reason := *choice.FinishReason
			cloned[i].FinishReason = &reason
		}
		cloned[i].Logprobs = cloneChoiceLogprobs(choice.Logprobs)
	}
	return cloned
}

func cloneMessage(message model.Message) model.Message {
	cloned := message
	cloned.ContentParts = cloneContentParts(message.ContentParts)
	cloned.ToolCalls = cloneToolCalls(message.ToolCalls)
	return cloned
}

func cloneContentParts(parts []model.ContentPart) []model.ContentPart {
	if parts == nil {
		return nil
	}
	cloned := make([]model.ContentPart, len(parts))
	for i, part := range parts {
		cloned[i] = part
		if part.Text != nil {
			text := *part.Text
			cloned[i].Text = &text
		}
		if part.Image != nil {
			image := *part.Image
			image.Data = bytes.Clone(part.Image.Data)
			cloned[i].Image = &image
		}
		if part.Audio != nil {
			audio := *part.Audio
			audio.Data = bytes.Clone(part.Audio.Data)
			cloned[i].Audio = &audio
		}
		if part.Video != nil {
			video := *part.Video
			video.Data = bytes.Clone(part.Video.Data)
			cloned[i].Video = &video
		}
		if part.File != nil {
			file := *part.File
			file.Data = bytes.Clone(part.File.Data)
			cloned[i].File = &file
		}
		if part.ContentRef != nil {
			contentRef := *part.ContentRef
			cloned[i].ContentRef = &contentRef
		}
	}
	return cloned
}

func cloneToolCalls(toolCalls []model.ToolCall) []model.ToolCall {
	if toolCalls == nil {
		return nil
	}
	cloned := make([]model.ToolCall, len(toolCalls))
	for i, toolCall := range toolCalls {
		cloned[i] = toolCall
		cloned[i].Function.Arguments = append([]byte(nil), toolCall.Function.Arguments...)
		if toolCall.Index != nil {
			index := *toolCall.Index
			cloned[i].Index = &index
		}
		cloned[i].ExtraFields = cloneAnyMap(toolCall.ExtraFields)
	}
	return cloned
}

func cloneAnyMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	cloned := make(map[string]any, len(values))
	for key, value := range values {
		cloned[key] = cloneAnyValue(value)
	}
	return cloned
}

func cloneAnySlice(values []any) []any {
	if values == nil {
		return nil
	}
	cloned := make([]any, len(values))
	for i, value := range values {
		cloned[i] = cloneAnyValue(value)
	}
	return cloned
}

func cloneAnyValue(value any) any {
	switch typed := value.(type) {
	case json.RawMessage:
		return append(json.RawMessage(nil), typed...)
	case []byte:
		return append([]byte(nil), typed...)
	case map[string]any:
		return cloneAnyMap(typed)
	case []any:
		return cloneAnySlice(typed)
	default:
		if cloned, ok := cloneReflectContainer(reflect.ValueOf(value)); ok {
			return cloned.Interface()
		}
		return typed
	}
}

func cloneReflectContainer(value reflect.Value) (reflect.Value, bool) {
	if !value.IsValid() {
		return value, false
	}
	switch value.Kind() {
	case reflect.Map:
		if value.IsNil() {
			return reflect.Zero(value.Type()), true
		}
		cloned := reflect.MakeMapWithSize(value.Type(), value.Len())
		iter := value.MapRange()
		for iter.Next() {
			mapValue := iter.Value()
			if clonedValue, ok := cloneReflectContainer(mapValue); ok &&
				clonedValue.Type().AssignableTo(value.Type().Elem()) {
				mapValue = clonedValue
			}
			cloned.SetMapIndex(iter.Key(), mapValue)
		}
		return cloned, true
	case reflect.Slice:
		if value.IsNil() {
			return reflect.Zero(value.Type()), true
		}
		cloned := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for i := 0; i < value.Len(); i++ {
			item := value.Index(i)
			if clonedItem, ok := cloneReflectContainer(item); ok &&
				clonedItem.Type().AssignableTo(value.Type().Elem()) {
				item = clonedItem
			}
			cloned.Index(i).Set(item)
		}
		return cloned, true
	case reflect.Array:
		cloned := reflect.New(value.Type()).Elem()
		for i := 0; i < value.Len(); i++ {
			item := value.Index(i)
			if clonedItem, ok := cloneReflectContainer(item); ok &&
				clonedItem.Type().AssignableTo(value.Type().Elem()) {
				item = clonedItem
			}
			cloned.Index(i).Set(item)
		}
		return cloned, true
	default:
		return value, false
	}
}

func cloneChoiceLogprobs(logprobs *model.Logprobs) *model.Logprobs {
	if logprobs == nil {
		return nil
	}
	cloned := &model.Logprobs{}
	if logprobs.Content == nil {
		return cloned
	}
	cloned.Content = make([]model.TokenLogprob, len(logprobs.Content))
	for i, token := range logprobs.Content {
		cloned.Content[i] = model.TokenLogprob{
			Token:   token.Token,
			Logprob: token.Logprob,
			Bytes:   append([]int(nil), token.Bytes...),
		}
		if token.TopLogprobs != nil {
			cloned.Content[i].TopLogprobs = make([]model.TopLogprob, len(token.TopLogprobs))
			for j, top := range token.TopLogprobs {
				cloned.Content[i].TopLogprobs[j] = model.TopLogprob{
					Token:   top.Token,
					Logprob: top.Logprob,
					Bytes:   append([]int(nil), top.Bytes...),
				}
			}
		}
	}
	return cloned
}

func assistantChoiceSignature(choices []model.Choice) string {
	if len(choices) == 0 {
		return ""
	}
	type signatureChoice struct {
		Role    model.Role `json:"role"`
		Content string     `json:"content"`
	}
	var signatureChoices []signatureChoice
	for _, choice := range choices {
		if choice.Message.Role != model.RoleAssistant ||
			choice.Message.Content == "" {
			continue
		}
		signatureChoices = append(signatureChoices, signatureChoice{
			Role:    choice.Message.Role,
			Content: choice.Message.Content,
		})
	}
	if len(signatureChoices) == 0 {
		return ""
	}
	b, err := json.Marshal(signatureChoices)
	if err != nil {
		return ""
	}
	return string(b)
}

func finalResponseIDFromStateDelta(finalStateDelta map[string][]byte) string {
	return graph.FinalResponseIDFromStateDelta(finalStateDelta)
}

func baselineFinalResponseID(sess *session.Session, runtimeState map[string]any) string {
	if sess != nil && len(sess.State) > 0 {
		if responseID := finalResponseIDFromStateDelta(map[string][]byte(sess.State)); responseID != "" {
			return responseID
		}
	}
	return baselineFinalResponseIDFromRuntimeState(runtimeState)
}

func collectPriorAssistantResponseIDs(sess *session.Session) map[string]struct{} {
	if sess == nil || len(sess.Events) == 0 {
		return nil
	}
	var responseIDs map[string]struct{}
	for i := range sess.Events {
		evt := &sess.Events[i]
		if evt.Response == nil || evt.IsPartial {
			continue
		}
		if isGraphCompletionEvent(evt) {
			continue
		}
		if !eventHasAssistantMessageContent(evt) {
			continue
		}
		responseID := evt.Response.ID
		if graph.IsVisibleGraphCompletionEvent(evt) {
			if visibleResponseID := finalResponseIDFromStateDelta(evt.StateDelta); visibleResponseID != "" {
				responseID = visibleResponseID
			}
		}
		if responseID == "" {
			continue
		}
		if responseIDs == nil {
			responseIDs = make(map[string]struct{})
		}
		responseIDs[responseID] = struct{}{}
	}
	return responseIDs
}

func collectPriorAssistantResponseIDsForLineage(
	loop *eventLoopContext,
	sess *session.Session,
	lineageKey string,
) map[string]struct{} {
	if sess == nil || len(sess.Events) == 0 {
		return nil
	}
	var responseIDs map[string]struct{}
	for i := range sess.Events {
		evt := &sess.Events[i]
		if interruptedAssistantLineageKey(loop, evt) != lineageKey {
			continue
		}
		if evt.Response == nil || evt.IsPartial {
			continue
		}
		if isGraphCompletionEvent(evt) {
			continue
		}
		if !eventHasAssistantMessageContent(evt) {
			continue
		}
		responseID := evt.Response.ID
		if graph.IsVisibleGraphCompletionEvent(evt) {
			if visibleResponseID := finalResponseIDFromStateDelta(evt.StateDelta); visibleResponseID != "" {
				responseID = visibleResponseID
			}
		}
		if responseID == "" {
			continue
		}
		if responseIDs == nil {
			responseIDs = make(map[string]struct{})
		}
		responseIDs[responseID] = struct{}{}
	}
	return responseIDs
}

func collectPriorAssistantChoiceSignatures(sess *session.Session) map[string]struct{} {
	if sess == nil || len(sess.Events) == 0 {
		return nil
	}
	var signatures map[string]struct{}
	for i := range sess.Events {
		evt := &sess.Events[i]
		if evt.Response == nil || evt.IsPartial {
			continue
		}
		if isGraphCompletionEvent(evt) || !eventHasAssistantMessageContent(evt) {
			continue
		}
		signature := interruptedAssistantSignatureKey(
			evt.RequestID,
			evt.InvocationID,
			evt.Response.Choices,
		)
		if signature == "" {
			continue
		}
		if signatures == nil {
			signatures = make(map[string]struct{})
		}
		signatures[signature] = struct{}{}
	}
	return signatures
}

func collectPriorAssistantChoiceSignaturesForLineage(
	loop *eventLoopContext,
	sess *session.Session,
	lineageKey string,
) map[string]struct{} {
	if sess == nil || len(sess.Events) == 0 {
		return nil
	}
	var signatures map[string]struct{}
	for i := range sess.Events {
		evt := &sess.Events[i]
		if interruptedAssistantLineageKey(loop, evt) != lineageKey {
			continue
		}
		if evt.Response == nil || evt.IsPartial {
			continue
		}
		if isGraphCompletionEvent(evt) || !eventHasAssistantMessageContent(evt) {
			continue
		}
		signature := interruptedAssistantSignatureKey(
			evt.RequestID,
			evt.InvocationID,
			evt.Response.Choices,
		)
		if signature == "" {
			continue
		}
		if signatures == nil {
			signatures = make(map[string]struct{})
		}
		signatures[signature] = struct{}{}
	}
	return signatures
}

func interruptedAssistantSignatureKey(
	requestID string,
	invocationID string,
	choices []model.Choice,
) string {
	signature := assistantChoiceSignature(choices)
	if signature == "" {
		return ""
	}
	switch {
	case requestID != "" && invocationID != "":
		return requestID + "\x00" + invocationID + "\x00" + signature
	case requestID != "":
		return requestID + "\x00" + signature
	case invocationID != "":
		return invocationID + "\x00" + signature
	default:
		return signature
	}
}

func baselineFinalResponseIDFromRuntimeState(runtimeState map[string]any) string {
	if len(runtimeState) == 0 {
		return ""
	}
	if responseID, ok := stringValueFromRuntimeState(runtimeState[graph.StateKeyLastResponseID]); ok {
		return responseID
	}
	return completionMetadataFinalResponseID(runtimeState[graph.MetadataKeyCompletion])
}

func stringValueFromRuntimeState(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		if v == "" {
			return "", false
		}
		return v, true
	case []byte:
		if len(v) == 0 {
			return "", false
		}
		var s string
		if err := json.Unmarshal(v, &s); err == nil && s != "" {
			return s, true
		}
		raw := strings.TrimSpace(string(v))
		if raw == "" {
			return "", false
		}
		if strings.HasPrefix(raw, "{") ||
			strings.HasPrefix(raw, "[") ||
			strings.HasPrefix(raw, "\"") {
			return "", false
		}
		if raw != "" {
			return raw, true
		}
	}
	return "", false
}

func completionMetadataFinalResponseID(value any) string {
	switch v := value.(type) {
	case graph.CompletionMetadata:
		return v.FinalResponseID
	case *graph.CompletionMetadata:
		if v != nil {
			return v.FinalResponseID
		}
	case map[string]any:
		if responseID, ok := v["finalResponseID"].(string); ok {
			return responseID
		}
	case string:
		if v == "" {
			return ""
		}
		var metadata graph.CompletionMetadata
		if err := json.Unmarshal([]byte(v), &metadata); err == nil {
			return metadata.FinalResponseID
		}
	case []byte:
		if len(v) == 0 {
			return ""
		}
		var metadata graph.CompletionMetadata
		if err := json.Unmarshal(v, &metadata); err == nil {
			return metadata.FinalResponseID
		}
	}
	return ""
}

func finalResponseTextFromStateDelta(finalStateDelta map[string][]byte) string {
	if finalStateDelta == nil {
		return ""
	}
	raw, ok := finalStateDelta[graph.StateKeyLastResponse]
	if !ok || len(raw) == 0 {
		return ""
	}
	var responseText string
	if err := json.Unmarshal(raw, &responseText); err != nil {
		return ""
	}
	return responseText
}

func assistantChoicePrimaryContent(choices []model.Choice) string {
	for _, choice := range choices {
		if choice.Message.Role != model.RoleAssistant ||
			choice.Message.Content == "" {
			continue
		}
		return choice.Message.Content
	}
	return ""
}

func (r *runner) rewriteUserMessage(
	ctx context.Context,
	appName string,
	userID string,
	sessionID string,
	message model.Message,
	ro agent.RunOptions,
) ([]model.Message, error) {
	if ro.UserMessageRewriter == nil {
		return []model.Message{message}, nil
	}
	rewritten, err := ro.UserMessageRewriter(ctx, &agent.UserMessageRewriteArgs{
		AppName:         appName,
		UserID:          userID,
		SessionID:       sessionID,
		RequestID:       ro.RequestID,
		OriginalMessage: message,
	})
	if err != nil {
		return nil, err
	}
	if len(rewritten) == 0 {
		return nil, fmt.Errorf("runner: user message rewriter returned no messages")
	}
	for i := range rewritten {
		if rewritten[i].Role == "" && model.HasPayload(rewritten[i]) {
			rewritten[i].Role = model.RoleUser
		}
	}
	return rewritten, nil
}

func (r *runner) resolveCurrentTurnMessages(
	ctx context.Context,
	appName string,
	userID string,
	sessionID string,
	message model.Message,
	ro agent.RunOptions,
) (model.Message, []model.Message, error) {
	if ro.UserMessageRewriter == nil {
		return message, nil, nil
	}
	currentTurnMessages, err := r.rewriteUserMessage(
		ctx,
		appName,
		userID,
		sessionID,
		message,
		ro,
	)
	if err != nil {
		return model.Message{}, nil, err
	}
	return currentTurnMessages[len(currentTurnMessages)-1], filterPayloadMessages(currentTurnMessages), nil
}

func (r *runner) persistCurrentTurnMessages(
	ctx context.Context,
	sess *session.Session,
	invocation *agent.Invocation,
	ag agent.Agent,
	message model.Message,
	persistedCurrentTurnMessages []model.Message,
	ro agent.RunOptions,
) error {
	var err error
	switch {
	case ro.UserMessageRewriter == nil:
		var historySeeded bool
		historySeeded, err = r.seedSessionHistory(
			ctx,
			sess,
			invocation,
			ag,
			message,
			ro,
		)
		if err == nil {
			err = r.appendIncomingMessage(ctx, sess, invocation, ag, message, ro, historySeeded)
		}
	case sess.GetEventCount() == 0:
		initialMessages := mergeCurrentTurnMessagesIntoSeed(
			ro.Messages,
			message,
			persistedCurrentTurnMessages,
		)
		err = r.appendMessagesAsSessionEvents(
			ctx,
			sess,
			invocation,
			ag,
			initialMessages,
		)
	default:
		err = r.appendSessionMessages(ctx, sess, invocation, ag, persistedCurrentTurnMessages)
	}
	if err != nil {
		return err
	}
	if steer.Enabled(invocation) {
		return verifyRequiredInitialEvents(invocation)
	}
	return nil
}

// shouldAppendUserMessage checks if the incoming user message should be
// appended to the session.
func shouldAppendUserMessage(message model.Message, seed []model.Message) bool {
	return coveredSeedUserMessageIndex(message, seed) == -1
}

func coveredSeedUserMessageIndex(
	message model.Message,
	seed []model.Message,
) int {
	if len(seed) == 0 || message.Role != model.RoleUser {
		return -1
	}
	// Only a trailing seeded user turn can cover the incoming user message.
	for i := len(seed) - 1; i >= 0; i-- {
		if (!model.HasPayload(seed[i]) && len(seed[i].ToolCalls) == 0) || seed[i].Role == model.RoleSystem {
			continue
		}
		if seed[i].Role != model.RoleUser {
			return -1
		}
		if model.MessagesEqual(seed[i], message) {
			return i
		}
		return -1
	}
	return -1
}

func pendingSeedMessages(
	seed []model.Message,
	currentTurnIndex int,
) []pendingSessionMessage {
	pending := make([]pendingSessionMessage, 0, len(seed))
	for i, message := range seed {
		pending = append(pending, pendingSessionMessage{
			message:       message,
			seededHistory: i != currentTurnIndex,
			currentTurn:   i == currentTurnIndex,
		})
	}
	return pending
}

func mergeCurrentTurnMessagesIntoSeed(
	seed []model.Message,
	original model.Message,
	currentTurn []model.Message,
) []pendingSessionMessage {
	pendingCurrent := make([]pendingSessionMessage, 0, len(currentTurn))
	for _, message := range currentTurn {
		pendingCurrent = append(pendingCurrent, pendingSessionMessage{
			message:     message,
			currentTurn: true,
		})
	}
	if len(currentTurn) == 0 {
		return pendingSeedMessages(seed, -1)
	}
	if len(seed) == 0 {
		return pendingCurrent
	}
	insertIndex := -1
	for i := len(seed) - 1; i >= 0; i-- {
		if seed[i].Role != model.RoleUser {
			continue
		}
		if model.MessagesEqual(seed[i], original) {
			insertIndex = i
		}
		break
	}
	if insertIndex == -1 {
		merged := pendingSeedMessages(seed, -1)
		merged = append(merged, pendingCurrent...)
		return merged
	}
	merged := make([]pendingSessionMessage, 0, len(seed)-1+len(currentTurn))
	merged = append(merged, pendingSeedMessages(seed[:insertIndex], -1)...)
	merged = append(merged, pendingCurrent...)
	merged = append(merged, pendingSeedMessages(seed[insertIndex+1:], -1)...)
	return merged
}

func filterPayloadMessages(messages []model.Message) []model.Message {
	if len(messages) == 0 {
		return nil
	}
	filtered := make([]model.Message, 0, len(messages))
	for _, msg := range messages {
		if !model.HasPayload(msg) {
			continue
		}
		filtered = append(filtered, msg)
	}
	return filtered
}

func normalizeQueuedUserMessage(
	message model.Message,
) (model.Message, error) {
	if message.Role == "" && model.HasPayload(message) {
		message.Role = model.RoleUser
	}
	if message.Role != model.RoleUser || !model.HasPayload(message) {
		return model.Message{}, ErrInvalidQueuedUserMessage
	}
	if !queuedUserMessageContentPartsSupported(message.ContentParts) {
		return model.Message{}, ErrInvalidQueuedUserMessage
	}
	return message, nil
}

func queuedUserMessageContentPartsSupported(parts []model.ContentPart) bool {
	for _, part := range parts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text == nil {
				return false
			}
		case model.ContentTypeImage:
			if part.Image == nil {
				return false
			}
			if !queuedUserMessageURLOrDataSupported(part.Image.URL, part.Image.Data) {
				return false
			}
		case model.ContentTypeAudio:
			if part.Audio == nil {
				return false
			}
			if !queuedUserMessageURLOrDataSupported(part.Audio.URL, part.Audio.Data) {
				return false
			}
		case model.ContentTypeVideo:
			if part.Video == nil {
				return false
			}
			if !queuedUserMessageURLOrDataSupported(part.Video.URL, part.Video.Data) {
				return false
			}
		case model.ContentTypeFile:
			if part.File == nil {
				return false
			}
			if strings.TrimSpace(part.File.FileID) == "" &&
				strings.TrimSpace(part.File.URL) == "" &&
				len(part.File.Data) == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func queuedUserMessageURLOrDataSupported(url string, data []byte) bool {
	return strings.TrimSpace(url) != "" || len(data) > 0
}

// ensureErrorEventContent ensures that error events have valid content.
// This is necessary because some models return error responses without content,
// which would otherwise be discarded by the session service.
func ensureErrorEventContent(e *event.Event) {
	if e == nil || e.Response == nil || e.Response.Error == nil {
		return
	}
	// If content is valid (non-empty), do nothing.
	if e.IsValidContent() {
		return
	}

	// Ensure Choices slice exists
	if len(e.Response.Choices) == 0 {
		e.Response.Choices = []model.Choice{{
			Index: 0,
			Message: model.Message{
				Role: model.RoleAssistant,
			},
		}}
	}

	// Populate content if empty
	if e.Response.Choices[0].Message.Content == "" {
		e.Response.Choices[0].Message.Content = errorcontent.FallbackMessage
		errorcontent.MarkSynthetic(e)
	}

	// Ensure FinishReason is set
	if e.Response.Choices[0].FinishReason == nil {
		reason := "error"
		e.Response.Choices[0].FinishReason = &reason
	}
}

func errorEventWithContent(e *event.Event) *event.Event {
	if e == nil || e.Response == nil || e.Response.Error == nil {
		return e
	}
	if e.IsValidContent() {
		return e
	}

	// Preserve event identity but repair content on an owned response copy.
	eventCopy := *e
	eventCopy.Response = e.Response.Clone()
	ensureErrorEventContent(&eventCopy)

	return &eventCopy
}

// RunWithMessages is a convenience helper that lets callers pass a full
// conversation history ([]model.Message) directly. The messages seed the LLM
// request while the runner continues to merge in newer session events. It
// preserves backward compatibility by delegating to Runner.Run with an empty
// message and a RunOption that carries the conversation history.
func RunWithMessages(
	ctx context.Context,
	r Runner,
	userID string,
	sessionID string,
	messages []model.Message,
	runOpts ...agent.RunOption,
) (<-chan *event.Event, error) {
	runOpts = append(runOpts, agent.WithMessages(messages))
	// Derive the latest user message for invocation state compatibility
	// (e.g., used by GraphAgent to set initial user_input).
	var latestUser model.Message
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == model.RoleUser && model.HasPayload(messages[i]) {
			latestUser = messages[i]
			break
		}
	}
	return r.Run(ctx, userID, sessionID, latestUser, runOpts...)
}

// enqueueAutoMemoryJob triggers auto memory extraction if memory service is
// configured.
func (r *runner) enqueueAutoMemoryJob(ctx context.Context, sess *session.Session) {
	if r.memoryService == nil || sess == nil {
		return
	}
	if err := r.memoryService.EnqueueAutoMemoryJob(ctx, sess); err != nil {
		log.DebugfContext(ctx, "Auto memory extraction skipped or failed: %v", err)
		return
	}
}

// enqueueEvolutionLearningJob triggers evolution extraction if the evolution
// service is configured. The runner-driven hook submits the session
// without an Outcome (online services have no evaluator); benchmark
// runners and RLHF pipelines that DO have an evaluator should attach
// the service themselves and call EnqueueLearningJob with a populated
// Outcome instead of relying on this hook.
//
// NOTE: We use context.WithoutCancel because this is called from the
// runner completion handler (defer), at which point the request context
// may already be cancelled (e.g. WeCom one-shot response mode). The
// evolution worker manages its own timeouts internally.
func (r *runner) enqueueEvolutionLearningJob(ctx context.Context, sess *session.Session) {
	if r.evolutionService == nil || sess == nil {
		return
	}
	enqueueCtx := context.WithoutCancel(ctx)
	if err := r.evolutionService.EnqueueLearningJob(enqueueCtx, evolution.LearningJob{Session: sess}); err != nil {
		log.DebugfContext(ctx, "Evolution learning job skipped or failed: %v", err)
		return
	}
}

func (r *runner) enqueueSessionIngest(
	ctx context.Context,
	sess *session.Session,
	inv *agent.Invocation,
) {
	if r.ingestor == nil || sess == nil {
		return
	}
	opts := r.defaultIngestOptions(sess, inv)
	if err := r.ingestor.IngestSession(ctx, sess, opts...); err != nil {
		log.DebugfContext(ctx, "Session ingest skipped or failed: %v", err)
	}
}

// defaultIngestOptions builds the per-request ingestion options the runner
// passes to Ingestor.IngestSession on each turn. The defaults thread the
// session ID through as run_id and the active invocation's agent name through
// as agent_id, giving downstream backends (e.g. mem0) natural grouping keys
// without requiring callers to construct options manually.
func (r *runner) defaultIngestOptions(
	sess *session.Session,
	inv *agent.Invocation,
) []session.IngestOption {
	var opts []session.IngestOption
	if sess != nil && sess.ID != "" {
		opts = append(opts, session.WithIngestRunID(sess.ID))
	}
	agentName := ""
	if inv != nil {
		agentName = inv.AgentName
	}
	if agentName == "" {
		agentName = r.defaultAgentName
	}
	if agentName != "" {
		opts = append(opts, session.WithIngestAgentID(agentName))
	}
	return opts
}
