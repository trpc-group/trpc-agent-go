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
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
)

type terminalAuthHandlerFunc func(context.Context, TerminalAuthRequest) error

func (f terminalAuthHandlerFunc) RunTerminalAuth(
	ctx context.Context,
	request TerminalAuthRequest,
) error {
	return f(ctx, request)
}

func TestNewValidatesOptions(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	tests := []struct {
		name      string
		agentName string
		options   []Option
		want      string
	}{
		{
			name:      "empty name",
			agentName: " ",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
			},
			want: "name is required",
		},
		{
			name: "empty command",
			options: []Option{
				WithWorkDirPrefix(workDir),
			},
			want: "command is required",
		},
		{
			name: "empty work directory prefix",
			options: []Option{
				WithCommand("agent"),
			},
			want: "work directory prefix is required",
		},
		{
			name: "command with NUL",
			options: []Option{
				WithCommand("agent\x00"),
				WithWorkDirPrefix(workDir),
			},
			want: "command contains a NUL byte",
		},
		{
			name: "arg with NUL",
			options: []Option{
				WithCommand("agent"),
				WithArgs("--safe", "bad\x00arg"),
				WithWorkDirPrefix(workDir),
			},
			want: "arg 1 contains a NUL byte",
		},
		{
			name: "relative work directory prefix",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(filepath.Join(".", "relative")),
			},
			want: "work directory prefix must be absolute",
		},
		{
			name: "work directory prefix with NUL",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir + "\x00"),
			},
			want: "work directory prefix contains a NUL byte",
		},
		{
			name: "zero initialize timeout",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithInitializeTimeout(0),
			},
			want: "initialize timeout must be positive",
		},
		{
			name: "negative initialize timeout",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithInitializeTimeout(-time.Second),
			},
			want: "initialize timeout must be positive",
		},
		{
			name: "zero session acquire timeout",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithSessionAcquireTimeout(0),
			},
			want: "session acquire timeout must be positive",
		},
		{
			name: "negative session acquire timeout",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithSessionAcquireTimeout(-time.Second),
			},
			want: "session acquire timeout must be positive",
		},
		{
			name: "negative prompt inline resource max bytes",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithPromptInlineResourceMaxBytes(-1),
			},
			want: "prompt inline resource max bytes must not be negative",
		},
		{
			name: "env without equals",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithEnv("INVALID"),
			},
			want: "must use KEY=VALUE",
		},
		{
			name: "env with empty key",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithEnv("=value"),
			},
			want: "empty key",
		},
		{
			name: "env with NUL",
			options: []Option{
				WithCommand("agent"),
				WithWorkDirPrefix(workDir),
				WithEnv("KEY=value\x00"),
			},
			want: "NUL byte",
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			agentName := test.agentName
			if agentName == "" {
				agentName = "acp-test"
			}
			options := append(
				[]Option{WithTerminalAuthHandler(noopTerminalAuth)},
				test.options...,
			)
			_, err := New(agentName, options...)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestNewAllowsMissingTerminalAuthHandler(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	acpAgent, err := New(name, options...)
	require.NoError(t, err)
	require.Nil(t, acpAgent.terminalAuthHandler)
	require.NoError(t, acpAgent.Close())

	options = append(options, WithTerminalAuthHandler(nil))
	acpAgent, err = New(name, options...)
	require.NoError(t, err)
	require.Nil(t, acpAgent.terminalAuthHandler)
	require.NoError(t, acpAgent.Close())
}

func TestNewDoesNotStartProcessAndCopiesSlices(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	args := []string{"--mode", "test"}
	env := []string{"ACP_TEST=1"}
	options = append(
		options,
		WithDescription("test agent"),
		WithArgs(args...),
		WithEnv(env...),
		WithInitializeTimeout(2*time.Second),
		WithTerminalAuthHandler(noopTerminalAuth),
		WithStderrWriter(nil),
	)
	acpAgent, err := New(
		name,
		options...,
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, acpAgent.Close())
	}()

	args[0] = "mutated"
	env[0] = "ACP_TEST=mutated"
	require.Equal(t, []string{"--mode", "test"}, acpAgent.config.Args)
	require.Equal(t, []string{"ACP_TEST=1"}, acpAgent.config.Env)
	require.Equal(t, 2*time.Second, acpAgent.config.InitializeTimeout)
	require.Equal(t, testConnectionSnapshot{
		state: lifecycleStopped,
	}, snapshotConnectionManager(acpAgent.connections))
	require.Equal(t, agent.Info{
		Name:        name,
		Description: "test agent",
	}, acpAgent.Info())
	require.Nil(t, acpAgent.Tools())
	require.Nil(t, acpAgent.SubAgents())
	require.Nil(t, acpAgent.FindSubAgent("missing"))
}

func TestNewUsesDefaultInitializeTimeout(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	acpAgent, err := New(name, options...)
	require.NoError(t, err)
	require.Equal(t, defaultInitializeTimeout, acpAgent.config.InitializeTimeout)
	require.NoError(t, acpAgent.Close())
}

func TestNewUsesDefaultSessionAcquireTimeout(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	acpAgent, err := New(name, options...)
	require.NoError(t, err)
	require.Equal(t, defaultSessionAcquireTimeout, acpAgent.sessionAcquireTimeout)
	require.NoError(t, acpAgent.Close())
}

func TestNewPromptInlineResourceMaxBytes(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	acpAgent, err := New(name, options...)
	require.NoError(t, err)
	require.Equal(
		t,
		defaultPromptInlineResourceMaxBytes,
		acpAgent.promptInlineResourceMaxBytes,
	)
	require.NoError(t, acpAgent.Close())

	acpAgent, err = New(
		name,
		append(options, WithPromptInlineResourceMaxBytes(2048))...,
	)
	require.NoError(t, err)
	require.EqualValues(t, 2048, acpAgent.promptInlineResourceMaxBytes)
	require.NoError(t, acpAgent.Close())

	acpAgent, err = New(
		name,
		append(options, WithPromptInlineResourceMaxBytes(0))...,
	)
	require.NoError(t, err)
	require.Zero(t, acpAgent.promptInlineResourceMaxBytes)
	require.NoError(t, acpAgent.Close())
}

func TestNewEventChannelBufferSize(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	acpAgent, err := New(
		name,
		append(options, WithEventChannelBufferSize(8))...,
	)
	require.NoError(t, err)
	require.Equal(t, 8, acpAgent.eventChannelBufferSize)
	require.NoError(t, acpAgent.Close())

	acpAgent, err = New(
		name,
		append(options, WithEventChannelBufferSize(-1))...,
	)
	require.NoError(t, err)
	require.Equal(t, defaultEventChannelBufferSize, acpAgent.eventChannelBufferSize)
	require.NoError(t, acpAgent.Close())
}

func TestNewStderrDefaultsToFrameworkLog(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	acpAgent, err := New(name, options...)
	require.NoError(t, err)
	require.IsType(t, platformStderrWriter{}, acpAgent.connections.stderr)
	require.NoError(t, acpAgent.Close())

	options = append(options, WithStderrWriter(nil))
	acpAgent, err = New(name, options...)
	require.NoError(t, err)
	require.Nil(t, acpAgent.connections.stderr)
	require.NoError(t, acpAgent.Close())
}

func TestRunValidatesInvocation(t *testing.T) {
	t.Parallel()

	name, options := validACPOptions(t)
	options = append(options, WithTerminalAuthHandler(noopTerminalAuth))
	acpAgent, err := New(name, options...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, acpAgent.Close())
	}()

	events, err := acpAgent.Run(context.Background(), nil)
	require.Nil(t, events)
	require.EqualError(t, err, "acpagent: invocation is nil")

	events, err = acpAgent.Run(context.Background(), &agent.Invocation{})
	require.Nil(t, events)
	require.ErrorContains(t, err, "prompt is empty")
}

func TestMergeEnvironment(t *testing.T) {
	t.Parallel()

	got := mergeEnvironment(
		[]string{"A=1", "B=2"},
		[]string{"A=3", "C=4", "B=5"},
	)
	require.Equal(t, []string{"A=3", "B=5", "C=4"}, got)

	caseSensitive := mergeEnvironmentForOS(
		[]string{"Path=A", "HOME=one"},
		[]string{"PATH=B", "Path=C", "HOME=two"},
		false,
	)
	require.Equal(t, []string{"Path=C", "HOME=two", "PATH=B"}, caseSensitive)

	caseInsensitive := mergeEnvironmentForOS(
		[]string{"Path=A", "HOME=one"},
		[]string{"PATH=B", "Path=C", "HOME=two"},
		true,
	)
	require.Equal(t, []string{"Path=C", "HOME=two"}, caseInsensitive)
}

func TestOptionAdaptersAcceptTypedAndNilCallbacks(t *testing.T) {
	t.Parallel()

	var opts options
	WithAuthMethodSelectorFunc(nil)(&opts)
	require.Nil(t, opts.authMethodSelector)
	WithAuthMethodSelectorFunc(func(
		context.Context,
		AuthChallenge,
	) (AuthSelection, error) {
		return AuthSelection{MethodID: "test"}, nil
	})(&opts)
	require.NotNil(t, opts.authMethodSelector)

	WithMetaProvider(nil)(&opts)
	require.Nil(t, opts.metaProvider)
	WithMetaProviderFunc(nil)(&opts)
	require.Nil(t, opts.metaProvider)
	WithMetaProviderFunc(func(
		context.Context,
		MetaRequest,
	) (map[string]any, error) {
		return map[string]any{"source": "test"}, nil
	})(&opts)
	require.NotNil(t, opts.metaProvider)
	meta, err := opts.metaProvider.Meta(context.Background(), MetaRequest{})
	require.NoError(t, err)
	require.Equal(t, "test", meta["source"])

	WithMetaObserver(nil)(&opts)
	require.Nil(t, opts.metaObserver)
	WithMetaObserverFunc(nil)(&opts)
	require.Nil(t, opts.metaObserver)
	WithMetaObserverFunc(func(context.Context, InboundMeta) {})(&opts)
	require.NotNil(t, opts.metaObserver)

	WithExtensionMethodHandler(nil)(&opts)
	require.Nil(t, opts.extensionHandler)
	WithExtensionMethodHandlerFunc(nil)(&opts)
	require.Nil(t, opts.extensionHandler)
	WithExtensionMethodHandlerFunc(func(
		context.Context,
		ExtensionMethodCall,
	) (any, error) {
		return "handled", nil
	})(&opts)
	require.NotNil(t, opts.extensionHandler)
	result, err := opts.extensionHandler.HandleExtensionMethod(
		context.Background(),
		ExtensionMethodCall{},
	)
	require.NoError(t, err)
	require.Equal(t, "handled", result)
}

func validACPOptions(t *testing.T) (string, []Option) {
	t.Helper()
	return "acp-test", []Option{
		WithCommand("agent"),
		WithWorkDirPrefix(t.TempDir()),
	}
}

var noopTerminalAuth TerminalAuthHandler = terminalAuthHandlerFunc(
	func(context.Context, TerminalAuthRequest) error {
		return nil
	},
)
