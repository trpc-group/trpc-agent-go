//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package tool

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type originResolveBase struct{}

func (originResolveBase) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: "lookup"}
}

func (originResolveBase) Call(context.Context, []byte) (any, error) {
	return "base", nil
}

type userOriginWrapper struct{ tool.Tool }

func (w userOriginWrapper) Original() tool.Tool { return w.Tool }

func (w userOriginWrapper) ToolOrigin() tool.Origin { return tool.OriginPlugin }

type originResolveToolSet struct {
	tools []tool.Tool
}

func (s originResolveToolSet) Tools(context.Context) []tool.Tool { return s.tools }
func (s originResolveToolSet) Close() error                      { return nil }
func (s originResolveToolSet) Name() string                      { return "set" }

func TestWithOriginResolvesThroughFramework(t *testing.T) {
	base := originResolveBase{}
	wrapped := tool.WithOrigin(base, tool.OriginMCP)
	require.Equal(t, tool.OriginMCP, tool.OriginOf(wrapped))
	require.Equal(t, base.Declaration(), wrapped.Declaration())
	require.Equal(t, tool.Tool(base), ResolveDeclaration(wrapped))
	require.Equal(t, tool.Tool(base), ResolveSemantic(wrapped))

	named := NewUnprefixedNamedTool(wrapped)
	require.Equal(t, tool.OriginMCP, tool.OriginOf(named))
	require.Equal(t, tool.Tool(base), ResolveSemantic(named))

	overlaid := ApplyDeclarations(
		[]tool.Tool{wrapped},
		[]tool.Declaration{{Name: "lookup", Description: "overlay"}},
	)[0]
	require.Equal(t, "overlay", overlaid.Declaration().Description)
	require.Equal(t, tool.OriginMCP, tool.OriginOf(overlaid))
	require.Equal(t, tool.Tool(base), ResolveDeclaration(overlaid))
	require.Equal(t, tool.Tool(base), ResolveSemantic(overlaid))

	deferred := WithDeferral(wrapped, &Deferral{})
	require.True(t, tool.ShouldDefer(context.Background(), deferred))
	require.Equal(t, tool.OriginMCP, tool.OriginOf(deferred))
	require.Equal(t, tool.Tool(base), ResolveSemantic(deferred))

	namedMember := NewNamedToolSet(originResolveToolSet{
		tools: []tool.Tool{base},
	}).Tools(context.Background())[0]
	wrappedMember := tool.WithOrigin(namedMember, tool.OriginMCP)
	namespace, name, _, ok := ToolSetMember(wrappedMember)
	require.True(t, ok)
	require.Equal(t, "set", namespace)
	require.Equal(t, "lookup", name)
	require.Equal(t, tool.Tool(base), ResolveSemantic(wrappedMember))
}

func TestUserOriginWrapperIsNotUnwrapped(t *testing.T) {
	base := originResolveBase{}
	user := userOriginWrapper{Tool: base}
	require.Equal(t, tool.OriginPlugin, tool.OriginOf(user))
	require.Equal(t, tool.Tool(user), ResolveDeclaration(user))
	require.Equal(t, tool.Tool(user), ResolveSemantic(user),
		"user-defined Original wrappers must stay visible to capability checks")
}
