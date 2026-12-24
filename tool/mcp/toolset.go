//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package mcp provides MCP tool set implementation.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

const processAlreadyFinishedText = "process already finished"

func isBenignMCPClientCloseError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrProcessDone) ||
		strings.Contains(err.Error(), processAlreadyFinishedText)
}

// ToolSet implements the ToolSet interface for MCP tools.
type ToolSet struct {
	config         toolSetConfig
	sessionManager *mcpSessionManager
	tools          []tool.Tool
	mu             sync.RWMutex
	name           string
}

// NewMCPToolSet creates a new MCP tool set with the given configuration.
// The default ToolSet name is "mcp". When attached to an LLMAgent, tools are
// exposed to the model as {name}_{remoteToolName}; pass WithName with a unique
// value per MCP server to avoid prefix collisions across multiple ToolSets.
func NewMCPToolSet(config ConnectionConfig, opts ...ToolSetOption) *ToolSet {
	// Apply default configuration.
	cfg := toolSetConfig{
		connectionConfig: config,
		mcpOptions:       []mcp.ClientOption{}, // Initialize mcpOptions
		name:             "mcp",
	}

	// Apply user options.
	for _, opt := range opts {
		opt(&cfg)
	}

	// Env is read when the stdio client is created lazily and on reconnect.
	// Keep it isolated from concurrent mutations by the caller.
	cfg.connectionConfig.Env = maps.Clone(cfg.connectionConfig.Env)

	// Set default client info if not provided
	if cfg.connectionConfig.ClientInfo.Name == "" {
		cfg.connectionConfig.ClientInfo = defaultClientInfo
	}

	// Create session manager
	sessionManager := newMCPSessionManager(cfg.connectionConfig, cfg.mcpOptions, cfg.sessionReconnectConfig)
	sessionManager.sessionTerminationTimeout = cfg.sessionTerminationTimeout

	toolSet := &ToolSet{
		config:         cfg,
		sessionManager: sessionManager,
		tools:          nil,
		name:           cfg.name,
	}

	return toolSet
}

// Init establishes the MCP session and preloads tools by calling
// Initialize and ListTools once. It returns any initialization error so
// callers can fail fast during startup.
func (ts *ToolSet) Init(ctx context.Context) error {
	if err := ts.listTools(ctx); err != nil {
		return fmt.Errorf("failed to initialize MCP tool set %q: %w", ts.name, err)
	}
	return nil
}

// Tools implements the ToolSet interface.
func (ts *ToolSet) Tools(ctx context.Context) []tool.Tool {
	if err := ts.listTools(ctx); err != nil {
		log.ErrorContext(ctx, "Failed to refresh tools", err)
		// Return cached tools if refresh fails.
	}

	ts.mu.RLock()
	defer ts.mu.RUnlock()

	// Since we control the creation of mcpTool instances and they all implement CallableTool,
	// we can safely do the type conversion. Using a more explicit approach for better readability.
	result := make([]tool.Tool, 0, len(ts.tools))
	for _, t := range ts.tools {
		// All tools created by newMCPTool implement CallableTool, so this should always succeed
		result = append(result, t)
	}
	return result
}

// Close releases the local MCP client. WithSessionTermination optionally attempts
// remote session termination first; remote errors do not change Close's result.
func (ts *ToolSet) Close() error {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	// Close session manager
	if ts.sessionManager != nil {
		if err := ts.sessionManager.close(); err != nil {
			log.Error("Failed to close session manager", err)
			return fmt.Errorf("failed to close MCP session: %w", err)
		}
	}

	log.Debug("MCP tool set closed successfully")
	return nil
}

// Name implements the ToolSet interface.
func (ts *ToolSet) Name() string {
	return ts.name
}

// Description implements tool.ToolSetDescriber with
// ConnectionConfig.Description.
func (ts *ToolSet) Description() string {
	return ts.config.connectionConfig.Description
}

// listTools connects to the MCP server and refreshes the tool list.
func (ts *ToolSet) listTools(ctx context.Context) error {
	log.DebugContext(ctx, "Refreshing MCP tools")

	// Ensure connection.
	if !ts.sessionManager.isConnected() {
		if err := ts.sessionManager.connect(ctx); err != nil {
			return fmt.Errorf("failed to connect to MCP server: %w", err)
		}
	}

	// List tools from MCP server.
	mcpTools, err := ts.sessionManager.listTools(ctx)
	if err != nil {
		return fmt.Errorf("failed to list tools from MCP server: %w", err)
	}

	log.DebugContext(ctx, "Retrieved tools from MCP server", "count", len(mcpTools))

	// Convert MCP tools to standard tool format.
	tools := make([]tool.Tool, 0, len(mcpTools))
	for _, mcpTool := range mcpTools {
		tool := newMCPTool(mcpTool, ts.sessionManager)
		tools = append(tools, tool)
	}

	// Apply tool filter if configured.
	if ts.config.toolFilterFunc != nil {
		tools = tool.FilterTools(ctx, tools, ts.config.toolFilterFunc)
	}

	// Update tools atomically.
	ts.mu.Lock()
	ts.tools = tools
	ts.mu.Unlock()

	log.DebugContext(ctx, "Successfully refreshed MCP tools", "count", len(tools))
	return nil
}

// mcpSessionManager manages the MCP client connection and session.
type mcpSessionManager struct {
	config                    ConnectionConfig
	mcpOptions                []mcp.ClientOption      // MCP client options
	sessionReconnectConfig    *SessionReconnectConfig // Session reconnection configuration
	sessionTerminationTimeout time.Duration
	client                    mcp.Connector
	clientGeneration          uint64 // Advanced when a new client is installed, under mu.
	mu                        sync.RWMutex
	connected                 bool
	initialized               bool
	sessionNeedsValidation    bool
	sessionValidationEpoch    uint64             // Invalidates earlier validation results under mu.
	reconnectGroup            singleflight.Group // Ensures only one reconnection happens at a time
	validationGroup           singleflight.Group // Ensures only one later-call validation happens at a time
	// Tests may set this before concurrent use to observe shared-flight registration.
	// A nil override preserves singleflight's synchronous execution and ownership.
	reconnectDo  func(string, func() (any, error)) (any, error, bool)
	validationDo func(string, func() (any, error)) (any, error, bool)
}

// newMCPSessionManager creates a new MCP session manager.
func newMCPSessionManager(config ConnectionConfig, mcpOptions []mcp.ClientOption, sessionReconnectConfig *SessionReconnectConfig) *mcpSessionManager {
	manager := &mcpSessionManager{
		config:                 config,
		mcpOptions:             mcpOptions,
		sessionReconnectConfig: sessionReconnectConfig,
	}

	return manager
}

// connect establishes connection to the MCP server.
func (m *mcpSessionManager) connect(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.connected {
		return nil
	}

	log.DebugContext(ctx, "Connecting to MCP server", "transport", m.config.Transport)

	client, err := m.createClient()
	if err != nil {
		return fmt.Errorf("failed to create MCP client: %w", err)
	}

	m.client = client
	m.clientGeneration++
	m.resetSessionValidationLocked()
	m.connected = true

	// Initialize the session.
	if err := m.initialize(ctx); err != nil {
		m.connected = false
		if closeErr := client.Close(); closeErr != nil &&
			!isBenignMCPClientCloseError(closeErr) {
			log.ErrorContext(ctx, "Failed to close client after initialization failure",
				"client_close_error", closeErr, "error", err)
		}
		m.client = nil
		return fmt.Errorf("failed to initialize MCP session: %w", err)
	}

	log.DebugContext(ctx, "Successfully connected to MCP server")
	return nil
}

// createClient creates the appropriate MCP client based on transport configuration.
func (m *mcpSessionManager) createClient() (mcp.Connector, error) {
	clientInfo := m.config.ClientInfo
	if clientInfo.Name == "" {
		clientInfo = defaultClientInfo
	}

	// Validate and convert transport string to internal type
	transportType, err := validateTransport(m.config.Transport)
	if err != nil {
		return nil, err
	}

	switch transportType {
	case transportStdio:
		config := mcp.StdioTransportConfig{
			ServerParams: mcp.StdioServerParameters{
				Command: m.config.Command,
				Args:    m.config.Args,
				Env:     m.config.Env,
			},
			Timeout: m.config.Timeout,
		}
		return mcp.NewStdioClient(config, clientInfo)

	case transportSSE:
		options := m.buildHTTPOptions()
		return mcp.NewSSEClient(m.config.ServerURL, clientInfo, options...)

	case transportStreamable:
		options := m.buildHTTPOptions()
		return mcp.NewClient(m.config.ServerURL, clientInfo, options...)

	default:
		return nil, fmt.Errorf("unsupported transport: %s", m.config.Transport)
	}
}

// buildHTTPOptions builds MCP client options for HTTP-based transports (SSE, Streamable).
//
// Static headers from ConnectionConfig.Headers are applied first via
// WithHTTPHeaders, followed by any user-provided options from WithMCPOptions
// in registration order. For per-request dynamic headers (e.g. user-specific
// auth tokens), pass mcp.WithHTTPBeforeRequest to WithMCPOptions and read the
// required values from context inside the hook. See the package-level
// documentation for an example.
func (m *mcpSessionManager) buildHTTPOptions() []mcp.ClientOption {
	var options []mcp.ClientOption

	if len(m.config.Headers) > 0 {
		headers := http.Header{}
		for k, v := range m.config.Headers {
			headers.Set(k, v)
		}
		options = append(options, mcp.WithHTTPHeaders(headers))
	}

	if len(m.mcpOptions) > 0 {
		options = append(options, m.mcpOptions...)
	}

	return options
}

// createTimeoutContext creates a context with timeout if configured and no existing deadline.
// Returns the context and a cancel function. The caller should defer the cancel function.
func (m *mcpSessionManager) createTimeoutContext(ctx context.Context, operation string) (context.Context, context.CancelFunc) {
	if m.config.Timeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			timeoutCtx, cancel := context.WithTimeout(ctx, m.config.Timeout)
			log.DebugContext(ctx, "Applied MCP timeout", "timeout", m.config.Timeout, "operation", operation)
			return timeoutCtx, cancel
		}
	}
	return ctx, func() {} // Return no-op cancel function for consistency.
}

// initialize initializes the MCP session.
func (m *mcpSessionManager) initialize(ctx context.Context) error {
	if m.initialized {
		return nil
	}

	log.DebugContext(ctx, "Initializing MCP session")

	initCtx, cancel := m.createTimeoutContext(ctx, "initialize")
	defer cancel()
	initReq := &mcp.InitializeRequest{}
	initResp, err := m.client.Initialize(initCtx, initReq)
	if err != nil {
		if m.sessionReconnectConfig != nil && m.sessionReconnectConfig.EnableAutoReconnect {
			if ctxErr := initCtx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
				err = errors.Join(err, ctxErr)
			}
		}
		return fmt.Errorf("failed to initialize MCP session: %w", err)
	}

	log.DebugContext(ctx, "MCP session initialized",
		"server_name", initResp.ServerInfo.Name,
		"server_version", initResp.ServerInfo.Version,
		"protocol_version", initResp.ProtocolVersion)

	m.initialized = true
	return nil
}

// listTools retrieves the list of available tools from the MCP server.
func (m *mcpSessionManager) listTools(ctx context.Context) ([]mcp.Tool, error) {
	var result []mcp.Tool

	// Execute with session reconnection support
	operationErr := m.executeWithSessionReconnect(ctx, func() (uint64, error) {
		m.mu.RLock()
		defer m.mu.RUnlock()
		generation := m.clientGeneration

		if m.client == nil || (m.reconnectEnabled() && m.client.GetState() == mcp.StateDisconnected) {
			return generation, &sessionRecoveryError{errors.New("transport is closed")}
		}

		log.DebugContext(ctx, "Listing tools from MCP server")

		listCtx, cancel := m.createTimeoutContext(ctx, "listTools")
		defer cancel()
		listReq := &mcp.ListToolsRequest{}
		listCtx, evidence := m.traceSessionRequest(listCtx)
		listResp, listErr := m.client.ListTools(listCtx, listReq)
		if listErr != nil {
			return generation, fmt.Errorf("failed to list tools: %w", m.sessionRequestError(listCtx, evidence, listErr, "list tools request failed: ", false))
		}

		log.DebugContext(ctx, "Listed tools from MCP server", "count", len(listResp.Tools))
		result = listResp.Tools
		return generation, nil
	})

	return result, operationErr
}

// callTool executes a tool call on the MCP server.
// Returns the full CallToolResult including Meta field for metadata access.
func (m *mcpSessionManager) callTool(ctx context.Context, name string, arguments map[string]any) (*mcp.CallToolResult, error) {
	var result *mcp.CallToolResult

	// Execute with session reconnection support
	operationErr := m.executeWithSessionReconnect(ctx, func() (uint64, error) {
		m.mu.RLock()
		defer m.mu.RUnlock()
		generation := m.clientGeneration

		if m.client == nil || (m.reconnectEnabled() && m.client.GetState() == mcp.StateDisconnected) {
			return generation, &sessionRecoveryError{errors.New("transport is closed")}
		}

		log.DebugContext(ctx, "Calling tool", "name", name, "arguments", arguments)

		toolCtx, cancel := m.createTimeoutContext(ctx, "callTool")
		defer cancel()
		callReq := &mcp.CallToolRequest{}
		callReq.Params.Name = name
		callReq.Params.Arguments = arguments

		toolCtx, evidence := m.traceSessionRequest(toolCtx)
		callResp, callErr := m.client.CallTool(toolCtx, callReq)
		if callErr != nil {
			businessErr := isToolCallBusinessError(callErr)
			callErr = m.sessionRequestError(toolCtx, evidence, callErr, "tool call request failed: ", false)
			enhancedErr := fmt.Errorf("failed to call tool %s: %w", name, callErr)
			if m.reconnectEnabled() && !m.shouldAttemptSessionReconnect(callErr) &&
				(!m.isStreamable() || !businessErr) {
				enhancedErr = fmt.Errorf("failed to call tool %s (execution outcome may be uncertain; request was not automatically replayed by session recovery): %w", name, callErr)
			}

			log.ErrorfContext(ctx, "Tool call failed (name=%s, error=%v)", name, callErr)
			return generation, enhancedErr
		}

		log.DebugContext(ctx, "Tool call completed", "name", name, "content_count", len(callResp.Content))
		// Handle structured content if present
		if len(callResp.Content) == 0 && callResp.StructuredContent != nil {
			structuredBytes, err := json.Marshal(callResp.StructuredContent)
			if err != nil {
				return generation, fmt.Errorf("marshal structured content: %w", err)
			}
			// Create a copy with the marshaled content
			result = &mcp.CallToolResult{
				Result:            callResp.Result,
				Content:           append([]mcp.Content(nil), mcp.NewTextContent(string(structuredBytes))),
				StructuredContent: callResp.StructuredContent,
				IsError:           callResp.IsError,
			}
		} else {
			result = callResp
		}
		return generation, nil
	})

	// Ensure result is nil on error
	if operationErr != nil {
		return nil, operationErr
	}
	return result, nil
}

// closeClient retires the current client while the caller holds m.mu exclusively.
// Failed initialization uses SDK cleanup and local Close directly instead.
func (m *mcpSessionManager) closeClient(ctx context.Context) error {
	if m.sessionTerminationTimeout > 0 &&
		(m.config.Transport == string(transportStreamable) || m.config.Transport == "streamable_http") {
		if client, ok := m.client.(mcp.SessionClient); ok && client.GetSessionID() != "" {
			cleanupCtx, cancel := context.WithTimeout(ctx, m.sessionTerminationTimeout)
			defer cancel()
			if err := client.TerminateSession(cleanupCtx); err != nil {
				log.WarnContext(cleanupCtx, "Failed to terminate MCP session during client cleanup", "error", err)
			}
		}
	}
	return m.client.Close()
}

// close closes the MCP session and client connection.
func (m *mcpSessionManager) close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetSessionValidationLocked()

	if !m.connected || m.client == nil {
		return nil
	}

	log.Debug("Closing MCP session")

	err := m.closeClient(context.Background())
	m.connected = false
	m.initialized = false
	m.client = nil

	if err != nil {
		if isBenignMCPClientCloseError(err) {
			log.Debug("MCP client already finished during close", "error", err)
			return nil
		}
		log.Error("Failed to close MCP client", "error", err)
		return fmt.Errorf("failed to close MCP client: %w", err)
	}

	log.Debug("MCP session closed successfully")
	return nil
}

// isConnected returns whether the session is connected and initialized.
func (m *mcpSessionManager) isConnected() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.connected && m.initialized
}

// executeWithSessionReconnect executes an operation with automatic session reconnection support.
// When a prior ambiguous 404 marked the session for validation, it first performs
// a read-only validation probe so a later independent operation can recover
// without replaying the uncertain call. Each validation or operation gets
// independent reconnection attempts.
// The operation reports its client generation while holding the session read lock.
// If the operation fails with a session-expired error and session reconnection is enabled,
// it permits up to maxAttempts reconnection attempts and, when reusing newer
// clients, up to maxAttempts additional operation retries.
func (m *mcpSessionManager) executeWithSessionReconnect(ctx context.Context, operation func() (uint64, error)) error {
	if m.reconnectEnabled() {
		if err := m.validateSessionIfNeeded(ctx); err != nil {
			return err
		}
	}
	_, err := m.executeOperationWithSessionReconnect(ctx, operation)
	return err
}

func (m *mcpSessionManager) executeOperationWithSessionReconnect(
	ctx context.Context,
	operation func() (uint64, error),
) (uint64, error) {
	// Execute the operation first
	failedGeneration, err := operation()
	if err == nil {
		return failedGeneration, nil
	}
	if m.isSessionValidationRequired(err) {
		m.markSessionNeedsValidation(failedGeneration)
		return 0, err
	}

	if m.reconnectEnabled() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, fmt.Errorf("reconnection aborted: %w", errors.Join(err, ctxErr))
		}
	}

	// Check if session reconnection should be attempted
	if !m.shouldAttemptSessionReconnect(err) {
		return 0, err
	}

	// Get max attempts from config
	maxAttempts := m.sessionReconnectConfig.MaxReconnectAttempts

	// Reuse retries have their own bounded budget so concurrent replacements
	// cannot consume reconnect attempts or cause an unbounded operation loop.
	reuseRetries := 0
	for attempt := 1; attempt <= maxAttempts; {
		// Check if context is already cancelled or timed out.
		if ctx.Err() != nil {
			log.DebugfContext(ctx, "Context cancelled or timed out, stopping reconnection attempts "+
				"(attempt=%d, error=%v)", attempt, ctx.Err())
			return 0, fmt.Errorf("reconnection aborted: %w", errors.Join(err, ctx.Err()))
		}

		log.DebugfContext(ctx,
			"Session expired error detected, attempting session reconnection (attempt=%d/%d)",
			attempt, maxAttempts)

		// Attempt session reconnection.
		reused, reconnectErr := m.recreateSession(ctx, failedGeneration)
		if reconnectErr != nil {
			log.ErrorfContext(ctx, "Session reconnection failed (attempt=%d/%d, reconnect_error=%v, "+
				"original_error=%v)", attempt, maxAttempts, reconnectErr, err)

			// Only this caller's cancellation ends its recovery early. A shared
			// leader's cancellation or an initialization timeout consumes an attempt.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, fmt.Errorf("reconnection aborted: %w", errors.Join(err, reconnectErr, ctxErr))
			}

			// Keep both the operation and final recovery failure inspectable.
			if attempt >= maxAttempts {
				log.WarnfContext(ctx, "Max session reconnect attempts reached for this operation, "+
					"giving up (attempts=%d/%d)", attempt, maxAttempts)
				return 0, fmt.Errorf("session reconnection failed: %w", errors.Join(err, reconnectErr))
			}

			// Continue to next attempt.
			attempt++
			continue
		}

		if reused {
			if reuseRetries >= maxAttempts {
				return 0, err
			}
			reuseRetries++
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, fmt.Errorf("reconnection aborted: %w", errors.Join(err, ctxErr))
		}

		log.DebugfContext(ctx, "Session reconnection successful, retrying operation (attempt=%d)",
			attempt)

		// Retry the operation after successful reconnection.
		failedGeneration, err = operation()
		if err == nil {
			log.DebugfContext(ctx, "Operation succeeded after session reconnection (attempt=%d)",
				attempt)
			return failedGeneration, nil
		}
		if m.isSessionValidationRequired(err) {
			m.markSessionNeedsValidation(failedGeneration)
			return 0, err
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, fmt.Errorf("reconnection aborted: %w", errors.Join(err, ctxErr))
		}

		// If operation still fails, check if we should retry reconnection.
		if !m.shouldAttemptSessionReconnect(err) {
			// Different error type, don't retry.
			return 0, err
		}

		// If we have more attempts, continue the loop.
		if attempt < maxAttempts {
			log.DebugfContext(ctx, "Operation failed after reconnection, will retry (attempt=%d/%d, error=%v)",
				attempt, maxAttempts, err)
		}
		if !reused {
			attempt++
		}
	}

	// All attempts exhausted.
	log.WarnfContext(ctx, "All reconnection attempts exhausted for this operation (max_attempts=%d)", maxAttempts)
	return 0, err
}

func (m *mcpSessionManager) validateSessionIfNeeded(ctx context.Context) error {
	maxTakeovers := m.sessionValidationMaxAttempts()
	var lastErr error
	// Concurrent later operations share validation. Only a live waiter whose
	// shared leader caller context was canceled may take over, within the
	// configured retry budget.
	for takeovers := 0; ; {
		if !m.sessionValidationNeeded() {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		do := m.validationGroup.Do
		if m.validationDo != nil {
			do = m.validationDo
		}
		_, err, _ := do("validate", func() (any, error) {
			epoch, needed := m.sessionValidationSnapshot()
			if !needed {
				return nil, nil
			}
			generation, err := m.executeOperationWithSessionReconnect(ctx, func() (uint64, error) {
				return m.probeSession(ctx)
			})
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if !errors.Is(err, ctxErr) {
						err = errors.Join(err, ctxErr)
					}
					return nil, &sessionValidationCallerCanceledError{err}
				}
				return nil, err
			}
			m.clearSessionValidation(generation, epoch)
			return nil, nil
		})
		if err == nil {
			if !m.sessionValidationNeeded() {
				return nil
			}
			if takeovers >= maxTakeovers {
				return fmt.Errorf("session validation did not stabilize after %d takeovers", maxTakeovers)
			}
			takeovers++
			continue
		}
		lastErr = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			if !errors.Is(err, ctxErr) {
				return errors.Join(err, ctxErr)
			}
			return err
		}
		var callerCanceled *sessionValidationCallerCanceledError
		if errors.As(err, &callerCanceled) {
			if takeovers >= maxTakeovers {
				return fmt.Errorf("session validation failed after %d takeovers: %w", maxTakeovers, lastErr)
			}
			takeovers++
			continue
		}
		return err
	}
}

func (m *mcpSessionManager) sessionValidationMaxAttempts() int {
	if m.sessionReconnectConfig != nil && m.sessionReconnectConfig.MaxReconnectAttempts > 0 {
		return m.sessionReconnectConfig.MaxReconnectAttempts
	}
	return 1
}

// probeSession performs a read-only MCP operation to confirm whether the
// remembered session is still accepted. Multi-write 404s are safe to treat as
// rejection evidence here because tools/list cannot execute a tool.
func (m *mcpSessionManager) probeSession(ctx context.Context) (uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	generation := m.clientGeneration
	if m.client == nil || (m.reconnectEnabled() && m.client.GetState() == mcp.StateDisconnected) {
		return generation, &sessionRecoveryError{errors.New("transport is closed")}
	}
	listCtx, cancel := m.createTimeoutContext(ctx, "sessionValidation")
	defer cancel()
	listCtx, evidence := m.traceSessionRequest(listCtx)
	if _, err := m.client.ListTools(listCtx, &mcp.ListToolsRequest{}); err != nil {
		return generation, fmt.Errorf(
			"failed to validate MCP session: %w",
			m.sessionRequestError(listCtx, evidence, err, "list tools request failed: ", true),
		)
	}
	return generation, nil
}

func (m *mcpSessionManager) sessionValidationSnapshot() (uint64, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessionValidationEpoch, m.sessionNeedsValidation &&
		m.client != nil && m.connected && m.initialized
}

func (m *mcpSessionManager) sessionValidationNeeded() bool {
	_, needed := m.sessionValidationSnapshot()
	return needed
}

func (m *mcpSessionManager) markSessionNeedsValidation(generation uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clientGeneration != generation || m.client == nil || !m.connected || !m.initialized {
		return
	}
	m.sessionNeedsValidation = true
	m.sessionValidationEpoch++
}

func (m *mcpSessionManager) clearSessionValidation(generation, epoch uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clientGeneration == generation && m.sessionValidationEpoch == epoch {
		m.sessionNeedsValidation = false
	}
}

func (m *mcpSessionManager) resetSessionValidationLocked() {
	m.sessionNeedsValidation = false
	m.sessionValidationEpoch++
}

func (m *mcpSessionManager) isSessionValidationRequired(err error) bool {
	var validation *sessionValidationRequiredError
	return errors.As(err, &validation)
}

// shouldAttemptSessionReconnect accepts only evidence classified before tool-name wrapping.
func (m *mcpSessionManager) shouldAttemptSessionReconnect(err error) bool {
	var recovery *sessionRecoveryError
	return m.reconnectEnabled() && errors.As(err, &recovery)
}

// recreateSession recreates the MCP session by closing the old connection,
// creating a new client, and re-initializing the session.
// Uses singleflight to ensure only one reconnection happens at a time across all goroutines.
// Its result distinguishes reuse from a completed reconnect for retry budgeting.
func (m *mcpSessionManager) recreateSession(ctx context.Context, failedGeneration uint64) (bool, error) {
	// Use singleflight to ensure only one reconnection happens at a time
	// If multiple goroutines call this simultaneously, only one will execute,
	// and others will wait for the result
	do := m.reconnectGroup.Do
	if m.reconnectDo != nil {
		do = m.reconnectDo
	}
	result, err, _ := do("reconnect", func() (any, error) {
		return m.doRecreateSession(ctx, failedGeneration)
	})
	reused, _ := result.(bool)
	return reused, err
}

// doRecreateSession performs session recreation and reports whether it reused
// a healthy replacement instead of attempting to create a client.
func (m *mcpSessionManager) doRecreateSession(ctx context.Context, failedGeneration uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// A delayed failure must not retire a healthy replacement and delete its
	// remote state. Keep the existing reconnect behavior when cleanup is disabled.
	if m.sessionTerminationTimeout > 0 &&
		(m.config.Transport == string(transportStreamable) || m.config.Transport == "streamable_http") &&
		m.clientGeneration != failedGeneration && m.client != nil && m.connected && m.initialized {
		m.resetSessionValidationLocked()
		return true, nil
	}

	log.DebugContext(ctx, "Recreating MCP session")

	// Close existing client if any.
	if m.client != nil {
		if closeErr := m.closeClient(ctx); closeErr != nil &&
			!isBenignMCPClientCloseError(closeErr) {
			log.WarnContext(
				ctx,
				"Failed to close old client during session recreation",
				"error",
				closeErr,
			)
		}
		m.client = nil
	}

	// Reset connection state (will be set to true on success).
	m.connected = false
	m.initialized = false
	m.resetSessionValidationLocked()

	// Create new client.
	client, err := m.createClient()
	if err != nil {
		return false, fmt.Errorf("failed to create new MCP client during session recreation: %w", err)
	}

	m.client = client
	m.clientGeneration++
	m.connected = true

	// Re-initialize the session.
	if err := m.initialize(ctx); err != nil {
		m.connected = false
		if closeErr := client.Close(); closeErr != nil &&
			!isBenignMCPClientCloseError(closeErr) {
			log.ErrorContext(ctx, "Failed to close client after re-initialization failure",
				"close_error", closeErr, "init_error", err)
		}
		m.client = nil
		return false, fmt.Errorf("failed to re-initialize MCP session: %w", err)
	}

	log.DebugContext(ctx, "MCP session recreation completed successfully")
	return false, nil
}
