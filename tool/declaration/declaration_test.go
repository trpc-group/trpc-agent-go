//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package declaration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	itool "trpc.group/trpc-go/trpc-agent-go/internal/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/declaration"
	"trpc.group/trpc-go/trpc-agent-go/tool/deferred"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type staticTool struct{ decl *tool.Declaration }

func (t staticTool) Declaration() *tool.Declaration { return t.decl }

func TestDeclarationOnlyToolKeepsItsName(t *testing.T) {
	base := staticTool{&tool.Declaration{Name: "lookup"}}
	wrapped := declaration.Tool(base, func(d *tool.Declaration) {
		d.Name = "changed"
		d.Description = "edited"
	})
	require.Equal(t, "lookup", wrapped.Declaration().Name)
	require.Equal(t, "edited", wrapped.Declaration().Description)
	require.Empty(t, base.Declaration().Description)
	_, ok := wrapped.(tool.CallableTool)
	require.False(t, ok)
}

func TestToolPreservesBindingAndLoadingPolicy(t *testing.T) {
	ctx := context.Background()
	base := function.NewFunctionTool(func(_ context.Context, _ struct{}) (string, error) {
		return "original", nil
	}, function.WithName("lookup"), function.WithConcurrencySafe(false))
	edited := declaration.Tool(base, func(d *tool.Declaration) {
		strict := true
		d.Strict = &strict
		d.InputSchema.AdditionalProperties = false
	})
	require.Equal(t, false, edited.Declaration().InputSchema.AdditionalProperties)
	require.Nil(t, base.Declaration().InputSchema.AdditionalProperties)
	require.False(t, tool.ShouldDefer(ctx, edited))
	for _, wrapped := range []tool.Tool{
		deferred.Tool(edited),
		declaration.Tool(deferred.Tool(base), func(d *tool.Declaration) { d.Description = "edited" }),
	} {
		require.True(t, tool.ShouldDefer(ctx, wrapped))
		require.Same(t, base, itool.ResolveSemantic(wrapped))
		require.False(t, wrapped.(tool.ConcurrencyAware).IsConcurrencySafe())
		_, streams := wrapped.(tool.StreamableTool)
		require.False(t, streams)
		result, err := wrapped.(tool.CallableTool).Call(ctx, []byte(`{}`))
		require.NoError(t, err)
		require.Equal(t, "original", result)
	}
}

type concurrencyTool struct {
	staticTool
	safe     bool
	metadata tool.ToolMetadata
}

func (t concurrencyTool) IsConcurrencySafe() bool         { return t.safe }
func (t concurrencyTool) ToolMetadata() tool.ToolMetadata { return t.metadata }

func TestToolPreservesExplicitConcurrencyAndMetadata(t *testing.T) {
	edit := func(d *tool.Declaration) { d.Description = "edited" }
	for _, safe := range []bool{false, true} {
		base := concurrencyTool{
			staticTool: staticTool{&tool.Declaration{Name: "lookup"}},
			safe:       safe,
			metadata:   tool.ToolMetadata{ConcurrencySafe: !safe},
		}
		edited := declaration.Tool(base, edit)
		set := declaration.ToolSet(&liveSet{members: []tool.Tool{base}}, edit)
		named := itool.NewNamedToolSet(set).Tools(context.Background())
		require.Len(t, named, 1)
		for _, wrapped := range []tool.Tool{
			edited,
			deferred.Tool(edited),
			declaration.Tool(deferred.Tool(base), edit),
			named[0],
		} {
			require.Equal(t, base.IsConcurrencySafe(), wrapped.(tool.ConcurrencyAware).IsConcurrencySafe())
			require.Equal(t, base.ToolMetadata(), tool.MetadataOf(wrapped))
		}
	}
}

type guardedTool struct{ staticTool }

func (guardedTool) CheckPermission(context.Context, *tool.PermissionRequest) (tool.PermissionDecision, error) {
	return tool.DenyPermission("blocked"), nil
}

func (guardedTool) ToolMetadata() tool.ToolMetadata {
	return tool.ToolMetadata{Destructive: true}
}

func (guardedTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	return nil, ctx.Err()
}

func TestNestedEditsPreservePermissionAndStreamOnlyTool(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	base := guardedTool{staticTool{&tool.Declaration{Name: "delete"}}}
	edit := func(d *tool.Declaration) { d.Description = "edited" }
	for _, wrapped := range []tool.Tool{
		deferred.Tool(declaration.Tool(base, edit)),
		declaration.Tool(deferred.Tool(base), edit),
	} {
		require.True(t, tool.MetadataOf(wrapped).Destructive)
		decision, err := wrapped.(tool.PermissionChecker).CheckPermission(context.Background(), &tool.PermissionRequest{Tool: wrapped})
		require.NoError(t, err)
		require.Equal(t, tool.DenyPermission("blocked"), decision)
		_, callable := wrapped.(tool.CallableTool)
		require.False(t, callable)
		_, err = wrapped.(tool.StreamableTool).StreamableCall(ctx, nil)
		require.ErrorIs(t, err, context.Canceled)
	}
}

type liveSet struct {
	members  []tool.Tool
	calls    int
	closeErr error
}

func (s *liveSet) Tools(context.Context) []tool.Tool {
	s.calls++
	return s.members
}

func (s *liveSet) Name() string        { return "billing" }
func (s *liveSet) Description() string { return "Invoices" }
func (s *liveSet) Close() error        { return s.closeErr }

func TestToolSetEditsCurrentMembersBeforeNaming(t *testing.T) {
	ctx := context.Background()
	set := &liveSet{closeErr: errors.New("close")}
	wrapped := declaration.ToolSet(set, func(d *tool.Declaration) {
		strict := d.Name == "lookup"
		d.Strict = &strict
	})
	named := itool.NewNamedToolSet(deferred.ToolSet(wrapped))
	require.Zero(t, set.calls)
	require.Equal(t, "Invoices", named.Description())
	require.Nil(t, wrapped.Tools(ctx))
	for _, name := range []string{"lookup", "refund"} {
		member := staticTool{&tool.Declaration{Name: name}}
		set.members = []tool.Tool{member}
		tools := named.Tools(ctx)
		require.Len(t, tools, 1)
		decl := tools[0].Declaration()
		require.Equal(t, "billing_"+name, decl.Name)
		require.Equal(t, name == "lookup", *decl.Strict)
		require.True(t, tool.ShouldDefer(ctx, tools[0]))
		require.Equal(t, member, set.members[0])
		require.Nil(t, member.Declaration().Strict)
	}
	require.ErrorIs(t, wrapped.Close(), set.closeErr)
}

func TestToolSetWithoutDescription(t *testing.T) {
	set := struct{ tool.ToolSet }{&liveSet{}}
	edited := declaration.ToolSet(set, func(d *tool.Declaration) { d.Description = "edited" })
	require.Empty(t, itool.NewNamedToolSet(edited).Description())
}

func TestNilInputs(t *testing.T) {
	edit := func(*tool.Declaration) { t.Fatal("unexpected edit") }
	require.Nil(t, declaration.Tool(nil, edit))
	require.Nil(t, declaration.ToolSet(nil, edit))
	base := &staticTool{}
	require.Nil(t, declaration.Tool(base, edit).Declaration())
	require.Same(t, base, declaration.Tool(base, nil))
	set := &liveSet{}
	require.Same(t, set, declaration.ToolSet(set, nil))
}
