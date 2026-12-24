//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcp

import (
	"fmt"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

// filterMode defines how the filter should behave.
type filterMode string

// transport specifies the transport method: "stdio", "sse", "streamable_http".
type transport string

const (
	// transportStdio is the stdio transport.
	transportStdio transport = "stdio"
	// transportSSE is the Server-Sent Events transport.
	transportSSE transport = "sse"
	// transportStreamable is the streamable HTTP transport.
	transportStreamable transport = "streamable"

	// FilterModeInclude specifies that only listed tools should be included.
	FilterModeInclude filterMode = "include"
	// FilterModeExclude specifies that listed tools should be excluded.
	FilterModeExclude filterMode = "exclude"
)

// Default configurations.
const (
	// minReconnectAttempts is the minimum allowed reconnection attempts.
	minReconnectAttempts = 1
	// maxReconnectAttemptsLimit is the maximum allowed reconnection attempts.
	maxReconnectAttemptsLimit = 10
)

var (
	defaultClientInfo = mcp.Implementation{
		Name:    "trpc-agent-go",
		Version: "1.0.0",
	}
)

// ConnectionConfig defines the configuration for connecting to an MCP server.
type ConnectionConfig struct {
	// Transport specifies the transport method: "stdio", "sse", "streamable".
	Transport string `json:"transport"`

	// Streamable/SSE configuration.
	ServerURL string            `json:"server_url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`

	// STDIO configuration.
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Env contains additional environment variables for a stdio MCP server.
	// The child process inherits the current process environment, and entries
	// in Env override inherited values with the same name. It is ignored for
	// other transports.
	Env map[string]string `json:"env,omitempty"`

	// Common configuration.
	Timeout time.Duration `json:"timeout,omitempty"`

	// Description provides a capability summary of this MCP server.
	// When set, mcpbroker exposes it in mcp_list_servers so the model can
	// decide which server to explore without listing every tool first.
	// ToolSet.Description also returns it, so hosts that present the
	// ToolSet's tools as one group, such as a provider-native tool
	// namespace, use it as the group description.
	Description string `json:"description,omitempty"`

	// Advanced configuration.
	ClientInfo mcp.Implementation `json:"client_info,omitempty"`
}

// SessionReconnectConfig configures bounded recovery of confirmed stateful HTTP
// session rejection and locally unavailable clients before request dispatch.
// Ambiguous operation failures do not authorize replay or immediate replacement;
// they may require validation by a later independent operation.
type SessionReconnectConfig struct {
	// EnableAutoReconnect enables session recovery for operations safe to retry.
	// The zero value disables recovery.
	EnableAutoReconnect bool `json:"enable_auto_reconnect"`
	// MaxReconnectAttempts specifies the maximum number of reconnection attempts
	// per operation to prevent infinite loops.
	// The option constructors clamp this value to the range 1-10.
	MaxReconnectAttempts int `json:"max_reconnect_attempts"`
}

// toolSetConfig holds internal configuration for ToolSet.
type toolSetConfig struct {
	connectionConfig          ConnectionConfig
	toolFilterFunc            tool.FilterFunc         // Tool filter function.
	mcpOptions                []mcp.ClientOption      // MCP client options.
	sessionReconnectConfig    *SessionReconnectConfig // Session reconnection configuration.
	sessionTerminationTimeout time.Duration
	name                      string // ToolSet name for identification and conflict resolution.
}

// ToolSetOption is a function type for configuring ToolSet.
type ToolSetOption func(*toolSetConfig)

// WithToolFilterFunc configures tool filtering.
//
// Example:
//
//	import "trpc.group/trpc-go/trpc-agent-go/tool"
//
//	// Include only specific tools
//	mcp.WithToolFilterFunc(tool.NewIncludeToolNamesFilter("echo", "add"))
//
//	// Exclude specific tools
//	mcp.WithToolFilterFunc(tool.NewExcludeToolNamesFilter("deprecated_tool"))
func WithToolFilterFunc(filterFunc tool.FilterFunc) ToolSetOption {
	return func(c *toolSetConfig) {
		c.toolFilterFunc = filterFunc
	}
}

// WithMCPOptions sets additional MCP client options.
// This can be used to pass options to the underlying MCP client.
func WithMCPOptions(options ...mcp.ClientOption) ToolSetOption {
	return func(c *toolSetConfig) {
		c.mcpOptions = append(c.mcpOptions, options...)
	}
}

// WithSessionTermination enables best-effort remote session termination before
// local client cleanup on Close and session replacement during reconnect.
// A positive timeout bounds each termination attempt; zero or a negative timeout
// disables termination, which is the default. Only streamable HTTP clients that
// implement mcp.SessionClient and have a nonempty session ID are eligible.
// Termination is attempted once per retiring client, without retries. Its errors
// are logged at warning level, and local Close still runs with its existing
// error behavior.
// Delayed failures reuse a healthy client established by another reconnect
// instead of retiring that replacement again. Such reuse retries do not consume
// configured reconnect attempts and are separately limited to that same count
// per operation.
//
// Close uses a background context with the configured timeout, so HTTP hooks
// cannot observe earlier request context values. Reconnect cleanup uses the
// caller's context, preserving values, cancellation, and any earlier deadline.
// Cleanup consumes the caller's total time budget; if that deadline expires,
// subsequent initialization or the retried operation can fail.
// Configure static headers or hooks that can authenticate without request values
// for final Close. Custom HTTP hooks and handlers must honor context cancellation
// for the timeout to bound cleanup; termination runs synchronously before Close.
// The timeout does not bound waiting for in-flight operations or local Close.
// Stop new tool calls and tool refreshes before final Close: this option does not
// change the existing ability of later calls to reconnect a closed ToolSet.
func WithSessionTermination(timeout time.Duration) ToolSetOption {
	return func(c *toolSetConfig) {
		c.sessionTerminationTimeout = timeout
	}
}

// WithSessionReconnect enables bounded session recovery; maxAttempts is clamped
// to 1-10. Recovery is disabled by default. For Streamable HTTP (including
// streamable_http), tools/call and tools/list may retry after a confirmed HTTP
// 404 on a single outgoing request carrying the current nonempty session ID.
// Local nil or disconnected clients can be restored before dispatch.
// A failed shared initialization consumes an attempt; a caller whose context
// remains live can continue within its remaining recovery budget.
//
// EOF, resets, response loss, and business/session keyword errors do not trigger
// replacement or replay, including on SSE and STDIO. A failed tool may have
// executed; inspect remote effects before deciding to invoke it again.
// Result-decoding failures report execution uncertainty and retain SDK causes.
// Multiple writes for one SDK operation, including 307/308 redirects, transport
// retries, and custom handler retries, cannot prove that the tool did not run.
// The current call is not replayed. That client generation is marked for
// validation, and a later independent call first performs a read-only tools/list
// probe; only a 404 on that probe reinitializes the session before the later call
// runs. A later call can also restore a locally disconnected client. Validation
// and each retry cycle use the configured timeout and reconnection bound.
// Internal probe or reinitialization timeouts are returned to every caller in
// the shared validation flight. Only cancellation of the shared leader's caller
// context lets a live waiter take over, within the configured validation bound.
// SDK v0.0.21 does not synchronize SSE stream closure with GetState, so later
// SSE calls may remain unable to recover until the SDK provides that evidence.
// Classification depends on SDK v0.0.21 legacy HTTP status error structure and
// per-operation HTTP traces. Every request written by the operation must carry
// the current session ID exactly once; missing, changed, duplicate, or
// unobservable session headers fail closed. The classifier uses write-count and
// session-header evidence rather than protocol-specific redirect headers, so
// HTTP/1.1 and HTTP/2 behave the same. Custom HTTP handlers must faithfully
// report responses; handlers, SDK retries, and application/model retries remain
// independently configured and can execute a tool more than once.
func WithSessionReconnect(maxAttempts int) ToolSetOption {
	return func(c *toolSetConfig) {
		// Clamp to valid range
		if maxAttempts < minReconnectAttempts {
			maxAttempts = minReconnectAttempts
		}
		if maxAttempts > maxReconnectAttemptsLimit {
			maxAttempts = maxReconnectAttemptsLimit
		}
		c.sessionReconnectConfig = &SessionReconnectConfig{
			EnableAutoReconnect:  true,
			MaxReconnectAttempts: maxAttempts,
		}
	}
}

// WithSessionReconnectConfig enables the same conservative session recovery as
// WithSessionReconnect using config.MaxReconnectAttempts, clamped to 1-10.
// It sets EnableAutoReconnect to true. See WithSessionReconnect for the recovery
// evidence requirements and execution uncertainty boundary.
func WithSessionReconnectConfig(config SessionReconnectConfig) ToolSetOption {
	return func(c *toolSetConfig) {
		// Always enable auto reconnect when using this option
		config.EnableAutoReconnect = true
		// Clamp to valid range
		if config.MaxReconnectAttempts < minReconnectAttempts {
			config.MaxReconnectAttempts = minReconnectAttempts
		}
		if config.MaxReconnectAttempts > maxReconnectAttemptsLimit {
			config.MaxReconnectAttempts = maxReconnectAttemptsLimit
		}
		c.sessionReconnectConfig = &config
	}
}

// WithName sets the ToolSet name used for model-visible tool name prefixing.
// When an MCP ToolSet is attached to an LLMAgent, the framework wraps it with
// NamedToolSet and exposes each tool as {name}_{remoteToolName} (for example,
// WithName("github") + remote tool "search" becomes "github_search"). Use a
// distinct name for each MCP ToolSet to avoid collisions; the default is "mcp".
func WithName(name string) ToolSetOption {
	return func(c *toolSetConfig) {
		c.name = name
	}
}

// Per-request dynamic HTTP headers (e.g. user-specific Authorization tokens)
// are supported directly through the upstream MCP client. Pass an
// mcp.WithHTTPBeforeRequest hook to WithMCPOptions and read whatever
// request-scoped values you need from the context:
//
//	import (
//	    tmcp "trpc.group/trpc-go/trpc-mcp-go"
//	    toolmcp "trpc.group/trpc-go/trpc-agent-go/tool/mcp"
//	)
//
//	ts := toolmcp.NewMCPToolSet(cfg,
//	    toolmcp.WithMCPOptions(tmcp.WithHTTPBeforeRequest(
//	        func(ctx context.Context, req *http.Request) error {
//	            for k, v := range headersFromContext(ctx) {
//	                req.Header.Set(k, v)
//	            }
//	            return nil
//	        },
//	    )),
//	)
//
// When this ToolSet is wired into llmagent via WithToolSets, enable
// llmagent.WithRefreshToolSetsOnRun(true) if initialize/listTools must also
// observe request-scoped headers. Otherwise only tools/call is guaranteed to
// use the current run context.

// validateTransport validates the transport string and returns the internal transport type.
func validateTransport(t string) (transport, error) {
	switch t {
	case "stdio":
		return transportStdio, nil
	case "sse":
		return transportSSE, nil
	case "streamable", "streamable_http":
		return transportStreamable, nil
	default:
		return "", fmt.Errorf("unsupported transport: %s, supported: stdio, sse, streamable", t)
	}
}
