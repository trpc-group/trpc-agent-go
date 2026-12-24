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
)

type originTestBase struct {
	name     string
	metadata ToolMetadata
	deferred bool
	decision PermissionDecision
	skip     bool
	inner    bool
}

func (t *originTestBase) Declaration() *Declaration {
	return &Declaration{Name: t.name}
}

func (t *originTestBase) ToolMetadata() ToolMetadata { return t.metadata }

func (t *originTestBase) ShouldDefer(context.Context) bool { return t.deferred }

func (t *originTestBase) CheckPermission(
	context.Context,
	*PermissionRequest,
) (PermissionDecision, error) {
	return t.decision, nil
}

func (t *originTestBase) SkipSummarization() bool { return t.skip }

func (t *originTestBase) StreamInner() bool { return t.inner }

type originTestCallable struct {
	*originTestBase
}

func (t *originTestCallable) Call(context.Context, []byte) (any, error) {
	return t.name, nil
}

type originTestStreamable struct {
	*originTestBase
}

func (t *originTestStreamable) StreamableCall(
	context.Context,
	[]byte,
) (*StreamReader, error) {
	stream := NewStream(1)
	stream.Writer.Send(StreamChunk{Content: t.name}, nil)
	stream.Writer.Close()
	return stream.Reader, nil
}

type originTestDual struct {
	*originTestBase
}

func (t *originTestDual) Call(context.Context, []byte) (any, error) {
	return t.name, nil
}

func (t *originTestDual) StreamableCall(
	context.Context,
	[]byte,
) (*StreamReader, error) {
	stream := NewStream(1)
	stream.Writer.Send(StreamChunk{Content: t.name}, nil)
	stream.Writer.Close()
	return stream.Reader, nil
}

type originTestProvider struct {
	tool   Tool
	origin Origin
}

func (t *originTestProvider) Declaration() *Declaration {
	return t.tool.Declaration()
}

func (t *originTestProvider) ToolOrigin() Origin { return t.origin }

func (t *originTestProvider) Original() Tool { return t.tool }

type originTestCycle struct{}

func (t *originTestCycle) Declaration() *Declaration {
	return &Declaration{Name: "cycle"}
}

func (t *originTestCycle) Original() Tool { return t }

func TestOriginConstants(t *testing.T) {
	require.Equal(t, Origin("function"), OriginFunction)
	require.Equal(t, Origin("mcp"), OriginMCP)
	require.Equal(t, Origin("skill"), OriginSkill)
	require.Equal(t, Origin("subagent"), OriginSubAgent)
	require.Equal(t, Origin("knowledge"), OriginKnowledge)
	require.Equal(t, Origin("plugin"), OriginPlugin)
	require.Equal(t, Origin("unknown"), OriginUnknown)
}

func TestOriginOf(t *testing.T) {
	base := &originTestBase{name: "lookup"}
	require.Equal(t, OriginUnknown, OriginOf(nil))
	require.Equal(t, OriginUnknown, OriginOf(base))

	provider := &originTestProvider{tool: base, origin: OriginMCP}
	require.Equal(t, OriginMCP, OriginOf(provider))

	empty := &originTestProvider{tool: provider, origin: ""}
	require.Equal(t, OriginMCP, OriginOf(empty), "empty origin falls back to the wrapped tool")

	emptyOnly := &originTestProvider{tool: base, origin: ""}
	require.Equal(t, OriginUnknown, OriginOf(emptyOnly))

	cycle := &originTestCycle{}
	require.Equal(t, OriginUnknown, OriginOf(cycle), "origin traversal is bounded")

	var chain Tool = &originTestProvider{tool: base, origin: OriginMCP}
	for i := 0; i < maxOriginDepth-1; i++ {
		chain = &originTestProvider{tool: chain, origin: ""}
	}
	require.Equal(t, OriginMCP, OriginOf(chain))
	chain = &originTestProvider{tool: chain, origin: ""}
	require.Equal(t, OriginUnknown, OriginOf(chain), "traversal stops at the depth limit")
}

func TestWithOriginReturnsInputUnchanged(t *testing.T) {
	base := &originTestBase{name: "lookup"}
	require.Nil(t, WithOrigin(nil, OriginMCP))
	require.Equal(t, Tool(base), WithOrigin(base, ""))
	require.Same(t, base, WithOrigin(base, ""))
}

func TestWithOriginPreservesExecutionModes(t *testing.T) {
	ctx := context.Background()

	declarationOnly := WithOrigin(&originTestBase{name: "decl"}, OriginMCP)
	_, callable := declarationOnly.(CallableTool)
	require.False(t, callable)
	_, streamable := declarationOnly.(StreamableTool)
	require.False(t, streamable)
	require.Equal(t, "decl", declarationOnly.Declaration().Name)
	require.Equal(t, OriginMCP, OriginOf(declarationOnly))

	callableTool := WithOrigin(&originTestCallable{&originTestBase{name: "call"}}, OriginMCP)
	value, err := callableTool.(CallableTool).Call(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "call", value)
	_, streamable = callableTool.(StreamableTool)
	require.False(t, streamable, "a callable tool must not gain a streaming path")

	streamOnly := WithOrigin(&originTestStreamable{&originTestBase{name: "stream"}}, OriginMCP)
	_, callable = streamOnly.(CallableTool)
	require.False(t, callable, "a streaming tool must not gain a call path")
	reader, err := streamOnly.(StreamableTool).StreamableCall(ctx, nil)
	require.NoError(t, err)
	chunk, err := reader.Recv()
	require.NoError(t, err)
	require.Equal(t, "stream", chunk.Content)

	dual := WithOrigin(&originTestDual{&originTestBase{name: "dual"}}, OriginMCP)
	value, err = dual.(CallableTool).Call(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "dual", value)
	reader, err = dual.(StreamableTool).StreamableCall(ctx, nil)
	require.NoError(t, err)
	chunk, err = reader.Recv()
	require.NoError(t, err)
	require.Equal(t, "dual", chunk.Content)
}

func TestWithOriginPreservesOptionalCapabilities(t *testing.T) {
	ctx := context.Background()
	metadata := ToolMetadata{
		ReadOnly:        true,
		ConcurrencySafe: true,
		MaxResultSize:   64,
	}
	base := &originTestStreamable{&originTestBase{
		name:     "lookup",
		metadata: metadata,
		deferred: true,
		decision: DenyPermission("blocked"),
		skip:     true,
		inner:    false,
	}}
	wrapped := WithOrigin(base, OriginMCP)
	require.Equal(t, metadata, MetadataOf(wrapped))
	require.True(t, wrapped.(ConcurrencyAware).IsConcurrencySafe())
	require.True(t, ShouldDefer(ctx, wrapped))
	decision, err := wrapped.(PermissionChecker).CheckPermission(ctx, &PermissionRequest{})
	require.NoError(t, err)
	require.Equal(t, PermissionActionDeny, decision.Action)
	require.Equal(t, "blocked", decision.Reason)
	require.True(t, wrapped.(interface{ SkipSummarization() bool }).SkipSummarization())
	require.False(t, wrapped.(interface{ StreamInner() bool }).StreamInner())
	require.Equal(t, Tool(base), wrapped.(interface{ Original() Tool }).Original())
}

func TestWithOriginOuterOriginWins(t *testing.T) {
	base := &originTestBase{name: "lookup"}
	inner := WithOrigin(base, OriginMCP)
	outer := WithOrigin(inner, OriginPlugin)
	require.Equal(t, OriginPlugin, OriginOf(outer))
	require.Equal(t, OriginMCP, OriginOf(outer.(interface{ Original() Tool }).Original()))
	require.Equal(t, Tool(base), outer.(interface{ Original() Tool }).Original().(interface{ Original() Tool }).Original())
}
