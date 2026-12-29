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
	"io"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

// Option configures an ACPAgent.
type Option func(*options)

const (
	defaultInitializeTimeout            = time.Minute
	defaultSessionAcquireTimeout        = 5 * time.Minute
	defaultEventChannelBufferSize       = 256
	defaultPromptInlineResourceMaxBytes = int64(1 << 20)
)

type options struct {
	description                  string
	command                      string
	args                         []string
	env                          []string
	workDirPrefix                string
	sessionWorkDirResolver       func(context.Context, session.Key) (SessionWorkspace, error)
	initializeTimeout            time.Duration
	sessionAcquireTimeout        time.Duration
	eventChannelBufferSize       int
	promptInlineResourceMaxBytes int64
	authMethodSelector           AuthMethodSelector
	terminalAuthHandler          TerminalAuthHandler
	metaProvider                 MetaProvider
	metaObserver                 MetaObserver
	extensionHandler             ExtensionMethodHandler
	stderr                       io.Writer
}

var defaultOptions = options{
	stderr:                       platformStderrWriter{},
	initializeTimeout:            defaultInitializeTimeout,
	sessionAcquireTimeout:        defaultSessionAcquireTimeout,
	eventChannelBufferSize:       defaultEventChannelBufferSize,
	promptInlineResourceMaxBytes: defaultPromptInlineResourceMaxBytes,
}

// WithDescription sets the agent description reported to the framework.
func WithDescription(description string) Option {
	return func(options *options) {
		options.description = description
	}
}

// WithCommand sets the ACP agent executable.
func WithCommand(command string) Option {
	return func(options *options) {
		options.command = command
	}
}

// WithArgs appends arguments passed to the ACP agent executable.
func WithArgs(args ...string) Option {
	return func(options *options) {
		options.args = append(options.args, args...)
	}
}

// WithEnv appends process environment entries in KEY=VALUE form.
func WithEnv(env ...string) Option {
	return func(options *options) {
		options.env = append(options.env, env...)
	}
}

// WithWorkDirPrefix sets the required absolute parent directory for workspaces.
// The shared ACP process starts in this directory. By default, the framework
// creates a stable child directory for each (AppName, UserID) Scope and uses it
// as cwd for session/new, session/load, and session/resume. Sessions in the same
// Scope share the child directory and may execute concurrently. Closing the
// agent or a Session preserves these directories.
// The prefix is created on demand by the default workspace resolver. A custom
// resolver must ensure it exists before the shared process starts. Caller
// authentication and Session authorization remain the application's responsibility.
func WithWorkDirPrefix(workDirPrefix string) Option {
	return func(options *options) {
		options.workDirPrefix = workDirPrefix
	}
}

// WithSessionWorkDirResolver sets the resolver for each Session's workspace.
//
// The resolver receives the complete framework Session key and the caller's
// context. It must authorize access and prepare or reopen the workspace,
// including checking directory availability, permissions, and symbolic links.
// It can be called concurrently, including for the same key, and must honor
// context cancellation. It runs for every acquisition caller and again after
// obtaining the Session's prompt gate, so authorization must not be cached
// indefinitely. Workspace initialization may be deduplicated by the resolver;
// prompts are serialized only within a Session.
//
// The result must have a nonempty stable ID and an absolute WorkDir. Errors and
// binding conflicts reject the call without falling back to the prefix directory
// or the default resolver. Persisted ACP bindings without workspace metadata
// are rejected. A nil resolver uses the framework's default Scope directories
// under WithWorkDirPrefix; binding validation and persistence always apply.
// The process working directory, environment, and authentication remain shared.
func WithSessionWorkDirResolver(
	resolver func(context.Context, session.Key) (SessionWorkspace, error),
) Option {
	return func(options *options) {
		options.sessionWorkDirResolver = resolver
	}
}

// WithInitializeTimeout sets the maximum duration for process initialization.
//
// The timeout applies to the ACP initialize request and its metadata providers.
// A non-positive timeout is rejected during construction.
func WithInitializeTimeout(timeout time.Duration) Option {
	return func(options *options) {
		options.initializeTimeout = timeout
	}
}

// WithSessionAcquireTimeout bounds one shared ACP session acquisition attempt.
//
// It does not control how long an individual caller waits; caller contexts
// remain independent. The timeout includes session/new, session/load,
// session/resume, required authentication, callbacks, and persistence. If an
// ACP RPC still blocks after a short cancellation grace, the shared process is
// retired to release transport writes, affecting its other sessions too.
// Storage operations and session metadata callbacks do not trigger that
// retirement. They must honor their contexts to stop promptly. If persistence
// and binding publication succeed after the deadline, the caller receives a
// timeout but the binding is retained for subsequent requests.
// A non-positive timeout is rejected during construction.
func WithSessionAcquireTimeout(timeout time.Duration) Option {
	return func(options *options) {
		options.sessionAcquireTimeout = timeout
	}
}

// WithEventChannelBufferSize sets the default buffer size for event channels
// returned by Run.
//
// A negative size uses the default. Per-run agent.WithEventChannelBufferSize
// values greater than zero override this setting.
func WithEventChannelBufferSize(size int) Option {
	return func(options *options) {
		if size < 0 {
			size = defaultEventChannelBufferSize
		}
		options.eventChannelBufferSize = size
	}
}

// WithPromptInlineResourceMaxBytes sets the maximum raw byte size of an inline
// file resource sent as an ACP embedded resource.
//
// A zero value disables inline file resources. A negative value is rejected
// during construction. URL-backed files are sent as resource links and do not
// count toward this limit.
func WithPromptInlineResourceMaxBytes(maxBytes int64) Option {
	return func(options *options) {
		options.promptInlineResourceMaxBytes = maxBytes
	}
}

// WithAuthMethodSelector sets the process-scoped authentication method selector.
//
// A nil selector leaves auth_required errors available to the caller as
// AuthRequiredError without attempting authentication. The selector is shared
// by all sessions in one ACP process and must not vary by session or invocation.
func WithAuthMethodSelector(selector AuthMethodSelector) Option {
	return func(options *options) {
		options.authMethodSelector = selector
	}
}

// WithAuthMethodSelectorFunc adapts fn into an authentication method selector.
func WithAuthMethodSelectorFunc(selector AuthMethodSelectorFunc) Option {
	return func(options *options) {
		if selector == nil {
			options.authMethodSelector = nil
			return
		}
		options.authMethodSelector = selector
	}
}

// WithTerminalAuthHandler sets the handler for terminal authentication.
//
// The handler owns the interactive terminal or application UI used for login.
// A non-nil handler advertises terminal authentication support and is called
// when a terminal method is selected. Returning nil retries the interrupted
// session operation.
// A nil handler disables terminal authentication capability advertisement.
func WithTerminalAuthHandler(handler TerminalAuthHandler) Option {
	return func(options *options) {
		options.terminalAuthHandler = handler
	}
}

// WithMetaProvider sets the provider used to attach metadata to outbound ACP
// requests and responses.
//
// The provider is called immediately before each applicable ACP message is
// sent, including authenticate. For authenticate, AuthSelection.Meta overrides
// provider metadata on top-level key conflicts. A nil provider leaves all
// framework-defined metadata unchanged.
//
// For callbacks associated with an active prompt turn, ctx carries the
// invocation context and is canceled when either the invocation or the inbound
// ACP request ends.
//
// Initialization metadata applies once per process connection. Use separate
// ACPAgent instances when different business identities require different
// initialization capabilities or gateway authentication.
func WithMetaProvider(provider MetaProvider) Option {
	return func(options *options) {
		options.metaProvider = provider
	}
}

// WithMetaProviderFunc adapts fn into a metadata provider.
func WithMetaProviderFunc(provider MetaProviderFunc) Option {
	return func(options *options) {
		if provider == nil {
			options.metaProvider = nil
			return
		}
		options.metaProvider = provider
	}
}

// WithMetaObserver sets the observer for metadata returned by the ACP agent.
//
// Observation is best effort and cannot change the protocol response. A nil
// observer disables metadata observation.
//
// For callbacks associated with an active prompt turn, ctx carries the
// invocation context and is canceled when either the invocation or the inbound
// ACP message ends.
func WithMetaObserver(observer MetaObserver) Option {
	return func(options *options) {
		options.metaObserver = observer
	}
}

// WithMetaObserverFunc adapts fn into a metadata observer.
func WithMetaObserverFunc(observer MetaObserverFunc) Option {
	return func(options *options) {
		if observer == nil {
			options.metaObserver = nil
			return
		}
		options.metaObserver = observer
	}
}

// WithStderrWriter sets the destination for the ACP agent's standard error.
//
// By default, standard error is written line by line to the framework log at
// info level. A non-nil writer replaces that default and receives the raw
// process output. A nil writer disables standard error forwarding.
//
// The framework does not close or flush the writer. The writer may be called
// from an internal goroutine while the process is running and should not block
// indefinitely.
func WithStderrWriter(writer io.Writer) Option {
	return func(options *options) {
		options.stderr = writer
	}
}

// WithExtensionMethodHandler sets the handler for inbound ACP extension
// methods.
//
// A nil handler responds to extension requests with MethodNotFound and ignores
// extension notifications. The handler may be called concurrently.
func WithExtensionMethodHandler(handler ExtensionMethodHandler) Option {
	return func(options *options) {
		options.extensionHandler = handler
	}
}

// WithExtensionMethodHandlerFunc adapts fn into an ExtensionMethodHandler.
//
// A nil fn disables extension method handling.
func WithExtensionMethodHandlerFunc(handler ExtensionMethodHandlerFunc) Option {
	return func(options *options) {
		if handler == nil {
			options.extensionHandler = nil
			return
		}
		options.extensionHandler = handler
	}
}
