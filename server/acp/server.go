//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package acp exposes a runner through Agent Client Protocol (ACP) v1.
//
// A newer prompt replaces an active prompt only after the active prompt stops.
// If it does not stop in time, the newer prompt receives a JSON-RPC internal
// error with data.reason "previous_prompt_still_stopping", and the session
// rejects subsequent prompts with data.reason "session_unusable" until it is
// closed by the client.
package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	defaultImplementationName    = "trpc-agent-go"
	defaultImplementationVersion = "dev"
	defaultUserID                = "acp"
	// trpc-mcp-go allows five seconds for graceful stdio shutdown before it
	// force-kills the process. Keep the outer session close deadline longer.
	defaultShutdownTimeout    = 10 * time.Second
	defaultPromptDrainTimeout = time.Second
	defaultPromptStopTimeout  = 2 * time.Second
)

var (
	errPromptCanceledBeforeStart = errors.New("prompt canceled before start")
	errPromptDrainTimedOut       = errors.New("prompt event drain timed out")
	errSessionCloseTimedOut      = errors.New("session close timed out")
)

const (
	errorReasonPreviousPromptStillStopping = "previous_prompt_still_stopping"
	errorReasonSessionUnusable             = "session_unusable"
	errorActionCloseSession                = "close_session"
)

// Session describes an ACP session when run options are resolved.
type Session struct {
	ID  string
	CWD string
}

// RunOptionsFunc returns request-scoped runner options for an ACP session.
type RunOptionsFunc func(Session) []agent.RunOption

// Option configures a Server.
type Option func(*options)

type options struct {
	userID                 string
	implementationName     string
	implementationVer      string
	sessionIDGenerator     func() string
	runOptions             []agent.RunOption
	runOptionsFunc         RunOptionsFunc
	reasoningEnabled       bool
	clientFileReadEnabled  bool
	clientFileWriteEnabled bool
}

// WithUserID sets the runner user ID shared by sessions on this server.
func WithUserID(userID string) Option {
	return func(options *options) {
		options.userID = userID
	}
}

// WithImplementation sets the implementation metadata returned by initialize.
func WithImplementation(name, version string) Option {
	return func(options *options) {
		options.implementationName = name
		options.implementationVer = version
	}
}

// WithRunOptions adds static options to every runner invocation.
// Existing tools on the selected agent take precedence over session tools with
// the same name.
func WithRunOptions(runOptions ...agent.RunOption) Option {
	return func(options *options) {
		options.runOptions = append(options.runOptions, runOptions...)
	}
}

// WithRunOptionsFunc sets a function that derives runner options from an ACP
// session. It can use Session.CWD to configure a request-scoped coding agent.
// Existing tools on the selected agent take precedence over session tools with
// the same name.
func WithRunOptionsFunc(runOptionsFunc RunOptionsFunc) Option {
	return func(options *options) {
		options.runOptionsFunc = runOptionsFunc
	}
}

// WithReasoningContentEnabled controls whether model reasoning is exposed as
// ACP agent_thought_chunk updates. It is disabled by default.
func WithReasoningContentEnabled(enabled bool) Option {
	return func(options *options) {
		options.reasoningEnabled = enabled
	}
}

// WithClientFileReadEnabled controls whether ACP client file reads are exposed
// as model tools. It is disabled by default.
func WithClientFileReadEnabled(enabled bool) Option {
	return func(options *options) {
		options.clientFileReadEnabled = enabled
	}
}

// WithClientFileWriteEnabled controls whether ACP client file writes are
// exposed as model tools. It is disabled by default.
func WithClientFileWriteEnabled(enabled bool) Option {
	return func(options *options) {
		options.clientFileWriteEnabled = enabled
	}
}

// Server adapts a runner to ACP connections.
type Server struct {
	runner                 runner.Runner
	managedRunner          runner.ManagedRunner
	userID                 string
	implementation         acpsdk.Implementation
	sessionIDGenerator     func() string
	runOptions             []agent.RunOption
	runOptionsFunc         RunOptionsFunc
	reasoningEnabled       bool
	clientFileReadEnabled  bool
	clientFileWriteEnabled bool
	sessionMu              sync.Mutex
	activeSessionIDs       map[string]struct{}
}

// New creates an ACP server backed by a runner.
func New(r runner.Runner, opts ...Option) (*Server, error) {
	if r == nil {
		return nil, errors.New("acp: runner is required")
	}
	options := options{
		userID:             defaultUserID,
		implementationName: defaultImplementationName,
		implementationVer:  defaultImplementationVersion,
		sessionIDGenerator: uuid.NewString,
	}
	for _, opt := range opts {
		opt(&options)
	}
	if options.userID == "" {
		return nil, errors.New("acp: user ID is required")
	}
	if options.implementationName == "" {
		return nil, errors.New("acp: implementation name is required")
	}
	if options.implementationVer == "" {
		return nil, errors.New("acp: implementation version is required")
	}
	if options.sessionIDGenerator == nil {
		return nil, errors.New("acp: session ID generator is required")
	}
	server := &Server{
		runner:                 r,
		userID:                 options.userID,
		implementation:         acpsdk.Implementation{Name: options.implementationName, Version: options.implementationVer},
		sessionIDGenerator:     options.sessionIDGenerator,
		runOptions:             append([]agent.RunOption(nil), options.runOptions...),
		runOptionsFunc:         options.runOptionsFunc,
		reasoningEnabled:       options.reasoningEnabled,
		clientFileReadEnabled:  options.clientFileReadEnabled,
		clientFileWriteEnabled: options.clientFileWriteEnabled,
		activeSessionIDs:       make(map[string]struct{}),
	}
	server.managedRunner, _ = r.(runner.ManagedRunner)
	return server, nil
}

type connection struct {
	conn  *acpsdk.AgentSideConnection
	agent *protocolAgent
}

func (c *connection) done() <-chan struct{} {
	return c.conn.Done()
}

func (s *Server) connect(input io.Reader, output io.Writer) (*connection, error) {
	if input == nil {
		return nil, errors.New("acp: input is required")
	}
	if output == nil {
		return nil, errors.New("acp: output is required")
	}
	protocolAgent := newProtocolAgent(s)
	// The SDK starts its receive goroutine before storing the connection field
	// it later reads when a prompt registers. Gate reads until construction and
	// our connection wiring are complete.
	ready := make(chan struct{})
	sdkConnection := acpsdk.NewAgentSideConnection(
		protocolAgent,
		output,
		&connectionReadyReader{reader: input, ready: ready},
	)
	protocolAgent.connection = sdkConnection
	close(ready)
	return &connection{conn: sdkConnection, agent: protocolAgent}, nil
}

type connectionReadyReader struct {
	reader io.Reader
	ready  <-chan struct{}
}

func (r *connectionReadyReader) Read(buffer []byte) (int, error) {
	<-r.ready
	return r.reader.Read(buffer)
}

// Serve connects an ACP client and blocks until the peer disconnects or ctx is
// canceled. Callers remain responsible for closing their transport.
//
// When output is the process standard output, framework logs must not use that
// stream. log.Default and log.ContextDefault write to os.Stdout unless the
// caller replaces them. Assign both to a logger that writes to os.Stderr
// before calling Serve. Initialize may warn before its response when a client
// file tool is enabled and the client does not advertise the matching
// capability. That warning uses the framework logger and would otherwise share
// the JSON-RPC stream.
func (s *Server) Serve(ctx context.Context, input io.Reader, output io.Writer) error {
	connection, err := s.connect(input, output)
	if err != nil {
		log.ErrorContext(ctx, "Failed to create ACP connection", "error", err)
		return err
	}
	log.DebugContext(ctx, "ACP connection established")
	defer log.DebugContext(ctx, "ACP connection closed")
	defer connection.agent.shutdown()
	select {
	case <-connection.done():
		return nil
	case <-ctx.Done():
		log.DebugContext(ctx, "ACP connection canceled", "error", ctx.Err())
		return ctx.Err()
	}
}

type protocolAgent struct {
	server     *Server
	connection clientConnection
	sessions   map[string]*sessionState
	// closingSessions tracks sessions removed for an explicit close until their
	// prompt is stopped and their MCP resources are closed. Failed close states
	// are retained so another close request cannot report a false success.
	closingSessions    map[string]*sessionCloseState
	clientFileMu       sync.RWMutex
	clientFileRead     bool
	clientFileWrite    bool
	promptDrainTimeout time.Duration
	promptStopTimeout  time.Duration
	shuttingDown       bool
	mcpSetupCtx        context.Context
	mcpSetupCancel     context.CancelFunc
	mcpSetupWG         sync.WaitGroup
	mu                 sync.Mutex
}

type clientConnection interface {
	ReadTextFile(context.Context, acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error)
	WriteTextFile(context.Context, acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error)
	RequestPermission(context.Context, acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error)
	SessionUpdate(context.Context, acpsdk.SessionNotification) error
}

type promptExecution struct {
	requestID   string
	cancel      context.CancelFunc
	done        chan struct{}
	toolCallIDs *toolCallIDMapper
	// stopErr is set before done is closed when cancellation cannot finish cleanly.
	stopErr error

	managedCancelMu       sync.Mutex
	managedCancelInFlight bool
	managedCancelAccepted bool
}

func (p *promptExecution) startManagedCancel() bool {
	p.managedCancelMu.Lock()
	defer p.managedCancelMu.Unlock()
	if p.managedCancelInFlight || p.managedCancelAccepted {
		return false
	}
	p.managedCancelInFlight = true
	return true
}

func (p *promptExecution) finishManagedCancel(accepted bool) {
	p.managedCancelMu.Lock()
	p.managedCancelInFlight = false
	p.managedCancelAccepted = accepted
	p.managedCancelMu.Unlock()
}

type sessionCloseState struct {
	done chan struct{}
	err  error
}

type sessionState struct {
	id           string
	cwd          string
	tools        []tool.Tool
	toolSets     []tool.ToolSet
	toolCallIDs  *toolCallIDMapper
	writeAllowed bool
	closed       bool
	activePrompt *promptExecution
	// unusableCause records why the session must not be used for another
	// prompt. It is set once and cleared only by removing the session.
	unusableCause string
	promptMu      sync.Mutex
	mu            sync.Mutex

	nextToolCallID atomic.Uint64
}

// markUnusableLocked records that the session cannot accept another prompt.
// The caller must hold s.mu.
func (s *sessionState) markUnusableLocked() {
	if s.unusableCause == "" {
		s.unusableCause = errorReasonPreviousPromptStillStopping
	}
}

func (s *sessionState) markUnusable() {
	s.mu.Lock()
	s.markUnusableLocked()
	s.mu.Unlock()
}

func newProtocolAgent(server *Server) *protocolAgent {
	setupCtx, setupCancel := context.WithCancel(context.Background())
	return &protocolAgent{
		server:             server,
		sessions:           make(map[string]*sessionState),
		closingSessions:    make(map[string]*sessionCloseState),
		promptDrainTimeout: defaultPromptDrainTimeout,
		promptStopTimeout:  defaultPromptStopTimeout,
		mcpSetupCtx:        setupCtx,
		mcpSetupCancel:     setupCancel,
	}
}

func (a *protocolAgent) Initialize(
	ctx context.Context,
	request acpsdk.InitializeRequest,
) (acpsdk.InitializeResponse, error) {
	log.DebugContext(
		ctx,
		"Received ACP initialize request",
		"protocol_version",
		request.ProtocolVersion,
		"client_file_read",
		request.ClientCapabilities.Fs.ReadTextFile,
		"client_file_write",
		request.ClientCapabilities.Fs.WriteTextFile,
	)
	a.setClientFileCapabilities(request.ClientCapabilities.Fs)
	a.warnUnsupportedClientFileCapabilities(ctx, request.ClientCapabilities.Fs)
	protocolVersion := request.ProtocolVersion
	if protocolVersion != acpsdk.ProtocolVersionNumber {
		protocolVersion = acpsdk.ProtocolVersionNumber
	}
	implementation := a.server.implementation
	log.DebugContext(
		ctx,
		"ACP initialize completed",
		"protocol_version",
		protocolVersion,
		"implementation",
		implementation.Name,
		"implementation_version",
		implementation.Version,
	)
	return acpsdk.InitializeResponse{
		ProtocolVersion: protocolVersion,
		AgentCapabilities: acpsdk.AgentCapabilities{
			McpCapabilities: acpsdk.McpCapabilities{
				Http: true,
			},
			SessionCapabilities: acpsdk.SessionCapabilities{
				Close: &acpsdk.SessionCloseCapabilities{},
			},
		},
		AgentInfo:   &implementation,
		AuthMethods: []acpsdk.AuthMethod{},
	}, nil
}

func (a *protocolAgent) NewSession(
	ctx context.Context,
	request acpsdk.NewSessionRequest,
) (acpsdk.NewSessionResponse, error) {
	log.DebugContext(
		ctx,
		"Creating ACP session",
		"cwd",
		request.Cwd,
		"mcp_server_count",
		len(request.McpServers),
		"additional_directory_count",
		len(request.AdditionalDirectories),
	)
	if !filepath.IsAbs(request.Cwd) {
		log.DebugContext(ctx, "Rejected ACP session with relative cwd", "cwd", request.Cwd)
		return acpsdk.NewSessionResponse{}, acpsdk.NewInvalidParams(
			map[string]any{"cwd": "must be an absolute path"},
		)
	}
	if len(request.AdditionalDirectories) != 0 {
		log.DebugContext(
			ctx,
			"Rejected ACP session with additional directories",
			"additional_directory_count",
			len(request.AdditionalDirectories),
		)
		return acpsdk.NewSessionResponse{}, acpsdk.NewInvalidParams(
			map[string]any{"additionalDirectories": "additional directories are not supported"},
		)
	}
	if a.isShuttingDown() {
		log.DebugContext(
			ctx,
			"Rejected ACP session because the connection is shutting down",
			"cwd",
			request.Cwd,
		)
		return acpsdk.NewSessionResponse{}, protocolShuttingDownError()
	}
	setupCtx, finishSetup, err := a.beginMCPSetup(ctx)
	if err != nil {
		log.DebugContext(
			ctx,
			"Rejected ACP session because the connection is shutting down",
			"cwd",
			request.Cwd,
		)
		return acpsdk.NewSessionResponse{}, err
	}
	defer finishSetup()
	tools, toolSets, err := initializeMCPServers(setupCtx, request.McpServers)
	if err != nil {
		log.DebugContext(
			ctx,
			"Failed to initialize ACP session tools",
			"cwd",
			request.Cwd,
			"mcp_server_count",
			len(request.McpServers),
			"error",
			err,
		)
		return acpsdk.NewSessionResponse{}, err
	}
	sessionID, err := a.server.reserveSessionID()
	if err != nil {
		log.ErrorContext(ctx, "Failed to allocate ACP session ID", "error", err)
		closeMCPServers(ctx, toolSets, defaultShutdownTimeout)
		return acpsdk.NewSessionResponse{}, err
	}
	session := &sessionState{
		id:       sessionID,
		cwd:      request.Cwd,
		tools:    tools,
		toolSets: toolSets,
	}
	session.toolCallIDs = newToolCallIDMapper(session.allocateToolCallID)
	session.tools = append(session.tools, a.newClientFileTools(session)...)
	if err := validateSessionToolNames(session.tools); err != nil {
		log.WarnContext(
			ctx,
			"Rejected ACP session with conflicting tool names",
			"session_id",
			sessionID,
			"error",
			err,
		)
		closeMCPServers(ctx, toolSets, defaultShutdownTimeout)
		a.server.releaseSessionID(sessionID)
		return acpsdk.NewSessionResponse{}, err
	}
	a.mu.Lock()
	if a.shuttingDown {
		a.mu.Unlock()
		closeMCPServers(ctx, toolSets, defaultShutdownTimeout)
		a.server.releaseSessionID(sessionID)
		log.DebugContext(
			ctx,
			"Rejected ACP session because the connection is shutting down",
			"session_id",
			sessionID,
		)
		return acpsdk.NewSessionResponse{}, protocolShuttingDownError()
	}
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		closeMCPServers(ctx, toolSets, defaultShutdownTimeout)
		a.server.releaseSessionID(sessionID)
		log.DebugContext(
			ctx,
			"Rejected ACP session because the request was canceled",
			"session_id",
			sessionID,
		)
		return acpsdk.NewSessionResponse{}, err
	}
	a.sessions[sessionID] = session
	a.mu.Unlock()
	log.DebugContext(
		ctx,
		"ACP session created",
		"session_id",
		sessionID,
		"cwd",
		session.cwd,
		"tool_count",
		len(session.tools),
		"mcp_server_count",
		len(session.toolSets),
	)
	return acpsdk.NewSessionResponse{SessionId: acpsdk.SessionId(sessionID)}, nil
}

func (a *protocolAgent) isShuttingDown() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.shuttingDown
}

// beginMCPSetup registers session MCP initialization with connection shutdown.
// Shutdown cancels the returned context and waits until finish is called.
// finish runs after NewSession performs the existing MCP cleanup, so a new MCP
// client cannot be initialized after Serve returns. finish is idempotent.
func (a *protocolAgent) beginMCPSetup(
	ctx context.Context,
) (context.Context, func(), error) {
	a.mu.Lock()
	if a.shuttingDown {
		a.mu.Unlock()
		return nil, nil, protocolShuttingDownError()
	}
	a.mcpSetupWG.Add(1)
	parent := a.mcpSetupCtx
	a.mu.Unlock()

	setupCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(parent, cancel)
	var once sync.Once
	finish := func() {
		once.Do(func() {
			stop()
			cancel()
			a.mcpSetupWG.Done()
		})
	}
	return setupCtx, finish, nil
}

func protocolShuttingDownError() error {
	return acpsdk.NewInternalError(map[string]any{
		"reason": "ACP server is shutting down",
	})
}

func (s *Server) reserveSessionID() (string, error) {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	sessionID := s.sessionIDGenerator()
	if sessionID == "" {
		return "", errors.New("acp: generated empty session ID")
	}
	if _, exists := s.activeSessionIDs[sessionID]; exists {
		return "", fmt.Errorf("acp: generated duplicate session ID %q", sessionID)
	}
	s.activeSessionIDs[sessionID] = struct{}{}
	return sessionID, nil
}

func (s *Server) releaseSessionID(sessionID string) {
	s.sessionMu.Lock()
	delete(s.activeSessionIDs, sessionID)
	s.sessionMu.Unlock()
}

func (a *protocolAgent) Prompt(
	ctx context.Context,
	request acpsdk.PromptRequest,
) (response acpsdk.PromptResponse, err error) {
	session, err := a.getSession(string(request.SessionId))
	if err != nil {
		log.DebugContext(
			ctx,
			"Rejected ACP prompt for unknown session",
			"session_id",
			request.SessionId,
		)
		return acpsdk.PromptResponse{}, err
	}
	message, err := promptToMessage(request.Prompt)
	if err != nil {
		log.DebugContext(
			ctx,
			"Rejected ACP prompt with invalid content",
			"session_id",
			session.id,
			"content_block_count",
			len(request.Prompt),
			"error",
			err,
		)
		return acpsdk.PromptResponse{}, acpsdk.NewInvalidParams(
			map[string]any{"prompt": err.Error()},
		)
	}
	requestID := uuid.NewString()
	runCtx, cancel := context.WithCancel(ctx)
	toolCallIDs := newToolCallIDMapper(session.allocateToolCallID)
	prompt := &promptExecution{
		requestID:   requestID,
		cancel:      cancel,
		done:        make(chan struct{}),
		toolCallIDs: toolCallIDs,
	}
	if err := a.beginPrompt(runCtx, session, prompt); err != nil {
		cancel()
		if errors.Is(err, errPromptCanceledBeforeStart) {
			log.DebugContext(
				ctx,
				"Skipped canceled ACP prompt",
				"session_id",
				session.id,
				"request_id",
				requestID,
			)
			return canceledPromptResponse(), nil
		}
		log.DebugContext(
			ctx,
			"Rejected ACP prompt",
			"session_id",
			session.id,
			"request_id",
			requestID,
			"error",
			err,
		)
		return acpsdk.PromptResponse{}, err
	}
	log.DebugContext(
		ctx,
		"ACP prompt started",
		"session_id",
		session.id,
		"request_id",
		requestID,
		"cwd",
		session.cwd,
		"content_block_count",
		len(request.Prompt),
	)
	defer func() {
		cancel()
		if err != nil {
			log.ErrorContext(
				ctx,
				"ACP prompt failed",
				"session_id",
				session.id,
				"request_id",
				requestID,
				"error",
				err,
			)
		} else {
			log.DebugContext(
				ctx,
				"ACP prompt completed",
				"session_id",
				session.id,
				"request_id",
				requestID,
				"stop_reason",
				response.StopReason,
			)
		}
		a.finishPrompt(ctx, session, prompt)
	}()

	runOptions := append([]agent.RunOption(nil), a.server.runOptions...)
	if a.server.runOptionsFunc != nil {
		runOptions = append(runOptions, a.server.runOptionsFunc(Session{
			ID:  session.id,
			CWD: session.cwd,
		})...)
	}
	runOptions = append(runOptions, agent.WithAdditionalTools(session.tools))
	runOptions = append(runOptions, agent.WithRequestID(requestID))
	// ACP owns prompt cancellation. Keep the run attached to the prompt context
	// so cancellation remains effective before the runner registers the request.
	runOptions = append(runOptions, agent.WithDetachedCancel(false))
	events, err := a.server.runner.Run(
		runCtx,
		a.server.userID,
		session.id,
		message,
		runOptions...,
	)
	if err != nil {
		if runCtx.Err() != nil {
			a.stopPrompt(prompt)
			return canceledPromptResponse(), nil
		}
		return acpsdk.PromptResponse{}, err
	}

	turn := newTurnState(a.server.reasoningEnabled, toolCallIDs)
	for {
		select {
		case <-runCtx.Done():
			a.stopPrompt(prompt)
			a.drainPromptEvents(prompt, events)
			return canceledPromptResponse(), nil
		case event, ok := <-events:
			if !ok {
				if runCtx.Err() != nil {
					return canceledPromptResponse(), nil
				}
				return turn.response(), nil
			}
			updates, err := turn.translate(runCtx, event)
			if err != nil {
				return a.handlePromptTerminalError(
					runCtx,
					prompt,
					events,
					err,
				)
			}
			for _, update := range updates {
				if err := a.connection.SessionUpdate(runCtx, acpsdk.SessionNotification{
					SessionId: request.SessionId,
					Update:    update,
				}); err != nil {
					if runCtx.Err() != nil {
						a.stopPrompt(prompt)
						a.drainPromptEvents(prompt, events)
						return canceledPromptResponse(), nil
					}
					a.stopPrompt(prompt)
					a.drainPromptEvents(prompt, events)
					return acpsdk.PromptResponse{}, err
				}
			}
		}
	}
}

func (a *protocolAgent) drainPromptEvents(
	prompt *promptExecution,
	events <-chan *event.Event,
) {
	if err := drainEvents(events, a.promptDrainTimeout); err != nil {
		prompt.stopErr = err
		log.WarnContext(
			context.Background(),
			"Timed out draining ACP prompt events",
			"request_id",
			prompt.requestID,
			"timeout",
			a.promptDrainTimeout,
		)
	}
}

func drainEvents(events <-chan *event.Event, timeout time.Duration) error {
	if events == nil {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return nil
			}
		case <-timer.C:
			return errPromptDrainTimedOut
		}
	}
}

func (a *protocolAgent) handlePromptTerminalError(
	runCtx context.Context,
	prompt *promptExecution,
	events <-chan *event.Event,
	promptErr error,
) (acpsdk.PromptResponse, error) {
	canceled := runCtx.Err() != nil
	a.stopPrompt(prompt)
	a.drainPromptEvents(prompt, events)
	if canceled {
		return canceledPromptResponse(), nil
	}
	return acpsdk.PromptResponse{}, promptErr
}

func canceledPromptResponse() acpsdk.PromptResponse {
	return acpsdk.PromptResponse{
		StopReason: acpsdk.StopReasonCancelled,
	}
}

func (a *protocolAgent) Cancel(
	ctx context.Context,
	request acpsdk.CancelNotification,
) error {
	session, err := a.getSession(string(request.SessionId))
	if err != nil {
		log.DebugContext(
			ctx,
			"Ignored ACP cancel for unknown session",
			"session_id",
			request.SessionId,
		)
		return nil
	}
	a.cancelPrompt(ctx, session)
	return nil
}

func (a *protocolAgent) CloseSession(
	ctx context.Context,
	request acpsdk.CloseSessionRequest,
) (acpsdk.CloseSessionResponse, error) {
	sessionID := string(request.SessionId)
	log.DebugContext(ctx, "Received ACP session close request", "session_id", sessionID)
	session, closeState, owner := a.takeSessionForClose(sessionID)
	if closeState == nil {
		log.DebugContext(ctx, "ACP session already closed", "session_id", sessionID)
		return acpsdk.CloseSessionResponse{}, nil
	}
	if owner {
		closeErr := a.closeSession(session)
		a.completeSessionClose(sessionID, closeState, closeErr)
		if closeErr != nil {
			return acpsdk.CloseSessionResponse{}, sessionCloseFailedError(sessionID, closeErr)
		}
	} else if closeErr := waitForSessionClose(
		ctx,
		closeState,
		defaultShutdownTimeout,
	); closeErr != nil {
		return acpsdk.CloseSessionResponse{}, sessionCloseFailedError(sessionID, closeErr)
	}
	log.DebugContext(ctx, "ACP session closed", "session_id", sessionID)
	return acpsdk.CloseSessionResponse{}, nil
}

// takeSessionForClose removes a session and returns its shared close state.
// The owner starts resource cleanup; later callers wait for the same result.
func (a *protocolAgent) takeSessionForClose(
	sessionID string,
) (*sessionState, *sessionCloseState, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[sessionID]
	if !ok {
		return nil, a.closingSessions[sessionID], false
	}
	delete(a.sessions, sessionID)
	closeState := &sessionCloseState{done: make(chan struct{})}
	a.closingSessions[sessionID] = closeState
	return session, closeState, true
}

func (a *protocolAgent) completeSessionClose(
	sessionID string,
	closeState *sessionCloseState,
	err error,
) {
	a.mu.Lock()
	closeState.err = err
	if err == nil {
		delete(a.closingSessions, sessionID)
	}
	close(closeState.done)
	a.mu.Unlock()
	if err == nil {
		a.server.releaseSessionID(sessionID)
	}
}

func waitForSessionClose(
	ctx context.Context,
	closeState *sessionCloseState,
	timeout time.Duration,
) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-closeState.done:
		return closeState.err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errSessionCloseTimedOut
	}
}

func (a *protocolAgent) getSession(sessionID string) (*sessionState, error) {
	a.mu.Lock()
	session := a.sessions[sessionID]
	a.mu.Unlock()
	if session == nil {
		return nil, acpsdk.NewInvalidParams(
			map[string]any{"sessionId": "unknown session"},
		)
	}
	return session, nil
}

func (a *protocolAgent) beginPrompt(
	runCtx context.Context,
	session *sessionState,
	prompt *promptExecution,
) error {
	session.promptMu.Lock()
	defer session.promptMu.Unlock()

	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return acpsdk.NewInvalidParams(
			map[string]any{"sessionId": "session is closed"},
		)
	}
	if session.unusableCause != "" {
		cause := session.unusableCause
		session.mu.Unlock()
		return sessionUnusableError(session.id, cause)
	}
	if runCtx.Err() != nil {
		session.mu.Unlock()
		return errPromptCanceledBeforeStart
	}
	previous := session.activePrompt
	if previous == nil {
		session.activePrompt = prompt
		session.mu.Unlock()
		return nil
	}
	session.mu.Unlock()

	if err := a.waitForPreviousPrompt(runCtx, session, previous, prompt); err != nil {
		return err
	}

	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed {
		return acpsdk.NewInvalidParams(
			map[string]any{"sessionId": "session is closed"},
		)
	}
	if runCtx.Err() != nil {
		return errPromptCanceledBeforeStart
	}
	if session.activePrompt != nil {
		session.markUnusableLocked()
		return previousPromptStillStoppingError(session.id)
	}
	session.activePrompt = prompt
	return nil
}

func (a *protocolAgent) waitForPreviousPrompt(
	ctx context.Context,
	session *sessionState,
	previous *promptExecution,
	next *promptExecution,
) error {
	// Start the deadline before cancellation. ManagedRunner.Cancel runs in the
	// background and must not delay this timer.
	timer := time.NewTimer(a.promptStopTimeout)
	defer timer.Stop()
	a.stopPrompt(previous)
	log.DebugContext(
		context.Background(),
		"Replacing active ACP prompt",
		"session_id",
		session.id,
		"previous_request_id",
		previous.requestID,
		"request_id",
		next.requestID,
	)
	select {
	case <-previous.done:
		if previous.stopErr != nil {
			session.markUnusable()
			return previousPromptStillStoppingError(session.id)
		}
		return nil
	case <-ctx.Done():
		return errPromptCanceledBeforeStart
	case <-timer.C:
		session.markUnusable()
		return previousPromptStillStoppingError(session.id)
	}
}

func previousPromptStillStoppingError(sessionID string) error {
	return acpsdk.NewInternalError(map[string]any{
		"reason":       errorReasonPreviousPromptStillStopping,
		"sessionId":    sessionID,
		"sessionState": "unusable",
		"action":       errorActionCloseSession,
	})
}

func sessionUnusableError(sessionID, cause string) error {
	return acpsdk.NewInternalError(map[string]any{
		"reason":       errorReasonSessionUnusable,
		"sessionId":    sessionID,
		"cause":        cause,
		"sessionState": "unusable",
		"action":       errorActionCloseSession,
	})
}

func (a *protocolAgent) finishPrompt(
	ctx context.Context,
	session *sessionState,
	prompt *promptExecution,
) {
	session.mu.Lock()
	if errors.Is(prompt.stopErr, errPromptDrainTimedOut) {
		session.markUnusableLocked()
	}
	if session.activePrompt == prompt {
		session.activePrompt = nil
	}
	close(prompt.done)
	session.mu.Unlock()
	log.DebugContext(
		ctx,
		"ACP prompt lifecycle finished",
		"session_id",
		session.id,
		"request_id",
		prompt.requestID,
	)
}

func (s *sessionState) allocateToolCallID() acpsdk.ToolCallId {
	return acpsdk.ToolCallId(fmt.Sprintf(
		"tool-%d",
		s.nextToolCallID.Add(1),
	))
}

func (s *sessionState) currentToolCallIDMapper() *toolCallIDMapper {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activePrompt != nil {
		return s.activePrompt.toolCallIDs
	}
	return s.toolCallIDs
}

func (s *sessionState) cancelActivePrompt() {
	s.mu.Lock()
	prompt := s.activePrompt
	s.mu.Unlock()
	if prompt != nil && prompt.cancel != nil {
		prompt.cancel()
	}
}

func (a *protocolAgent) cancelPrompt(
	ctx context.Context,
	session *sessionState,
) {
	session.mu.Lock()
	prompt := session.activePrompt
	session.mu.Unlock()
	if prompt == nil {
		return
	}
	log.DebugContext(
		ctx,
		"Canceling ACP prompt",
		"session_id",
		session.id,
		"request_id",
		prompt.requestID,
	)
	a.stopPrompt(prompt)
}

func (a *protocolAgent) stopPrompt(
	prompt *promptExecution,
) {
	if prompt == nil {
		return
	}
	if prompt.cancel != nil {
		prompt.cancel()
	}
	a.cancelManagedRun(prompt)
}

// cancelManagedRun requests ManagedRunner.Cancel without waiting for it.
// Cancel has no deadline. A custom runner can block until its run ends, which
// would otherwise prevent prompt replacement and session shutdown from
// starting their timers. At most one call is in flight per prompt. A false
// result permits a later retry when the runner registers the request ID.
func (a *protocolAgent) cancelManagedRun(prompt *promptExecution) {
	managed := a.server.managedRunner
	if managed == nil {
		return
	}
	if !prompt.startManagedCancel() {
		return
	}
	requestID := prompt.requestID
	go func() {
		prompt.finishManagedCancel(managed.Cancel(requestID))
	}()
}

func sessionCloseFailedError(sessionID string, err error) error {
	log.WarnContext(
		context.Background(),
		"ACP session close failed",
		"session_id",
		sessionID,
		"error",
		err,
	)
	return acpsdk.NewInternalError(map[string]any{
		"reason":    "session_close_failed",
		"sessionId": sessionID,
	})
}

func (a *protocolAgent) closeSession(session *sessionState) error {
	return a.closeSessionWithTimeout(session, defaultShutdownTimeout)
}

func (a *protocolAgent) closeSessionWithTimeout(
	session *sessionState,
	timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)
	promptDone := a.stopSession(session)
	return waitForPromptAndCloseResources(session, promptDone, deadline, timeout)
}

func (a *protocolAgent) stopSession(session *sessionState) <-chan struct{} {
	session.mu.Lock()
	session.closed = true
	prompt := session.activePrompt
	session.mu.Unlock()
	if prompt == nil {
		return nil
	}
	a.stopPrompt(prompt)
	return prompt.done
}

func waitForPromptAndCloseResources(
	session *sessionState,
	promptDone <-chan struct{},
	deadline time.Time,
	timeout time.Duration,
) error {
	var promptErr error
	if promptDone != nil {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			promptErr = errors.New("timed out waiting for ACP prompt shutdown")
		} else {
			timer := time.NewTimer(remaining)
			select {
			case <-promptDone:
				timer.Stop()
			case <-timer.C:
				promptErr = errors.New("timed out waiting for ACP prompt shutdown")
			}
		}
	}
	if promptErr != nil {
		log.WarnContext(
			context.Background(),
			"Timed out waiting for ACP prompt shutdown; forcing MCP close",
			"session_id",
			session.id,
			"timeout",
			timeout,
		)
	}
	remaining := time.Until(deadline)
	if remaining < 0 {
		remaining = 0
	}
	mcpErr := closeMCPServers(context.Background(), session.toolSets, remaining)
	err := errors.Join(promptErr, mcpErr)
	if err != nil {
		log.WarnContext(
			context.Background(),
			"ACP session resources were not fully released",
			"session_id",
			session.id,
			"mcp_server_count",
			len(session.toolSets),
			"error",
			err,
		)
		return err
	}
	log.DebugContext(
		context.Background(),
		"ACP session resources closed",
		"session_id",
		session.id,
		"mcp_server_count",
		len(session.toolSets),
	)
	return nil
}

func (a *protocolAgent) shutdown() {
	a.shutdownWithTimeout(defaultShutdownTimeout)
}

func (a *protocolAgent) shutdownWithTimeout(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	a.mu.Lock()
	a.shuttingDown = true
	sessions := make([]*sessionState, 0, len(a.sessions))
	for _, session := range a.sessions {
		sessions = append(sessions, session)
	}
	closing := make([]*sessionCloseState, 0, len(a.closingSessions))
	for _, closeState := range a.closingSessions {
		closing = append(closing, closeState)
	}
	a.sessions = make(map[string]*sessionState)
	a.mu.Unlock()
	// Cancel MCP setup before waiting. In-flight initialization observes this
	// context; cleanup that cannot finish before the shutdown deadline
	// continues in the background.
	a.mcpSetupCancel()
	log.DebugContext(
		context.Background(),
		"Shutting down ACP connection",
		"session_count",
		len(sessions),
		"closing_session_count",
		len(closing),
		"timeout",
		timeout,
	)
	promptDone := make([]<-chan struct{}, len(sessions))
	for index, session := range sessions {
		promptDone[index] = a.stopSession(session)
	}
	setupDone := make(chan struct{})
	go func() {
		a.mcpSetupWG.Wait()
		close(setupDone)
	}()
	var waitGroup sync.WaitGroup
	waitGroup.Add(1)
	go func() {
		defer waitGroup.Done()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			log.WarnContext(
				context.Background(),
				"Timed out waiting for ACP MCP setup during shutdown",
				"timeout",
				timeout,
			)
			return
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-setupDone:
		case <-timer.C:
			log.WarnContext(
				context.Background(),
				"Timed out waiting for ACP MCP setup during shutdown",
				"timeout",
				timeout,
			)
		}
	}()
	for _, closeState := range closing {
		waitGroup.Add(1)
		go func(closeState *sessionCloseState) {
			defer waitGroup.Done()
			if err := waitForSessionClose(
				context.Background(),
				closeState,
				time.Until(deadline),
			); err != nil {
				log.WarnContext(
					context.Background(),
					"Timed out waiting for ACP session close during shutdown",
					"timeout",
					timeout,
					"error",
					err,
				)
			}
		}(closeState)
	}
	for index, session := range sessions {
		waitGroup.Add(1)
		go func(session *sessionState, promptDone <-chan struct{}) {
			defer waitGroup.Done()
			defer a.server.releaseSessionID(session.id)
			if err := waitForPromptAndCloseResources(
				session,
				promptDone,
				deadline,
				timeout,
			); err != nil {
				log.WarnContext(
					context.Background(),
					"ACP session resources were not fully released during shutdown",
					"session_id",
					session.id,
					"error",
					err,
				)
			}
		}(session, promptDone[index])
	}
	waitGroup.Wait()
	a.releaseClosingSessionIDs()
	log.DebugContext(context.Background(), "ACP connection shutdown completed")
}

func (a *protocolAgent) releaseClosingSessionIDs() {
	a.mu.Lock()
	sessionIDs := make([]string, 0, len(a.closingSessions))
	for sessionID := range a.closingSessions {
		sessionIDs = append(sessionIDs, sessionID)
	}
	a.closingSessions = make(map[string]*sessionCloseState)
	a.mu.Unlock()
	for _, sessionID := range sessionIDs {
		a.server.releaseSessionID(sessionID)
	}
}

func (*protocolAgent) Authenticate(
	context.Context,
	acpsdk.AuthenticateRequest,
) (acpsdk.AuthenticateResponse, error) {
	return acpsdk.AuthenticateResponse{}, acpsdk.NewMethodNotFound(
		acpsdk.AgentMethodAuthenticate,
	)
}

func (*protocolAgent) Logout(
	context.Context,
	acpsdk.LogoutRequest,
) (acpsdk.LogoutResponse, error) {
	return acpsdk.LogoutResponse{}, acpsdk.NewMethodNotFound(
		acpsdk.AgentMethodLogout,
	)
}

func (*protocolAgent) ListSessions(
	context.Context,
	acpsdk.ListSessionsRequest,
) (acpsdk.ListSessionsResponse, error) {
	return acpsdk.ListSessionsResponse{}, acpsdk.NewMethodNotFound(
		acpsdk.AgentMethodSessionList,
	)
}

func (*protocolAgent) DeleteSession(
	context.Context,
	acpsdk.DeleteSessionRequest,
) (acpsdk.DeleteSessionResponse, error) {
	return acpsdk.DeleteSessionResponse{}, acpsdk.NewMethodNotFound(
		acpsdk.AgentMethodSessionDelete,
	)
}

func (*protocolAgent) ResumeSession(
	context.Context,
	acpsdk.ResumeSessionRequest,
) (acpsdk.ResumeSessionResponse, error) {
	return acpsdk.ResumeSessionResponse{}, acpsdk.NewMethodNotFound(
		acpsdk.AgentMethodSessionResume,
	)
}

func (*protocolAgent) SetSessionConfigOption(
	context.Context,
	acpsdk.SetSessionConfigOptionRequest,
) (acpsdk.SetSessionConfigOptionResponse, error) {
	return acpsdk.SetSessionConfigOptionResponse{}, acpsdk.NewMethodNotFound(
		acpsdk.AgentMethodSessionSetConfigOption,
	)
}

func (*protocolAgent) SetSessionMode(
	context.Context,
	acpsdk.SetSessionModeRequest,
) (acpsdk.SetSessionModeResponse, error) {
	return acpsdk.SetSessionModeResponse{}, acpsdk.NewMethodNotFound(
		acpsdk.AgentMethodSessionSetMode,
	)
}

var _ acpsdk.Agent = (*protocolAgent)(nil)
