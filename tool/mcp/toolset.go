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

// sessionReconnectErrorPatterns defines error patterns that trigger session reconnection.
// Conservative approach: only reconnect for clear connection/session failures.
// Configuration errors (DNS) and potential performance issues (timeout) are excluded.
var sessionReconnectErrorPatterns = []string{
	"session_expired:",       // Explicit session expiration from transport layer
	"transport is closed",    // Transport layer closed
	"client not initialized", // MCP client not initialized
	"not initialized",        // Generic initialization error
	"connection refused",     // Server not reachable (possibly restarting)
	"connection reset",       // Connection reset by peer
	"EOF",                    // End of file (stream closed)
	"broken pipe",            // Broken connection
	"HTTP 404",               // Session not found on server
	"status code 404",        // trpc-mcp-go streamable/SSE HTTP 404 error
	"status code: 404",       // trpc-mcp-go SSE Connect HTTP 404 error
}

// sessionReconnectCaseInsensitivePatterns matches session errors whose casing
// varies across MCP servers (for example "Session not found or expired").
var sessionReconnectCaseInsensitivePatterns = []string{
	"session not found",
}

const (
	processAlreadyFinishedText     = "process already finished"
	defaultSessionReconnectTimeout = 30 * time.Second
)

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

// Close implements the ToolSet interface.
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
	config                 ConnectionConfig
	mcpOptions             []mcp.ClientOption      // MCP client options
	sessionReconnectConfig *SessionReconnectConfig // Session reconnection configuration
	client                 mcp.Connector
	mu                     sync.RWMutex
	connected              bool
	initialized            bool
	closed                 bool
	lifecycleEpoch         uint64             // Monotonic epoch incremented on close/reopen to isolate lifecycle work
	sessionGen             uint64             // Monotonic generation incremented on each successful session initialization
	reconnectGroup         singleflight.Group // Ensures only one reconnection happens at a time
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
	if m.connected {
		m.mu.Unlock()
		return nil
	}
	if m.closed {
		m.closed = false
		m.lifecycleEpoch++
	}
	epoch := m.lifecycleEpoch
	m.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("failed to initialize MCP session: %w", err)
	}

	log.DebugContext(ctx, "Connecting to MCP server", "transport", m.config.Transport)

	baseCtx := context.WithoutCancel(ctx)
	timeout := m.config.Timeout
	if timeout <= 0 {
		timeout = defaultSessionReconnectTimeout
	}

	ch := m.reconnectGroup.DoChan(fmt.Sprintf("session-%d", epoch), func() (any, error) {
		connectCtx, cancel := context.WithTimeout(baseCtx, timeout)
		defer cancel()
		return nil, m.doConnectOrRecreate(connectCtx, epoch, 0, false, false)
	})

	select {
	case <-ctx.Done():
		return fmt.Errorf("failed to initialize MCP session: %w", ctx.Err())
	case res := <-ch:
		if res.Err != nil {
			return res.Err
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("failed to initialize MCP session: %w", err)
		}
		return nil
	}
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
	if err := m.initializeClient(ctx, m.client); err != nil {
		return err
	}
	m.initialized = true
	return nil
}

func (m *mcpSessionManager) initializeClient(ctx context.Context, client mcp.Connector) error {
	log.DebugContext(ctx, "Initializing MCP session")

	initCtx, cancel := m.createTimeoutContext(ctx, "initialize")
	defer cancel()
	initReq := &mcp.InitializeRequest{}
	initResp, err := client.Initialize(initCtx, initReq)
	if err != nil {
		return fmt.Errorf("failed to initialize MCP session: %w", err)
	}

	log.DebugContext(ctx, "MCP session initialized",
		"server_name", initResp.ServerInfo.Name,
		"server_version", initResp.ServerInfo.Version,
		"protocol_version", initResp.ProtocolVersion)
	return nil
}

// listTools retrieves the list of available tools from the MCP server.
func (m *mcpSessionManager) listTools(ctx context.Context) ([]mcp.Tool, error) {
	var result []mcp.Tool

	// Execute with session reconnection support
	operationErr := m.executeWithSessionReconnectWithGen(ctx, func() (uint64, error) {
		m.mu.RLock()
		defer m.mu.RUnlock()

		gen := m.sessionGen
		if m.client == nil {
			return gen, fmt.Errorf("transport is closed")
		}

		log.DebugContext(ctx, "Listing tools from MCP server")

		listCtx, cancel := m.createTimeoutContext(ctx, "listTools")
		defer cancel()
		listReq := &mcp.ListToolsRequest{}
		listResp, listErr := m.client.ListTools(listCtx, listReq)
		if listErr != nil {
			return gen, fmt.Errorf("failed to list tools: %w", listErr)
		}

		log.DebugContext(ctx, "Listed tools from MCP server", "count", len(listResp.Tools))
		result = listResp.Tools
		return gen, nil
	})

	return result, operationErr
}

// callTool executes a tool call on the MCP server.
// Returns the full CallToolResult including Meta field for metadata access.
func (m *mcpSessionManager) callTool(ctx context.Context, name string, arguments map[string]any) (*mcp.CallToolResult, error) {
	var result *mcp.CallToolResult

	// Execute with session reconnection support
	operationErr := m.executeWithSessionReconnectWithGen(ctx, func() (uint64, error) {
		m.mu.RLock()
		defer m.mu.RUnlock()

		gen := m.sessionGen
		if m.client == nil {
			return gen, fmt.Errorf("transport is closed")
		}

		log.DebugContext(ctx, "Calling tool", "name", name, "arguments", arguments)

		toolCtx, cancel := m.createTimeoutContext(ctx, "callTool")
		defer cancel()
		callReq := &mcp.CallToolRequest{}
		callReq.Params.Name = name
		callReq.Params.Arguments = arguments

		callResp, callErr := m.client.CallTool(toolCtx, callReq)
		if callErr != nil {
			// Enhanced error with parameter information.
			enhancedErr := fmt.Errorf("failed to call tool %s: %w", name, callErr)
			log.ErrorfContext(ctx, "Tool call failed (name=%s, error=%v)", name, callErr)
			return gen, enhancedErr
		}

		log.DebugContext(ctx, "Tool call completed", "name", name, "content_count", len(callResp.Content))
		// Handle structured content if present
		if len(callResp.Content) == 0 && callResp.StructuredContent != nil {
			structuredBytes, err := json.Marshal(callResp.StructuredContent)
			if err != nil {
				return gen, fmt.Errorf("marshal structured content: %w", err)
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
		return gen, nil
	})

	// Ensure result is nil on error
	if operationErr != nil {
		return nil, operationErr
	}
	return result, nil
}

// close closes the MCP session and client connection.
func (m *mcpSessionManager) close() error {
	m.mu.Lock()
	m.closed = true
	m.lifecycleEpoch++
	if !m.connected || m.client == nil {
		m.mu.Unlock()
		return nil
	}
	client := m.client
	m.connected = false
	m.initialized = false
	m.client = nil
	m.mu.Unlock()

	log.Debug("Closing MCP session")

	err := client.Close()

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

func (m *mcpSessionManager) sessionLifecycleState() (uint64, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lifecycleEpoch, m.closed
}

func (m *mcpSessionManager) currentSessionGeneration() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessionGen
}

func (m *mcpSessionManager) isSessionReplaced(failedGen uint64) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.connected && m.initialized && m.sessionGen != failedGen
}

// executeWithSessionReconnect executes an operation with automatic session reconnection support.
// Uses per-operation retry strategy: each operation gets independent reconnection attempts.
// If the operation fails with a session-expired error and session reconnection is enabled,
// it will attempt to recreate the session and retry the operation up to maxAttempts times.
func (m *mcpSessionManager) executeWithSessionReconnect(ctx context.Context, operation func() error) error {
	return m.executeWithSessionReconnectWithGen(ctx, func() (uint64, error) {
		return m.currentSessionGeneration(), operation()
	})
}

func (m *mcpSessionManager) executeWithSessionReconnectWithGen(
	ctx context.Context,
	operation func() (uint64, error),
) error {
	// Execute the operation first
	attemptGen, err := operation()
	if err == nil {
		return nil
	}

	// Check if session reconnection should be attempted
	if !m.shouldAttemptSessionReconnect(err) {
		return err
	}

	// Get max attempts from config
	maxAttempts := m.sessionReconnectConfig.MaxReconnectAttempts

	// Per-operation reconnection attempts
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		// Check if context is already cancelled or timed out.
		if ctx.Err() != nil {
			log.DebugfContext(ctx, "Context cancelled or timed out, stopping reconnection attempts "+
				"(attempt=%d, error=%v)", attempt, ctx.Err())
			return fmt.Errorf("reconnection aborted: %w", ctx.Err())
		}

		log.DebugfContext(ctx,
			"Session expired error detected, attempting session reconnection (attempt=%d/%d)",
			attempt, maxAttempts)

		// Attempt session reconnection.
		if reconnectErr := m.recreateSessionForGeneration(ctx, attemptGen); reconnectErr != nil {
			if ctx.Err() != nil {
				log.DebugfContext(ctx, "Context cancelled or timed out while waiting for session reconnection "+
					"(attempt=%d, error=%v)", attempt, ctx.Err())
				return fmt.Errorf("reconnection aborted: %w", ctx.Err())
			}

			log.ErrorfContext(ctx, "Session reconnection failed (attempt=%d/%d, reconnect_error=%v, "+
				"original_error=%v)", attempt, maxAttempts, reconnectErr, err)

			// If this was the last attempt, return the original error.
			if attempt >= maxAttempts {
				log.WarnfContext(ctx, "Max session reconnect attempts reached for this operation, "+
					"giving up (attempts=%d/%d)", attempt, maxAttempts)
				return err
			}

			// Continue to next attempt.
			continue
		}

		log.DebugfContext(ctx, "Session reconnection successful, retrying operation (attempt=%d)",
			attempt)

		// Retry the operation after successful reconnection.
		attemptGen, err = operation()
		if err == nil {
			log.DebugfContext(ctx, "Operation succeeded after session reconnection (attempt=%d)",
				attempt)
			return nil
		}

		// If operation still fails, check if we should retry reconnection.
		if !m.shouldAttemptSessionReconnect(err) {
			// Different error type, don't retry.
			return err
		}

		// If we have more attempts, continue the loop.
		if attempt < maxAttempts {
			log.DebugfContext(ctx, "Operation failed after reconnection, will retry (attempt=%d/%d, error=%v)",
				attempt, maxAttempts, err)
		}
	}

	// All attempts exhausted.
	log.WarnfContext(ctx, "All reconnection attempts exhausted for this operation (max_attempts=%d)", maxAttempts)
	return err
}

// shouldAttemptSessionReconnect determines if session reconnection should be attempted
// based on the error type and configuration.
func (m *mcpSessionManager) shouldAttemptSessionReconnect(err error) bool {
	// Check if session reconnection is enabled
	if m.sessionReconnectConfig == nil || !m.sessionReconnectConfig.EnableAutoReconnect {
		return false
	}

	if err == nil {
		return false
	}

	errStr := err.Error()

	// Check for connection/session errors that indicate reconnection should be attempted.
	for _, pattern := range sessionReconnectErrorPatterns {
		if strings.Contains(errStr, pattern) {
			return true
		}
	}

	lowerErr := strings.ToLower(errStr)
	for _, pattern := range sessionReconnectCaseInsensitivePatterns {
		if strings.Contains(lowerErr, pattern) {
			return true
		}
	}

	return false
}

// recreateSession recreates the MCP session by closing the old connection,
// creating a new client, and re-initializing the session.
// Uses singleflight to ensure only one reconnection happens at a time across all goroutines.
func (m *mcpSessionManager) recreateSession(ctx context.Context) error {
	return m.recreateSessionForGeneration(ctx, m.currentSessionGeneration())
}

func (m *mcpSessionManager) recreateSessionForGeneration(ctx context.Context, failedGen uint64) error {
	// Detach cancellation/deadline so a canceled leading caller does not fail
	// concurrent waiters, while preserving context values (e.g. auth headers/trace).
	baseCtx := context.WithoutCancel(ctx)
	timeout := m.config.Timeout
	if timeout <= 0 {
		timeout = defaultSessionReconnectTimeout
	}

	for {
		if m.isSessionReplaced(failedGen) {
			return ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		epoch, closed := m.sessionLifecycleState()
		if closed {
			return fmt.Errorf("transport is closed")
		}

		ch := m.reconnectGroup.DoChan(fmt.Sprintf("session-%d", epoch), func() (any, error) {
			reconnectCtx, cancel := context.WithTimeout(baseCtx, timeout)
			defer cancel()
			return nil, m.doConnectOrRecreate(reconnectCtx, epoch, failedGen, true, true)
		})

		select {
		case <-ctx.Done():
			return ctx.Err()
		case res := <-ch:
			if res.Err != nil {
				return res.Err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if m.isSessionReplaced(failedGen) {
				return nil
			}
		}
	}
}

// doRecreateSession performs the actual session recreation logic.
func (m *mcpSessionManager) doRecreateSession(ctx context.Context) error {
	epoch, closed := m.sessionLifecycleState()
	if closed {
		return fmt.Errorf("transport is closed")
	}
	return m.doConnectOrRecreate(ctx, epoch, 0, false, true)
}

func closeMCPClientBestEffort(ctx context.Context, client mcp.Connector, msg string) {
	if client == nil {
		return
	}
	if closeErr := client.Close(); closeErr != nil && !isBenignMCPClientCloseError(closeErr) {
		log.WarnContext(ctx, msg, "error", closeErr)
	}
}

func (m *mcpSessionManager) prepareConnectOrRecreate(
	expectedEpoch uint64,
	failedGen uint64,
	checkGen bool,
	isReconnect bool,
) (mcp.Connector, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed || m.lifecycleEpoch != expectedEpoch {
		return nil, false, fmt.Errorf("transport is closed")
	}
	if !isReconnect {
		if m.connected {
			return nil, true, nil
		}
		return nil, false, nil
	}
	if checkGen && m.connected && m.initialized && m.sessionGen != failedGen {
		return nil, true, nil
	}

	oldClient := m.client
	m.client = nil
	m.connected = false
	m.initialized = false
	return oldClient, false, nil
}

func (m *mcpSessionManager) publishConnectedClient(
	ctx context.Context,
	client mcp.Connector,
	expectedEpoch uint64,
	isReconnect bool,
) error {
	m.mu.Lock()
	if m.closed || m.lifecycleEpoch != expectedEpoch {
		m.mu.Unlock()
		closeMCPClientBestEffort(ctx, client, "Failed to close initialized client after manager close")
		return fmt.Errorf("transport is closed")
	}
	if !isReconnect && m.connected {
		m.mu.Unlock()
		closeMCPClientBestEffort(ctx, client, "Failed to close duplicate client after concurrent connect")
		return nil
	}
	staleClient := m.client
	m.client = client
	m.connected = true
	m.initialized = true
	m.sessionGen++
	m.mu.Unlock()

	closeMCPClientBestEffort(ctx, staleClient, "Failed to close replaced client after session update")
	return nil
}

func (m *mcpSessionManager) doConnectOrRecreate(
	ctx context.Context,
	expectedEpoch uint64,
	failedGen uint64,
	checkGen bool,
	isReconnect bool,
) error {
	oldClient, skip, err := m.prepareConnectOrRecreate(expectedEpoch, failedGen, checkGen, isReconnect)
	if err != nil || skip {
		return err
	}

	if isReconnect {
		log.DebugContext(ctx, "Recreating MCP session")
	}

	// Close existing client outside the manager lock so concurrent waiters
	// do not block on network/transport teardown.
	closeMCPClientBestEffort(ctx, oldClient, "Failed to close old client during session recreation")

	// Create and initialize new client without holding m.mu so new callers
	// can still respect their own context deadlines instead of blocking on RLock.
	client, err := m.createClient()
	if err != nil {
		if isReconnect {
			return fmt.Errorf("failed to create new MCP client during session recreation: %w", err)
		}
		return fmt.Errorf("failed to create MCP client: %w", err)
	}

	if err := m.initializeClient(ctx, client); err != nil {
		closeMCPClientBestEffort(ctx, client, "Failed to close client after initialization failure")
		if isReconnect {
			return fmt.Errorf("failed to re-initialize MCP session: %w", err)
		}
		return fmt.Errorf("failed to initialize MCP session: %w", err)
	}

	if err := m.publishConnectedClient(ctx, client, expectedEpoch, isReconnect); err != nil {
		return err
	}

	if isReconnect {
		log.DebugContext(ctx, "MCP session recreation completed successfully")
	} else {
		log.DebugContext(ctx, "Successfully connected to MCP server")
	}
	return nil
}
