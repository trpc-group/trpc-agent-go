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
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"golang.org/x/net/http/httpguts"

	internaltool "trpc.group/trpc-go/trpc-agent-go/internal/tool"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	toolmcp "trpc.group/trpc-go/trpc-agent-go/tool/mcp"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

const (
	defaultMCPInitTimeout               = 30 * time.Second
	defaultMCPSessionTerminationTimeout = 2 * time.Second
	maxMCPTransportTimeout              = 24 * time.Hour
)

type mcpServerConfig struct {
	stdio *acpsdk.McpServerStdio
	http  *acpsdk.McpServerHttpInline
	name  string
}

var errMCPCrossOriginRedirect = errors.New(
	"cross-origin MCP HTTP redirect is not allowed",
)

type sameOriginHTTPReqHandler struct {
	next tmcp.HTTPReqHandler
}

func (h sameOriginHTTPReqHandler) Handle(
	ctx context.Context,
	client *http.Client,
	request *http.Request,
) (*http.Response, error) {
	clientCopy := *client
	configuredCheckRedirect := client.CheckRedirect
	clientCopy.CheckRedirect = func(
		redirect *http.Request,
		via []*http.Request,
	) error {
		if !sameHTTPOrigin(request.URL, redirect.URL) {
			return errMCPCrossOriginRedirect
		}
		if configuredCheckRedirect != nil {
			return configuredCheckRedirect(redirect, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	next := h.next
	if next == nil {
		next = tmcp.NewDefaultHTTPReqHandler()
	}
	return next.Handle(ctx, &clientCopy, request)
}

func initializeMCPServers(
	ctx context.Context,
	servers []acpsdk.McpServer,
) ([]tool.Tool, []tool.ToolSet, error) {
	return initializeMCPServersWithTimeout(ctx, servers, defaultMCPInitTimeout)
}

func initializeMCPServersWithTimeout(
	ctx context.Context,
	servers []acpsdk.McpServer,
	timeout time.Duration,
) ([]tool.Tool, []tool.ToolSet, error) {
	log.DebugContext(ctx, "Initializing ACP MCP servers", "server_count", len(servers))
	configs := make([]mcpServerConfig, 0, len(servers))
	usedNames := make(map[string]struct{}, len(servers))
	for _, server := range servers {
		config, err := validateMCPServer(server, usedNames)
		if err != nil {
			return nil, nil, err
		}
		configs = append(configs, config)
	}

	var tools []tool.Tool
	var toolSets []tool.ToolSet
	usedToolNames := make(map[string]string)
	for _, config := range configs {
		log.DebugContext(
			ctx,
			"Starting ACP MCP server",
			"mcp_server",
			config.name,
			"transport",
			config.transport(),
		)
		toolSet := toolmcp.NewMCPToolSet(
			config.connectionConfig(),
			config.toolSetOptions()...,
		)
		toolSets = append(toolSets, toolSet)
		initCtx, cancel := context.WithTimeout(ctx, timeout)
		err := toolSet.Init(initCtx)
		var serverTools []tool.Tool
		if err == nil {
			serverTools = internaltool.NewNamedToolSet(toolSet).Tools(initCtx)
		}
		cancel()
		if err != nil {
			log.WarnContext(
				ctx,
				"Failed to initialize ACP MCP server",
				"mcp_server",
				config.name,
				"transport",
				config.transport(),
				"error",
				err,
			)
			closeMCPServers(ctx, toolSets, defaultShutdownTimeout)
			return nil, nil, acpsdk.NewInternalError(map[string]any{
				"mcpServer": config.name,
				"reason":    fmt.Sprintf("failed to initialize %s MCP server", config.transport()),
			})
		}
		if err := validateMCPToolNames(config.name, serverTools, usedToolNames); err != nil {
			log.WarnContext(
				ctx,
				"Rejected ACP MCP server with conflicting tool names",
				"mcp_server",
				config.name,
				"transport",
				config.transport(),
				"error",
				err,
			)
			closeMCPServers(ctx, toolSets, defaultShutdownTimeout)
			return nil, nil, err
		}
		tools = append(tools, serverTools...)
		log.DebugContext(
			ctx,
			"ACP MCP server initialized",
			"mcp_server",
			config.name,
			"transport",
			config.transport(),
			"tool_count",
			len(serverTools),
		)
	}
	log.DebugContext(
		ctx,
		"ACP MCP server initialization completed",
		"server_count",
		len(toolSets),
		"tool_count",
		len(tools),
	)
	return tools, toolSets, nil
}

func validateMCPToolNames(
	serverName string,
	serverTools []tool.Tool,
	used map[string]string,
) error {
	for _, serverTool := range serverTools {
		declaration := serverTool.Declaration()
		if declaration == nil {
			continue
		}
		if previousServer, exists := used[declaration.Name]; exists {
			return acpsdk.NewInvalidParams(map[string]any{
				"mcpServer":      serverName,
				"previousServer": previousServer,
				"toolName":       declaration.Name,
				"reason":         "MCP tool names conflict after server prefixing",
			})
		}
		used[declaration.Name] = serverName
	}
	return nil
}

func validateSessionToolNames(tools []tool.Tool) error {
	used := make(map[string]struct{}, len(tools))
	for _, candidate := range tools {
		if candidate == nil {
			continue
		}
		declaration := candidate.Declaration()
		if declaration == nil || declaration.Name == "" {
			continue
		}
		if _, exists := used[declaration.Name]; exists {
			return acpsdk.NewInvalidParams(map[string]any{
				"toolName": declaration.Name,
				"reason":   "ACP session tool names must be unique",
			})
		}
		used[declaration.Name] = struct{}{}
	}
	return nil
}

func validateMCPServer(
	server acpsdk.McpServer,
	usedNames map[string]struct{},
) (mcpServerConfig, error) {
	transportCount := 0
	for _, specified := range []bool{
		server.Stdio != nil,
		server.Http != nil,
		server.Sse != nil,
		server.Acp != nil,
	} {
		if specified {
			transportCount++
		}
	}
	if transportCount != 1 {
		return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
			"mcpServers": "exactly one MCP transport must be specified",
		})
	}

	var config mcpServerConfig
	var name string
	switch {
	case server.Stdio != nil:
		config.stdio = server.Stdio
		name = server.Stdio.Name
	case server.Http != nil:
		config.http = server.Http
		name = server.Http.Name
	default:
		transport := "sse"
		if server.Acp != nil {
			transport = "acp"
		}
		return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
			"mcpServers": "unsupported MCP transport",
			"transport":  transport,
		})
	}

	if strings.TrimSpace(name) == "" {
		return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
			"mcpServers": "MCP server name is required",
		})
	}

	if config.stdio != nil {
		if strings.TrimSpace(config.stdio.Command) == "" {
			return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
				"mcpServer": name,
				"command":   "MCP server command is required",
			})
		}
		for _, env := range config.stdio.Env {
			if strings.TrimSpace(env.Name) == "" {
				return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
					"mcpServer": name,
					"env":       "environment variable name is required",
				})
			}
		}
	}
	if config.http != nil {
		if err := validateMCPHTTPURL(name, config.http.Url); err != nil {
			return mcpServerConfig{}, err
		}
		for _, header := range config.http.Headers {
			headerName := strings.TrimSpace(header.Name)
			if headerName == "" {
				return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
					"mcpServer": name,
					"header":    "HTTP header name is required",
				})
			}
			if !httpguts.ValidHeaderFieldName(headerName) || !httpguts.ValidHeaderFieldValue(header.Value) {
				return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
					"mcpServer": name,
					"header":    "HTTP header name or value is invalid",
				})
			}
		}
	}

	normalizedName, err := normalizeMCPServerName(name)
	if err != nil {
		return mcpServerConfig{}, err
	}
	if _, exists := usedNames[normalizedName]; exists {
		return mcpServerConfig{}, acpsdk.NewInvalidParams(map[string]any{
			"mcpServer": name,
			"name":      "MCP server name conflicts after normalization",
		})
	}
	usedNames[normalizedName] = struct{}{}
	config.name = normalizedName
	return config, nil
}

func validateMCPHTTPURL(serverName, rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return acpsdk.NewInvalidParams(map[string]any{
			"mcpServer": serverName,
			"url":       "MCP server URL is required",
		})
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return acpsdk.NewInvalidParams(map[string]any{
			"mcpServer": serverName,
			"url":       "MCP server URL must be an absolute HTTP or HTTPS URL",
		})
	}
	return nil
}

func (c mcpServerConfig) transport() string {
	if c.http != nil {
		return "http"
	}
	return "stdio"
}

func (c mcpServerConfig) connectionConfig() toolmcp.ConnectionConfig {
	if c.http != nil {
		return toolmcp.ConnectionConfig{
			Transport: "streamable",
			ServerURL: strings.TrimSpace(c.http.Url),
			// Initialization and listing are bounded by initCtx; tool calls are
			// governed by the prompt context, with this value as a safety net.
			Timeout: maxMCPTransportTimeout,
		}
	}
	return toolmcp.ConnectionConfig{
		Transport: "stdio",
		Command:   c.stdio.Command,
		Args:      append([]string(nil), c.stdio.Args...),
		Env:       mcpEnv(c.stdio.Env),
		// trpc-mcp-go requires a positive stdio timeout.
		Timeout: maxMCPTransportTimeout,
	}
}

func (c mcpServerConfig) toolSetOptions() []toolmcp.ToolSetOption {
	options := []toolmcp.ToolSetOption{toolmcp.WithName(c.name)}
	if c.http == nil {
		return options
	}
	options = append(options,
		toolmcp.WithSessionReconnect(3),
		toolmcp.WithSessionTermination(defaultMCPSessionTerminationTimeout),
	)
	mcpOptions := []tmcp.ClientOption{
		tmcp.WithClientGetSSEEnabled(false),
		// Stateful transports add session headers even without static headers.
		tmcp.WithHTTPReqHandler(newSameOriginHTTPReqHandler()),
	}
	if headers := mcpHeaders(c.http.Headers); len(headers) > 0 {
		mcpOptions = append(mcpOptions, tmcp.WithHTTPHeaders(headers))
	}
	options = append(options, toolmcp.WithMCPOptions(mcpOptions...))
	return options
}

func newSameOriginHTTPReqHandler() sameOriginHTTPReqHandler {
	// ACP does not customize the MCP service name or HTTP handler options, so
	// these arguments match the transport's default factory invocation.
	return sameOriginHTTPReqHandler{
		next: tmcp.NewHTTPReqHandler(""),
	}
}

func sameHTTPOrigin(first, second *url.URL) bool {
	if first == nil || second == nil {
		return false
	}
	return strings.EqualFold(first.Scheme, second.Scheme) &&
		strings.EqualFold(first.Hostname(), second.Hostname()) &&
		httpURLPort(first) == httpURLPort(second)
}

func httpURLPort(serverURL *url.URL) string {
	if port := serverURL.Port(); port != "" {
		return port
	}
	switch strings.ToLower(serverURL.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func normalizeMCPServerName(name string) (string, error) {
	var normalized strings.Builder
	hasAlphaNumeric := false
	for _, char := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case char >= 'a' && char <= 'z':
			normalized.WriteRune(char)
			hasAlphaNumeric = true
		case char >= '0' && char <= '9':
			normalized.WriteRune(char)
			hasAlphaNumeric = true
		case char == '_':
			normalized.WriteRune(char)
		default:
			normalized.WriteByte('_')
		}
	}
	if !hasAlphaNumeric {
		return "", acpsdk.NewInvalidParams(map[string]any{
			"mcpServer": name,
			"name":      "MCP server name must contain a letter or digit",
		})
	}
	return normalized.String(), nil
}

func mcpEnv(env []acpsdk.EnvVariable) map[string]string {
	if len(env) == 0 {
		return nil
	}
	result := make(map[string]string, len(env))
	for _, variable := range env {
		result[variable.Name] = variable.Value
	}
	return result
}

func mcpHeaders(headers []acpsdk.HttpHeader) http.Header {
	if len(headers) == 0 {
		return nil
	}
	result := make(http.Header, len(headers))
	for _, header := range headers {
		result.Add(strings.TrimSpace(header.Name), header.Value)
	}
	return result
}

func closeMCPServers(
	ctx context.Context,
	toolSets []tool.ToolSet,
	timeout time.Duration,
) error {
	if len(toolSets) == 0 {
		return nil
	}
	type closeResult struct {
		name string
		err  error
	}
	results := make(chan closeResult, len(toolSets))
	for _, toolSet := range toolSets {
		go func(toolSet tool.ToolSet) {
			if err := toolSet.Close(); err != nil {
				log.WarnContext(
					ctx,
					"Failed to close ACP MCP server",
					"mcp_server",
					toolSet.Name(),
					"error",
					err,
				)
				results <- closeResult{name: toolSet.Name(), err: err}
				return
			}
			log.DebugContext(
				ctx,
				"Closed ACP MCP server",
				"mcp_server",
				toolSet.Name(),
			)
			results <- closeResult{name: toolSet.Name()}
		}(toolSet)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	remaining := len(toolSets)
	var closeErrors []error
	for remaining > 0 {
		select {
		case result := <-results:
			remaining--
			if result.err != nil {
				closeErrors = append(closeErrors, fmt.Errorf(
					"close MCP server %q: %w",
					result.name,
					result.err,
				))
			}
		case <-timer.C:
			log.WarnContext(
				ctx,
				"Timed out waiting for ACP MCP servers to close",
				"timeout",
				timeout,
				"mcp_server_count",
				len(toolSets),
				"remaining_mcp_server_count",
				remaining,
			)
			closeErrors = append(closeErrors, fmt.Errorf(
				"timed out closing %d ACP MCP servers after %s",
				remaining,
				timeout,
			))
			return errors.Join(closeErrors...)
		}
	}
	return errors.Join(closeErrors...)
}
