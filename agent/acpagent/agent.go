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
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// ACPAgent adapts an external ACP agent process to agent.Agent.
type ACPAgent struct {
	config                       processConfig
	authMethodSelector           AuthMethodSelector
	terminalAuthHandler          TerminalAuthHandler
	sessions                     *acpSessionStore
	sessionWorkDirResolver       func(context.Context, session.Key) (SessionWorkspace, error)
	sessionAcquireTimeout        time.Duration
	eventChannelBufferSize       int
	promptInlineResourceMaxBytes int64
	launchFingerprint            string
	connections                  *connectionManager
	closeOnce                    sync.Once
	closeErr                     error
}

var _ agent.Agent = (*ACPAgent)(nil)

// New creates an ACP agent adapter without starting the external process.
func New(name string, opts ...Option) (*ACPAgent, error) {
	options := defaultOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.sessionAcquireTimeout <= 0 {
		return nil, errors.New("acpagent: session acquire timeout must be positive")
	}
	if options.promptInlineResourceMaxBytes < 0 {
		return nil, errors.New("acpagent: prompt inline resource max bytes must not be negative")
	}
	config := processConfig{
		Name:              name,
		Description:       options.description,
		Command:           options.command,
		Args:              options.args,
		Env:               options.env,
		WorkDirPrefix:     options.workDirPrefix,
		InitializeTimeout: options.initializeTimeout,
	}
	if err := config.validate(); err != nil {
		return nil, err
	}
	config = config.clone()
	launchFingerprint, err := computeLaunchFingerprint(config)
	if err != nil {
		return nil, fmt.Errorf("acpagent: compute launch fingerprint: %w", err)
	}
	debug(
		"acpagent: created agent",
		"agent", config.Name,
		"command", config.Command,
		"work_dir_prefix", config.WorkDirPrefix,
		"arg_count", len(config.Args),
		"env_count", len(config.Env),
		"initialize_timeout", config.InitializeTimeout,
		"session_acquire_timeout", options.sessionAcquireTimeout,
		"event_channel_buffer_size", options.eventChannelBufferSize,
		"prompt_inline_resource_max_bytes", options.promptInlineResourceMaxBytes,
		"terminal_auth", options.terminalAuthHandler != nil,
		"auth_selector", options.authMethodSelector != nil,
		"launch_fingerprint", launchFingerprint,
	)
	sessions := newACPSessionStore()
	return &ACPAgent{
		config:                       config,
		authMethodSelector:           options.authMethodSelector,
		terminalAuthHandler:          options.terminalAuthHandler,
		sessions:                     sessions,
		sessionWorkDirResolver:       options.sessionWorkDirResolver,
		sessionAcquireTimeout:        options.sessionAcquireTimeout,
		eventChannelBufferSize:       options.eventChannelBufferSize,
		promptInlineResourceMaxBytes: options.promptInlineResourceMaxBytes,
		launchFingerprint:            launchFingerprint,
		connections: newConnectionManager(
			config,
			options.stderr,
			sessions,
			options.authMethodSelector,
			options.terminalAuthHandler,
			options.metaProvider,
			options.metaObserver,
			options.extensionHandler,
		),
	}, nil
}

// Run implements agent.Agent.
//
// Validation, prompt-content preparation, and session acquisition errors are
// returned synchronously with a nil event channel. Events returned after the
// prompt starts use a per-run buffered delivery channel. A consumer that stops
// draining may lose partial events; terminal delivery is attempted separately
// before the channel is closed.
func (a *ACPAgent) Run(
	ctx context.Context,
	invocation *agent.Invocation,
) (<-chan *event.Event, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if invocation == nil {
		err := errors.New("acpagent: invocation is nil")
		warnContext(ctx, "acpagent: invalid invocation", "error", err)
		return nil, err
	}
	a.setupInvocation(invocation)
	ctx, telemetry := newACPInvokeTelemetry(
		ctx,
		invocation,
		a.config.Description,
	)
	fields := invocationLogFields(invocation)
	fields = append(fields, "content_parts", len(invocation.Message.ContentParts))
	debugContext(ctx, "acpagent: starting invocation", fields...)
	if err := validatePromptMessage(invocation.Message); err != nil {
		fields = append(fields, "error", err)
		warnContext(ctx, "acpagent: failed to build prompt", fields...)
		telemetry.finish(err)
		return nil, err
	}
	session, err := a.acquireSession(ctx, invocation)
	if err != nil {
		telemetry.finish(err)
		return nil, err
	}
	content, err := promptContentFromMessage(
		ctx,
		invocation.Message,
		session.process.agentDescriptor.agentCapabilities.PromptCapabilities,
		a.promptInlineResourceMaxBytes,
	)
	if err != nil {
		fields = append(fields, "error", err)
		warnContext(ctx, "acpagent: failed to build prompt", fields...)
		telemetry.finish(err)
		return nil, err
	}
	runCtx := agent.CloneContext(ctx)
	bufferSize := a.eventChannelBufferSize
	if override := agent.GetEventChannelBufferSize(invocation); override > 0 {
		bufferSize = override
	}
	out := make(chan *event.Event, bufferSize)
	delivery := newPromptDelivery(
		a,
		runCtx,
		invocation,
		session,
		out,
		telemetry,
	)
	go func() {
		a.runPrompt(runCtx, invocation, session, content, delivery)
	}()
	return out, nil
}

func (a *ACPAgent) setupInvocation(invocation *agent.Invocation) {
	invocation.Agent = a
	invocation.AgentName = a.config.Name
}

// Tools implements agent.Agent.
func (*ACPAgent) Tools() []tool.Tool {
	return nil
}

// Info implements agent.Agent.
func (a *ACPAgent) Info() agent.Info {
	return agent.Info{
		Name:        a.config.Name,
		Description: a.config.Description,
	}
}

// SubAgents implements agent.Agent.
func (*ACPAgent) SubAgents() []agent.Agent {
	return nil
}

// FindSubAgent implements agent.Agent.
func (*ACPAgent) FindSubAgent(string) agent.Agent {
	return nil
}

// Close stops the shared ACP process, including a process being retired.
//
// Close waits for process exit and local Session cleanup. It returns an error
// wrapping context.DeadlineExceeded if shutdown exceeds its bounded wait;
// the agent remains closed even when process exit cannot be confirmed.
// Close is safe to call repeatedly and from multiple goroutines.
func (a *ACPAgent) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		debug("acpagent: closing agent", "agent", a.config.Name)
		a.closeErr = a.connections.close()
	})
	return a.closeErr
}
