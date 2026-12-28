//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package cubesandbox provides a CodeExecutor implementation backed by the
// official CubeSandbox Go SDK (github.com/tencentcloud/CubeSandbox/sdk/go).
package cubesandbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	csdk "github.com/tencentcloud/CubeSandbox/sdk/go"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
	"trpc.group/trpc-go/trpc-agent-go/log"
)

const (
	defaultExecutionTimeout = 300 * time.Second
	defaultCloseTimeout     = 15 * time.Second
	defaultLanguage         = "python"
)

// Compile-time checks for the core codeexecutor interfaces.
var (
	_ codeexecutor.CodeExecutor   = (*CodeExecutor)(nil)
	_ codeexecutor.EngineProvider = (*CodeExecutor)(nil)
)

// WorkspacePersistenceMode controls how long a sandbox workspace is reused.
type WorkspacePersistenceMode int

const (
	// WorkspacePersistencePerTurn creates a fresh workspace for each turn.
	// Files written during one turn are not visible to later turns through the
	// session workspace.
	WorkspacePersistencePerTurn WorkspacePersistenceMode = iota

	// WorkspacePersistencePerSession reuses one deterministic workspace for all
	// turns in the same session. Files written during one turn remain visible to
	// later turns in that session.
	WorkspacePersistencePerSession
)

// Option configures a CodeExecutor.
type Option func(*CodeExecutor)

// WithConfig replaces the base CubeSandbox SDK configuration. When not
// provided, NewWithContext starts from cubesandbox.NewConfigFromEnv().
// Individual options such as WithAPIURL, WithAPIKey, WithTemplate, WithProxy,
// and WithRequestTimeout override fields on top of this configuration.
func WithConfig(cfg csdk.Config) Option {
	return func(c *CodeExecutor) {
		c.baseConfig = &cfg
	}
}

// WithAPIURL overrides the CubeSandbox control-plane API URL.
func WithAPIURL(apiURL string) Option {
	return func(c *CodeExecutor) {
		c.apiURL = apiURL
	}
}

// WithAPIKey overrides the CubeSandbox API key.
func WithAPIKey(apiKey string) Option {
	return func(c *CodeExecutor) {
		c.apiKey = apiKey
	}
}

// WithTemplate sets the sandbox template ID or alias used when creating a new
// sandbox.
func WithTemplate(templateID string) Option {
	return func(c *CodeExecutor) {
		c.templateID = templateID
	}
}

// WithProxy configures CubeProxy data-plane routing. Non-empty/positive
// arguments override the corresponding fields in the SDK configuration.
func WithProxy(nodeIP string, port int, scheme string, sandboxDomain string) Option {
	return func(c *CodeExecutor) {
		c.proxyNodeIP = nodeIP
		c.proxyPortHTTP = port
		c.proxyScheme = scheme
		c.sandboxDomain = sandboxDomain
	}
}

// WithSandboxTimeout sets the sandbox idle TTL used when creating or
// connecting to a sandbox.
func WithSandboxTimeout(d time.Duration) Option {
	return func(c *CodeExecutor) {
		c.sandboxTimeout = &d
	}
}

// WithRequestTimeout sets the default HTTP request timeout for SDK calls.
func WithRequestTimeout(d time.Duration) Option {
	return func(c *CodeExecutor) {
		c.requestTimeout = d
	}
}

// WithExecutionTimeout sets the per-block timeout for ExecuteCode calls.
// Zero uses the default of 300 seconds.
func WithExecutionTimeout(d time.Duration) Option {
	return func(c *CodeExecutor) {
		c.executionTimeout = d
	}
}

// WithMaxProgramTimeout caps the timeout of each RunProgram invocation.
// A non-positive value leaves program timeouts uncapped.
func WithMaxProgramTimeout(d time.Duration) Option {
	return func(c *CodeExecutor) {
		c.maxProgramTimeout = d
	}
}

// WithHTTPClient injects a custom HTTP client into the CubeSandbox SDK client.
// When nil, the SDK constructs its own control-plane and data-plane clients
// (including CubeProxy dial routing when ProxyNodeIP is configured).
func WithHTTPClient(h *http.Client) Option {
	return func(c *CodeExecutor) {
		c.httpClient = h
	}
}

// WithTLSConfig sets a custom TLS configuration (for example, a private CA
// pool or InsecureSkipVerify in local test environments) while preserving
// CubeProxy data-plane dial routing when ProxyNodeIP is configured. Ignored
// when WithHTTPClient is also provided.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(c *CodeExecutor) {
		c.tlsConfig = cfg
	}
}

// WithCreateOptions sets CubeSandbox-native creation options (such as
// VolumeMounts, Network, AllowInternetAccess, CPU, Memory, RootfsSize, MCP,
// EnvVars, Metadata, and Extra). Explicit options such as WithTemplate and
// WithSandboxTimeout override the corresponding fields if set.
func WithCreateOptions(opts csdk.CreateOptions) Option {
	return func(c *CodeExecutor) {
		c.createOpts = opts
	}
}

// WithConnectOptions sets CubeSandbox-native options for Client.Connect when
// WithSandboxID is used.
func WithConnectOptions(opts csdk.ConnectOptions) Option {
	return func(c *CodeExecutor) {
		c.connectOpts = opts
	}
}

// WithSandboxID connects to an existing sandbox instead of creating a new one.
// A connected sandbox is not owned by the executor, so Close does not kill it.
func WithSandboxID(sandboxID string) Option {
	return func(c *CodeExecutor) {
		c.sandboxID = sandboxID
	}
}

// WithLanguage sets the default language used when a code block does not
// specify one (default: "python").
func WithLanguage(lang string) Option {
	return func(c *CodeExecutor) {
		c.defaultLanguage = lang
	}
}

// WithUser sets the sandbox user for envd commands, filesystem operations, and
// PTY sessions. When empty, the SDK defaults to "root".
func WithUser(user string) Option {
	return func(c *CodeExecutor) {
		c.user = user
	}
}

// WithSandboxRunBase sets the base directory inside the sandbox where
// per-execution workspaces are created (default: "/tmp/run").
func WithSandboxRunBase(dir string) Option {
	return func(c *CodeExecutor) {
		c.sandboxRunBase = dir
	}
}

// WithWorkspacePersistence sets the workspace persistence mode. The default is
// WorkspacePersistencePerTurn.
func WithWorkspacePersistence(mode WorkspacePersistenceMode) Option {
	return func(c *CodeExecutor) {
		c.workspacePersistence = mode
	}
}

// CodeExecutor executes code and workspace programs inside a CubeSandbox
// instance using the official CubeSandbox Go SDK.
type CodeExecutor struct {
	mu      sync.Mutex
	closeMu sync.Mutex

	// Configuration options.
	baseConfig           *csdk.Config
	apiURL               string
	apiKey               string
	templateID           string
	proxyNodeIP          string
	proxyPortHTTP        int
	proxyScheme          string
	sandboxDomain        string
	sandboxTimeout       *time.Duration
	requestTimeout       time.Duration
	executionTimeout     time.Duration
	maxProgramTimeout    time.Duration
	httpClient           *http.Client
	tlsConfig            *tls.Config
	createOpts           csdk.CreateOptions
	connectOpts          csdk.ConnectOptions
	sandboxID            string
	defaultLanguage      string
	user                 string
	sandboxRunBase       string
	workspacePersistence WorkspacePersistenceMode

	// Runtime state.
	client *csdk.Client
	sbx    *csdk.Sandbox
	rt     *workspaceRuntime
	owned  bool
	closed bool
}

// New creates a new CodeExecutor using context.Background(). When
// WithSandboxID is supplied it connects to an existing sandbox; otherwise a
// new sandbox is created.
func New(opts ...Option) (*CodeExecutor, error) {
	return NewWithContext(context.Background(), opts...)
}

// NewWithContext creates a new CodeExecutor using ctx for sandbox creation or
// connection.
func NewWithContext(ctx context.Context, opts ...Option) (*CodeExecutor, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c := &CodeExecutor{
		executionTimeout: defaultExecutionTimeout,
		defaultLanguage:  defaultLanguage,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	cfg := c.resolveConfig()
	var clientOpts []csdk.ClientOption
	if c.httpClient != nil {
		clientOpts = append(clientOpts, csdk.WithHTTPClient(c.httpClient))
	} else if customClient := newSDKHTTPClient(cfg, c.resolveTLSConfig()); customClient != nil {
		clientOpts = append(clientOpts, csdk.WithHTTPClient(customClient))
	}
	client := csdk.NewClient(cfg, clientOpts...)

	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = 30 * time.Second
	}

	var (
		sbx *csdk.Sandbox
		err error
	)
	if strings.TrimSpace(c.sandboxID) != "" {
		connectOpts := c.connectOpts
		if c.sandboxTimeout != nil {
			connectOpts.Timeout = csdk.DurationPtr(*c.sandboxTimeout)
		}
		connCtx, cancel := context.WithTimeout(ctx, reqTimeout)
		sbx, err = client.Connect(connCtx, c.sandboxID, connectOpts)
		cancel()
		c.owned = false
	} else {
		createOpts := c.createOpts
		if c.templateID != "" {
			createOpts.TemplateID = c.templateID
		}
		if c.sandboxTimeout != nil {
			createOpts.Timeout = csdk.DurationPtr(*c.sandboxTimeout)
		} else if createOpts.Timeout == nil && cfg.Timeout > 0 {
			createOpts.Timeout = csdk.DurationPtr(cfg.Timeout)
		}
		createCtx, cancel := context.WithTimeout(ctx, reqTimeout)
		sbx, err = client.Create(createCtx, createOpts)
		cancel()
		c.owned = true
	}
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("cubesandbox: create/connect sandbox: %w", err)
	}

	c.client = client
	c.sbx = sbx
	c.rt = newWorkspaceRuntime(c)

	log.Debugf("cubesandbox ready: id=%s", sbx.SandboxID)
	return c, nil
}

func (c *CodeExecutor) resolveConfig() csdk.Config {
	var cfg csdk.Config
	if c.baseConfig != nil {
		cfg = *c.baseConfig
	} else {
		cfg = csdk.NewConfigFromEnv()
	}
	if c.apiURL != "" {
		cfg.APIURL = c.apiURL
	}
	if c.apiKey != "" {
		cfg.APIKey = c.apiKey
	}
	if c.templateID != "" {
		cfg.TemplateID = c.templateID
	}
	if c.proxyNodeIP != "" {
		cfg.ProxyNodeIP = c.proxyNodeIP
	}
	if c.proxyPortHTTP > 0 {
		cfg.ProxyPortHTTP = c.proxyPortHTTP
	}
	if c.proxyScheme != "" {
		cfg.ProxyScheme = c.proxyScheme
	}
	if c.sandboxDomain != "" {
		cfg.SandboxDomain = c.sandboxDomain
	}
	if c.requestTimeout > 0 {
		cfg.RequestTimeout = c.requestTimeout
	}
	return cfg
}

func (c *CodeExecutor) resolveTLSConfig() *tls.Config {
	if c.tlsConfig != nil {
		return c.tlsConfig.Clone()
	}
	return buildTLSConfigFromEnv()
}

func newSDKHTTPClient(cfg csdk.Config, tlsCfg *tls.Config) *http.Client {
	if tlsCfg == nil && cfg.APIKey == "" {
		return nil
	}

	tr, ok := http.DefaultTransport.(*http.Transport)
	var clone *http.Transport
	if ok {
		clone = tr.Clone()
	} else {
		clone = &http.Transport{}
	}
	if tlsCfg != nil {
		clone.TLSClientConfig = tlsCfg
	}

	if cfg.ProxyNodeIP != "" {
		port := cfg.ProxyPortHTTP
		if port <= 0 {
			port = 80
		}
		domain := strings.ToLower(strings.TrimSpace(cfg.SandboxDomain))
		if domain == "" {
			domain = "cube.app"
		}
		target := net.JoinHostPort(cfg.ProxyNodeIP, strconv.Itoa(port))
		timeout := cfg.RequestTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		dialer := &net.Dialer{
			Timeout:   timeout,
			KeepAlive: 30 * time.Second,
		}
		origProxy := clone.Proxy
		clone.Proxy = func(req *http.Request) (*url.URL, error) {
			h := strings.ToLower(req.URL.Hostname())
			if h == domain || strings.HasSuffix(h, "."+domain) {
				return nil, nil
			}
			if origProxy != nil {
				return origProxy(req)
			}
			return nil, nil
		}
		clone.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err == nil {
				h := strings.ToLower(host)
				if h == domain || strings.HasSuffix(h, "."+domain) {
					return dialer.DialContext(ctx, network, target)
				}
			}
			return dialer.DialContext(ctx, network, addr)
		}
	}

	var rt http.RoundTripper = clone
	if cfg.APIKey != "" {
		apiURL := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
		if apiURL == "" {
			apiURL = "http://127.0.0.1:3000"
		}
		apiHost := ""
		if parsed, err := url.Parse(apiURL); err == nil {
			apiHost = strings.ToLower(parsed.Host)
		}
		if apiHost != "" {
			rt = &controlPlaneAPIKeyTransport{
				base:    clone,
				apiHost: apiHost,
				apiKey:  cfg.APIKey,
			}
		}
	}

	return &http.Client{Transport: rt}
}

// controlPlaneAPIKeyTransport adds X-API-Key on control-plane requests alongside
// the SDK's Authorization: Bearer header so that E2B-protocol endpoints
// (including official api.e2b.app) authenticate seamlessly.
type controlPlaneAPIKeyTransport struct {
	base    http.RoundTripper
	apiHost string
	apiKey  string
}

func (t *controlPlaneAPIKeyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.apiKey != "" && t.apiHost != "" && req.Header.Get("X-API-Key") == "" &&
		strings.EqualFold(req.URL.Host, t.apiHost) {
		clone := req.Clone(req.Context())
		clone.Header.Set("X-API-Key", t.apiKey)
		return t.base.RoundTrip(clone)
	}
	return t.base.RoundTrip(req)
}

func buildTLSConfigFromEnv() *tls.Config {
	certFile := os.Getenv("SSL_CERT_FILE")
	certDir := os.Getenv("SSL_CERT_DIR")
	if certFile == "" && certDir == "" {
		return nil
	}

	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}

	if certFile != "" {
		if pem, err := os.ReadFile(certFile); err == nil {
			if !pool.AppendCertsFromPEM(pem) {
				log.Debugf("cubesandbox: SSL_CERT_FILE=%q contained no valid PEM certificates", certFile)
			}
		} else {
			log.Debugf("cubesandbox: failed to read SSL_CERT_FILE=%q: %v", certFile, err)
		}
	}

	if certDir != "" {
		entries, err := os.ReadDir(certDir)
		if err != nil {
			log.Debugf("cubesandbox: failed to read SSL_CERT_DIR=%q: %v", certDir, err)
		} else {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				lower := strings.ToLower(e.Name())
				if !strings.HasSuffix(lower, ".pem") && !strings.HasSuffix(lower, ".crt") {
					continue
				}
				p := filepath.Join(certDir, e.Name())
				pem, err := os.ReadFile(p)
				if err != nil {
					log.Debugf("cubesandbox: failed to read cert %q: %v", p, err)
					continue
				}
				if !pool.AppendCertsFromPEM(pem) {
					log.Debugf("cubesandbox: cert file %q contained no valid PEM certificates", p)
				}
			}
		}
	}

	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

// SandboxID returns the ID of the active sandbox, or empty if closed or
// uninitialized.
func (c *CodeExecutor) SandboxID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sbx == nil {
		return ""
	}
	return c.sbx.SandboxID
}

// Sandbox returns the underlying CubeSandbox SDK Sandbox for advanced
// operations such as snapshots, rollback, fork, volumes, network policy
// updates, and MCP gateway access. Returns nil after Close.
func (c *CodeExecutor) Sandbox() *csdk.Sandbox {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sbx
}

// Client returns the underlying CubeSandbox SDK Client. Returns nil after
// Close.
func (c *CodeExecutor) Client() *csdk.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client
}

// CodeBlockDelimiter returns the fenced code block delimiter.
func (c *CodeExecutor) CodeBlockDelimiter() codeexecutor.CodeBlockDelimiter {
	return codeexecutor.CodeBlockDelimiter{Start: "```", End: "```"}
}

func (c *CodeExecutor) activeSandbox() (*csdk.Sandbox, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.sbx == nil {
		return nil, errors.New("cubesandbox: sandbox not initialized")
	}
	return c.sbx, nil
}

// ExecuteCode runs all code blocks sequentially via the sandbox code
// interpreter and aggregates their text outputs and rich media files.
func (c *CodeExecutor) ExecuteCode(
	ctx context.Context,
	input codeexecutor.CodeExecutionInput,
) (codeexecutor.CodeExecutionResult, error) {
	sbx, err := c.activeSandbox()
	if err != nil {
		return codeexecutor.CodeExecutionResult{}, err
	}

	var (
		out       strings.Builder
		outFiles  []codeexecutor.File
		fileIndex int
	)
	timeout := c.executionTimeout
	if timeout <= 0 {
		timeout = defaultExecutionTimeout
	}

	for i, block := range input.CodeBlocks {
		lang := pickLanguage(block.Language, c.defaultLanguage)
		exec, err := sbx.RunCode(ctx, block.Code, csdk.RunCodeOptions{
			Language: lang,
			Timeout:  timeout,
			OnStdout: func(m csdk.OutputMessage) {
				out.WriteString(m.Text)
			},
			OnStderr: func(m csdk.OutputMessage) {
				appendStderr(&out, m.Text)
			},
		})
		if err != nil {
			return codeexecutor.CodeExecutionResult{}, fmt.Errorf(
				"cubesandbox: execute block %d: %w", i, err,
			)
		}

		for _, r := range exec.Results {
			files, text := extractFromResult(r, i, &fileIndex)
			if text != "" {
				if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
					out.WriteString("\n")
				}
				out.WriteString(text)
			}
			outFiles = append(outFiles, files...)
		}

		if exec.Error != nil {
			if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
				out.WriteString("\n")
			}
			out.WriteString(fmt.Sprintf("[error] %s: %s\n",
				exec.Error.Name, exec.Error.Value))
			if len(exec.Error.Traceback) > 0 {
				tb := strings.Join(exec.Error.Traceback, "\n")
				out.WriteString(tb)
				if !strings.HasSuffix(tb, "\n") {
					out.WriteString("\n")
				}
			}
		}
	}

	return codeexecutor.CodeExecutionResult{
		Output:      out.String(),
		OutputFiles: outFiles,
	}, nil
}

func pickLanguage(lang, def string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "", "auto":
		if def == "" {
			return defaultLanguage
		}
		return def
	case "python", "py", "python3":
		return "python"
	case "javascript", "js", "node", "nodejs":
		return "javascript"
	case "typescript", "ts":
		return "typescript"
	case "bash", "sh", "shell":
		return "bash"
	case "r":
		return "r"
	case "java":
		return "java"
	default:
		return strings.TrimSpace(lang)
	}
}

func appendStderr(out *strings.Builder, line string) {
	if line == "" {
		return
	}
	trimmed := strings.TrimRight(line, "\n")
	nlSuffix := line[len(trimmed):]
	for i, seg := range strings.Split(trimmed, "\n") {
		if i > 0 {
			out.WriteString("\n")
		}
		out.WriteString("[stderr] ")
		out.WriteString(seg)
	}
	out.WriteString(nlSuffix)
}

func extractFromResult(
	r csdk.Result, blockIdx int, fileIdx *int,
) ([]codeexecutor.File, string) {
	var (
		files []codeexecutor.File
		text  strings.Builder
	)
	if r.Text != "" {
		text.WriteString(r.Text)
	}
	if r.HTML != "" {
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString(r.HTML)
	}
	if r.Markdown != "" {
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString(r.Markdown)
	}

	type binRep struct {
		ext, mime, payload string
		base64             bool
	}
	reps := []binRep{
		{".png", "image/png", r.PNG, true},
		{".jpeg", "image/jpeg", r.JPEG, true},
		{".pdf", "application/pdf", r.PDF, true},
		{".svg", "image/svg+xml", r.SVG, false},
		{".tex", "application/x-tex", r.Latex, false},
	}
	for _, rep := range reps {
		if rep.payload == "" {
			continue
		}
		name := fmt.Sprintf("result_%d_%d%s", blockIdx, *fileIdx, rep.ext)
		*fileIdx++
		f := codeexecutor.File{
			Name:     name,
			MIMEType: rep.mime,
		}
		if rep.base64 {
			if data, err := base64.StdEncoding.DecodeString(rep.payload); err == nil {
				f.Content = string(data)
				f.SizeBytes = int64(len(data))
			} else {
				f.Content = rep.payload
				f.SizeBytes = int64(len(rep.payload))
			}
		} else {
			f.Content = rep.payload
			f.SizeBytes = int64(len(rep.payload))
		}
		files = append(files, f)
	}
	return files, text.String()
}

func (c *CodeExecutor) ensureRuntime() *workspaceRuntime {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rt == nil {
		c.rt = newWorkspaceRuntime(c)
	}
	return c.rt
}

// Engine exposes the CubeSandbox-backed workspace runtime as a
// codeexecutor.Engine with SupportsCleanEnv enabled and interactive PTY
// support via codeexecutor.InteractiveProgramRunner.
func (c *CodeExecutor) Engine() codeexecutor.Engine {
	rt := c.ensureRuntime()
	return codeexecutor.NewEngineWithCapabilities(
		rt, rt, rt,
		codeexecutor.Capabilities{SupportsCleanEnv: true},
	)
}

// CreateWorkspace creates a per-execution workspace inside the sandbox.
func (c *CodeExecutor) CreateWorkspace(
	ctx context.Context, execID string, pol codeexecutor.WorkspacePolicy,
) (codeexecutor.Workspace, error) {
	return c.ensureRuntime().CreateWorkspace(ctx, execID, pol)
}

// Cleanup removes the workspace directory inside the sandbox.
func (c *CodeExecutor) Cleanup(
	ctx context.Context, ws codeexecutor.Workspace,
) error {
	return c.ensureRuntime().Cleanup(ctx, ws)
}

// PutFiles writes files into the sandbox workspace via envd.
func (c *CodeExecutor) PutFiles(
	ctx context.Context, ws codeexecutor.Workspace,
	files []codeexecutor.PutFile,
) error {
	return c.ensureRuntime().PutFiles(ctx, ws, files)
}

// StageDirectory copies a host directory into the sandbox workspace via envd.
func (c *CodeExecutor) StageDirectory(
	ctx context.Context, ws codeexecutor.Workspace,
	src, to string, opt codeexecutor.StageOptions,
) error {
	return c.ensureRuntime().StageDirectory(ctx, ws, src, to, opt)
}

// Collect reads files matching glob patterns from the sandbox workspace.
func (c *CodeExecutor) Collect(
	ctx context.Context, ws codeexecutor.Workspace, patterns []string,
) ([]codeexecutor.File, error) {
	return c.ensureRuntime().Collect(ctx, ws, patterns)
}

// StageInputs stages external inputs into the sandbox workspace.
func (c *CodeExecutor) StageInputs(
	ctx context.Context, ws codeexecutor.Workspace,
	specs []codeexecutor.InputSpec,
) error {
	return c.ensureRuntime().StageInputs(ctx, ws, specs)
}

// CollectOutputs applies a declarative output spec inside the sandbox.
func (c *CodeExecutor) CollectOutputs(
	ctx context.Context, ws codeexecutor.Workspace,
	spec codeexecutor.OutputSpec,
) (codeexecutor.OutputManifest, error) {
	return c.ensureRuntime().CollectOutputs(ctx, ws, spec)
}

// RunProgram executes a command inside the sandbox workspace via envd.
func (c *CodeExecutor) RunProgram(
	ctx context.Context, ws codeexecutor.Workspace,
	spec codeexecutor.RunProgramSpec,
) (codeexecutor.RunResult, error) {
	return c.ensureRuntime().RunProgram(ctx, ws, spec)
}

// StartProgram starts an interactive PTY program session inside the sandbox
// workspace via envd.
func (c *CodeExecutor) StartProgram(
	ctx context.Context, ws codeexecutor.Workspace,
	spec codeexecutor.InteractiveProgramSpec,
) (codeexecutor.ProgramSession, error) {
	return c.ensureRuntime().StartProgram(ctx, ws, spec)
}

// Pause suspends an executor-owned sandbox without destroying it. After a
// successful pause, the executor relinquishes ownership so that a subsequent
// Close does not kill the paused sandbox.
func (c *CodeExecutor) Pause(ctx context.Context) error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()

	c.mu.Lock()
	if c.closed || c.sbx == nil {
		c.mu.Unlock()
		return errors.New("cubesandbox: sandbox not initialized")
	}
	if !c.owned {
		c.mu.Unlock()
		return errors.New("cubesandbox: only owner may pause sandbox")
	}
	sbx := c.sbx
	c.mu.Unlock()

	if err := sbx.Pause(ctx, csdk.PauseOptions{}); err != nil {
		return err
	}
	c.mu.Lock()
	c.owned = false
	c.mu.Unlock()
	return nil
}

// Close releases the executor. When the executor owns the sandbox, Close kills
// the remote sandbox first (treating ErrSandboxNotFound as already gone) and
// then closes the SDK client's idle HTTP connections. If killing fails, Close
// returns the error and can be retried. Subsequent Close calls after a
// successful Close are no-ops.
func (c *CodeExecutor) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	sbx := c.sbx
	client := c.client
	owned := c.owned
	c.mu.Unlock()

	if owned && sbx != nil {
		killCtx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
		err := sbx.Kill(killCtx)
		cancel()
		if err != nil && !errors.Is(err, csdk.ErrSandboxNotFound) {
			return fmt.Errorf("cubesandbox: kill sandbox: %w", err)
		}
	}

	var closeErr error
	if client != nil {
		closeErr = client.Close()
	}

	c.mu.Lock()
	c.closed = true
	c.sbx = nil
	c.client = nil
	c.owned = false
	c.mu.Unlock()
	return closeErr
}
