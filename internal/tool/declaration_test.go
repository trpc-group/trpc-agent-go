//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package tool

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestWithDeclarationEditCopiesSchemas(t *testing.T) {
	strict := false
	original := &tool.Declaration{
		Name:   "lookup",
		Strict: &strict,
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
		OutputSchema: &tool.Schema{Enum: []any{json.RawMessage(`123`), []byte("abc")}},
	}
	before, err := json.Marshal(original)
	require.NoError(t, err)
	wrapped := WithDeclarationEdit(&fakeTool{decl: original}, func(d *tool.Declaration) {
		*d.Strict = true
		d.InputSchema.Required[0] = "id"
		d.InputSchema.Properties["key"].AnyOf[0].Type = "number"
		d.InputSchema.Defs["entry"].Items.Type = "integer"
		d.InputSchema.AdditionalProperties.(*tool.Schema).Type = "string"
		d.InputSchema.Default.(map[string]any)["key"].([]any)[0] = "edited"
		d.OutputSchema.Enum[0].(json.RawMessage)[0] = '9'
		d.OutputSchema.Enum[1].([]byte)[0] = 'z'
	})
	got := wrapped.Declaration()
	require.True(t, *got.Strict)
	require.Equal(t, "number", got.InputSchema.Properties["key"].AnyOf[0].Type)
	require.Equal(t, json.RawMessage(`923`), got.OutputSchema.Enum[0])
	require.Equal(t, []byte("zbc"), got.OutputSchema.Enum[1])
	delete(got.InputSchema.Properties, "key")
	require.Contains(t, wrapped.Declaration().InputSchema.Properties, "key")
	after, err := json.Marshal(original)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestWithDeclarationEditPreservesToolPolicy(t *testing.T) {
	base := &metadataPolicyTool{
		name:      "delete",
		metadata:  tool.ToolMetadata{ConcurrencySafe: true},
		deferTool: true,
		decision:  tool.DenyPermission("blocked"),
	}
	require.Same(t, base, WithDeclarationEdit(base, nil))
	wrapped := WithDeclarationEdit(base, func(d *tool.Declaration) { d.Description = "edited" })
	ctx := context.Background()
	require.True(t, NewUnprefixedNamedTool(wrapped).IsConcurrencySafe(),
		"a metadata-only tool keeps its concurrency flag through both wrappers")
	require.True(t, tool.ShouldDefer(ctx, wrapped))
	decision, err := wrapped.(tool.PermissionChecker).CheckPermission(ctx, &tool.PermissionRequest{Tool: wrapped})
	require.NoError(t, err)
	require.Equal(t, base.decision, decision)
}
