//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package floo provides a CodeExecutor implementation for Floo Sandboxes.
//
// Floo runs isolated code-execution sandboxes through its API. The wire
// protocol used here mirrors Floo's own floo-sandbox Python SDK (version
// 0.2.0): each call is a POST to /v1/sandbox/<call> on the Floo API with an
// Authorization: Bearer header, a Floo-Sandbox-Wire: 1 header, and a body
// holding one line of JSON (the call arguments) followed by any payload
// bytes the call carries. Answers have the same shape.
package floo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
	"trpc.group/trpc-go/trpc-agent-go/log"
)

const (
	// DefaultAPIURL is the base URL of the Floo API.
	DefaultAPIURL = "https://api.getfloo.com"
	// DefaultAppName is the Floo app that owns sandboxes created by New
	// when WithAppName is not supplied.
	DefaultAppName = "trpc-agent-go"
	// wireVersion is the sandbox wire version spoken by this client. It
	// matches the floo-sandbox Python SDK's WIRE_VERSION.
	wireVersion = "1"
	// imageWaitSeconds is how long one image call waits for the image
	// build before the caller asks again, as in the Python SDK.
	imageWaitSeconds = 20
)

// defaultDockerfile builds the default sandbox image: Debian with Python,
// a compiler, pip, wheel and uv. It mirrors Image.debian_slim in the
// floo-sandbox Python SDK for Python 3.12.
const defaultDockerfile = "FROM python:3.12-slim-trixie\n" +
	"RUN apt-get update\n" +
	"RUN apt-get install -y gcc gfortran build-essential\n" +
	"RUN pip install --upgrade pip wheel uv\n" +
	"RUN echo 'debconf debconf/frontend select Noninteractive' | debconf-set-selections\n"

// Option configures a CodeExecutor.
type Option func(*CodeExecutor)

// WithAPIKey sets the Floo API key. When empty, the FLOO_KEY environment
// variable is used, falling back to FLOO_API_KEY (the name the floo-sandbox
// Python SDK reads).
func WithAPIKey(apiKey string) Option {
	return func(c *CodeExecutor) { c.apiKey = apiKey }
}

// WithAPIURL overrides the base URL of the Floo API. When empty, the
// FLOO_API_URL environment variable is used, falling back to DefaultAPIURL.
func WithAPIURL(apiURL string) Option {
	return func(c *CodeExecutor) { c.apiURL = apiURL }
}

// WithOrgID sets the Floo org the calls act in, sent as the X-Floo-Org-Id
// header. When empty, the FLOO_ORG_ID environment variable is used; with
// neither, Floo picks the org for the API key.
func WithOrgID(orgID string) Option {
	return func(c *CodeExecutor) { c.orgID = orgID }
}

// WithAppName sets the name of the Floo app that owns the sandbox. The app
// is looked up, and created when missing, at construction.
func WithAppName(name string) Option {
	return func(c *CodeExecutor) { c.appName = name }
}

// WithDockerfile sets the Dockerfile text the sandbox image is built from.
// When empty, a default Debian image with Python 3.12 is used.
func WithDockerfile(dockerfile string) Option {
	return func(c *CodeExecutor) { c.dockerfile = dockerfile }
}

// WithSandboxTimeout sets the wall-clock lifetime of the sandbox in
// seconds. Zero uses the default of 300 seconds.
func WithSandboxTimeout(timeout time.Duration) Option {
	return func(c *CodeExecutor) { c.sandboxTimeout = timeout }
}

// WithEnvVars sets environment variables injected into the sandbox at
// creation. Every command run in the sandbox sees them.
func WithEnvVars(vars map[string]string) Option {
	return func(c *CodeExecutor) { c.envVars = vars }
}

// WithHTTPClient overrides the underlying HTTP client.
func WithHTTPClient(h *http.Client) Option {
	return func(c *CodeExecutor) { c.httpClient = h }
}

// WithSandboxID connects to an existing sandbox instead of creating one.
// The connected sandbox is not owned by the executor, and Close does not
// terminate it.
func WithSandboxID(sandboxID string) Option {
	return func(c *CodeExecutor) { c.sandboxID = sandboxID }
}

// CodeExecutor executes code inside a Floo Sandbox.
type CodeExecutor struct {
	mu sync.Mutex

	apiKey         string
	apiURL         string
	orgID          string
	appName        string
	dockerfile     string
	sandboxTimeout time.Duration
	envVars        map[string]string
	httpClient     *http.Client

	sandboxID string
	// owned reports whether this executor created the sandbox and so
	// terminates it on Close.
	owned  bool
	closed bool
}

// New creates a new CodeExecutor. When WithSandboxID is supplied it
// connects to an existing sandbox; otherwise a new sandbox is created in
// the configured Floo app, building its image first when needed.
func New(opts ...Option) (*CodeExecutor, error) {
	return NewWithContext(context.Background(), opts...)
}

// NewWithContext is like New but accepts a context used for sandbox setup.
func NewWithContext(ctx context.Context, opts ...Option) (*CodeExecutor, error) {
	c := &CodeExecutor{
		appName:        DefaultAppName,
		dockerfile:     defaultDockerfile,
		sandboxTimeout: 300 * time.Second,
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.apiKey == "" {
		c.apiKey = os.Getenv("FLOO_KEY")
	}
	if c.apiKey == "" {
		c.apiKey = os.Getenv("FLOO_API_KEY")
	}
	if c.apiKey == "" {
		return nil, fmt.Errorf("floo: no API key: set FLOO_KEY or use WithAPIKey")
	}
	if c.apiURL == "" {
		c.apiURL = os.Getenv("FLOO_API_URL")
	}
	if c.apiURL == "" {
		c.apiURL = DefaultAPIURL
	}
	c.apiURL = strings.TrimRight(c.apiURL, "/")
	if c.orgID == "" {
		c.orgID = os.Getenv("FLOO_ORG_ID")
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{}
	}
	c.envVars = cloneStringMap(c.envVars)

	if c.sandboxID != "" {
		c.owned = false
		return c, nil
	}

	appID, err := c.lookupApp(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.buildImage(ctx); err != nil {
		return nil, err
	}
	id, err := c.createSandbox(ctx, appID)
	if err != nil {
		return nil, err
	}
	c.sandboxID = id
	c.owned = true
	log.Debugf("floo sandbox ready: id=%s", id)
	return c, nil
}

// SandboxID returns the ID of the sandbox this executor uses. It is empty
// after Close has terminated an owned sandbox.
func (c *CodeExecutor) SandboxID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sandboxID
}

// CodeBlockDelimiter returns the fenced code delimiter.
func (c *CodeExecutor) CodeBlockDelimiter() codeexecutor.CodeBlockDelimiter {
	return codeexecutor.CodeBlockDelimiter{Start: "```", End: "```"}
}

// ExecuteCode executes all code blocks sequentially in the sandbox and
// aggregates their output. Python and Bash blocks are supported, matching
// the languages the default sandbox image provides; any other language is
// reported in the aggregated output, as the container executor does.
// Stderr lines are prefixed with "[stderr] " so callers can tell them
// apart from stdout.
func (c *CodeExecutor) ExecuteCode(
	ctx context.Context, input codeexecutor.CodeExecutionInput,
) (codeexecutor.CodeExecutionResult, error) {
	c.mu.Lock()
	sandboxID := c.sandboxID
	c.mu.Unlock()
	if sandboxID == "" {
		return codeexecutor.CodeExecutionResult{}, fmt.Errorf("floo: sandbox not initialized")
	}

	var out strings.Builder
	for i, block := range input.CodeBlocks {
		args, err := commandFor(block)
		if err != nil {
			if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
				out.WriteString("\n")
			}
			out.WriteString(err.Error() + "\n")
			continue
		}
		stdout, stderr, err := c.run(ctx, sandboxID, args)
		if err != nil {
			return codeexecutor.CodeExecutionResult{}, fmt.Errorf(
				"floo: execute block %d: %w", i, err,
			)
		}
		out.WriteString(stdout)
		appendStderr(&out, stderr)
	}
	return codeexecutor.CodeExecutionResult{Output: out.String()}, nil
}

// commandFor maps a code block to the sandbox command that runs it.
func commandFor(block codeexecutor.CodeBlock) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(block.Language)) {
	case "", "python", "py", "python3":
		return []string{"python3", "-c", block.Code}, nil
	case "bash", "sh", "shell":
		return []string{"/bin/bash", "-c", block.Code}, nil
	default:
		return nil, fmt.Errorf("unsupported language: %s", block.Language)
	}
}

// appendStderr writes stderr to the output buffer, prefixing each line so
// users can distinguish stderr from stdout.
func appendStderr(out *strings.Builder, stderr string) {
	if stderr == "" {
		return
	}
	trimmed := strings.TrimRight(stderr, "\n")
	nlSuffix := stderr[len(trimmed):]
	for i, seg := range strings.Split(trimmed, "\n") {
		if i > 0 || (out.Len() > 0 && !strings.HasSuffix(out.String(), "\n")) {
			out.WriteString("\n")
		}
		out.WriteString("[stderr] ")
		out.WriteString(seg)
	}
	out.WriteString(nlSuffix)
}

// Close releases the executor. When this executor owns the sandbox, Close
// terminates it. A sandbox connected with WithSandboxID is left running.
// A Close after a successful Close is a no-op.
func (c *CodeExecutor) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	sandboxID, owned := c.sandboxID, c.owned
	c.sandboxID = ""
	c.mu.Unlock()
	if sandboxID == "" || !owned {
		return nil
	}
	_, _, err := c.call(context.Background(), "terminate",
		map[string]any{"sandbox_id": sandboxID}, nil)
	if err != nil {
		return fmt.Errorf("floo: terminate sandbox: %w", err)
	}
	return nil
}

// lookupApp returns the ID of the configured Floo app, creating it when
// missing.
func (c *CodeExecutor) lookupApp(ctx context.Context) (string, error) {
	fields, _, err := c.call(ctx, "app", map[string]any{
		"name":              c.appName,
		"create_if_missing": true,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("floo: look up app: %w", err)
	}
	id, _ := fields["app_id"].(string)
	if id == "" {
		return "", fmt.Errorf("floo: look up app: answer has no app_id")
	}
	return id, nil
}

// buildImage asks Floo to build the sandbox image until it reports the
// image as built. The first build can take minutes, so no single call
// waits for the whole build, as in the Python SDK.
func (c *CodeExecutor) buildImage(ctx context.Context) error {
	for {
		fields, _, err := c.call(ctx, "image", map[string]any{
			"dockerfile": c.dockerfile,
			"seconds":    imageWaitSeconds,
		}, nil)
		if err != nil {
			return fmt.Errorf("floo: build image: %w", err)
		}
		if built, _ := fields["built"].(bool); built {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("floo: build image: %w", err)
		}
	}
}

// createSandbox creates a sandbox in the app and returns its ID.
func (c *CodeExecutor) createSandbox(ctx context.Context, appID string) (string, error) {
	args := map[string]any{
		"app_id":     appID,
		"timeout":    c.sandboxTimeout.Seconds(),
		"dockerfile": c.dockerfile,
	}
	if len(c.envVars) > 0 {
		env := make(map[string]any, len(c.envVars))
		for k, v := range c.envVars {
			env[k] = v
		}
		args["env"] = env
	}
	fields, _, err := c.call(ctx, "create", args, nil)
	if err != nil {
		return "", fmt.Errorf("floo: create sandbox: %w", err)
	}
	id, _ := fields["sandbox_id"].(string)
	if id == "" {
		return "", fmt.Errorf("floo: create sandbox: answer has no sandbox_id")
	}
	return id, nil
}

// run starts one command in the sandbox and returns its stdout and stderr.
// A short command comes back whole in the answer that started it; a longer
// one is followed through output calls until it ends.
func (c *CodeExecutor) run(
	ctx context.Context, sandboxID string, args []string,
) (string, string, error) {
	fields, payload, err := c.call(ctx, "run", map[string]any{
		"sandbox_id": sandboxID,
		"args":       args,
		"workdir":    nil,
		"env":        map[string]any{},
		"timeout":    nil,
	}, nil)
	if err != nil {
		return "", "", err
	}
	processID, _ := fields["process_id"].(string)
	var stdout, stderr strings.Builder
	taken, err := collectChunks(fields, payload, &stdout, &stderr)
	if err != nil {
		return "", "", err
	}
	for {
		ended, _ := fields["ended"].(bool)
		if ended {
			return resultOf(fields, &stdout, &stderr)
		}
		if processID == "" {
			return "", "", fmt.Errorf("floo: run: answer has no process_id")
		}
		fields, payload, err = c.call(ctx, "output", map[string]any{
			"sandbox_id": sandboxID,
			"process_id": processID,
			"after":      taken,
			"seconds":    imageWaitSeconds,
		}, nil)
		if err != nil {
			return "", "", err
		}
		n, err := collectChunks(fields, payload, &stdout, &stderr)
		if err != nil {
			return "", "", err
		}
		taken += n
	}
}

// resultOf applies a finished run answer's exit state to the collected
// output and returns it. A non-zero exit code and a timeout are surfaced
// in the output, matching how the e2b executor surfaces execution errors.
func resultOf(
	fields map[string]any, stdout, stderr *strings.Builder,
) (string, string, error) {
	if timedOut, _ := fields["timed_out"].(bool); timedOut {
		return "", "", fmt.Errorf("floo: command timed out")
	}
	if code, ok := fields["returncode"].(float64); ok && code != 0 {
		fmt.Fprintf(stderr, "[error] command exited with code %d\n", int(code))
	}
	return stdout.String(), stderr.String(), nil
}

// collectChunks appends the output chunks an answer carries to stdout and
// stderr and returns how many chunks it carried. Each chunk is named in
// the answer's "chunks" list as [descriptor, size], where descriptor 1 is
// stdout and 2 is stderr, and the chunks' bytes follow the JSON line of
// the answer in order.
func collectChunks(
	fields map[string]any, payload []byte, stdout, stderr *strings.Builder,
) (int, error) {
	raw, _ := fields["chunks"].([]any)
	start := 0
	for _, item := range raw {
		pair, _ := item.([]any)
		if len(pair) != 2 {
			return 0, fmt.Errorf("floo: malformed output chunk %v", item)
		}
		descriptor, _ := pair[0].(float64)
		size, _ := pair[1].(float64)
		end := start + int(size)
		if end > len(payload) {
			return 0, fmt.Errorf("floo: output chunk overruns answer payload")
		}
		switch int(descriptor) {
		case 1:
			stdout.Write(payload[start:end])
		case 2:
			stderr.Write(payload[start:end])
		default:
			return 0, fmt.Errorf("floo: unknown output descriptor %v", pair[0])
		}
		start = end
	}
	return len(raw), nil
}

// call makes one sandbox wire call and returns its answer fields and
// payload bytes. An answer carrying an "error" field is returned as the
// error the service raised.
func (c *CodeExecutor) call(
	ctx context.Context, name string, args map[string]any, payload []byte,
) (map[string]any, []byte, error) {
	head, err := json.Marshal(args)
	if err != nil {
		return nil, nil, fmt.Errorf("floo: encode %s call: %w", name, err)
	}
	body := make([]byte, 0, len(head)+1+len(payload))
	body = append(body, head...)
	body = append(body, '\n')
	body = append(body, payload...)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.apiURL+"/v1/sandbox/"+name, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("floo: build %s request: %w", name, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "floo-sandbox")
	req.Header.Set("Floo-Sandbox-Wire", wireVersion)
	if c.orgID != "" {
		req.Header.Set("X-Floo-Org-Id", c.orgID)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("floo: %s call: %w", name, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("floo: read %s answer: %w", name, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("floo: %s call: floo answered %s: %s",
			name, resp.Status, strings.TrimSpace(string(raw)))
	}
	line, data := raw, []byte(nil)
	if i := bytes.IndexByte(raw, '\n'); i >= 0 {
		line, data = raw[:i], raw[i+1:]
	}
	var fields map[string]any
	if err := json.Unmarshal(line, &fields); err != nil {
		return nil, nil, fmt.Errorf("floo: decode %s answer: %w", name, err)
	}
	if raised, ok := fields["error"].(map[string]any); ok {
		return nil, nil, fmt.Errorf("floo: %s call: %s: %s",
			name, raised["raised"], raised["message"])
	}
	return fields, data, nil
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
