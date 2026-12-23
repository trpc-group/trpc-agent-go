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
	"encoding/json"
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

func TestToolEditsIndependentDeclarations(t *testing.T) {
	strict := false
	original := &tool.Declaration{
		Name: "lookup", Strict: &strict,
		InputSchema: &tool.Schema{
			Type:     "object",
			Required: []string{"key"},
			Properties: map[string]*tool.Schema{
				"key": {AnyOf: []*tool.Schema{{Type: "string"}, {Type: "null"}}},
			},
			Defs:                 map[string]*tool.Schema{"entry": {Items: &tool.Schema{Type: "string"}}},
			AdditionalProperties: &tool.Schema{Type: "boolean"},
			Default:              map[string]any{"key": []any{"original"}},
		},
		OutputSchema: &tool.Schema{Enum: []any{json.RawMessage(`123`)}},
	}
	before, err := json.Marshal(original)
	require.NoError(t, err)
	wrapped := declaration.Tool(staticTool{original}, func(d *tool.Declaration) {
		d.Name = "changed"
		*d.Strict = true
		d.Description = "new description"
		d.InputSchema.Required[0] = "id"
		d.InputSchema.Properties["key"].AnyOf[0].Type = "number"
		d.InputSchema.Defs["entry"].Items.Type = "integer"
		d.InputSchema.AdditionalProperties.(*tool.Schema).Type = "string"
		d.InputSchema.Default.(map[string]any)["key"].([]any)[0] = "edited"
		d.OutputSchema.Enum[0].(json.RawMessage)[0] = '9'
	})
	got := wrapped.Declaration()
	require.Equal(t, "lookup", got.Name)
	require.True(t, *got.Strict)
	require.Equal(t, "new description", got.Description)
	require.Equal(t, "number", got.InputSchema.Properties["key"].AnyOf[0].Type)
	require.Equal(t, json.RawMessage(`923`), got.OutputSchema.Enum[0])
	delete(got.InputSchema.Properties, "key")
	require.Contains(t, wrapped.Declaration().InputSchema.Properties, "key")
	after, err := json.Marshal(original)
	require.NoError(t, err)
	require.Equal(t, before, after)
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
