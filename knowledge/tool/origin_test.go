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

func TestKnowledgeToolsReportKnowledgeOrigin(t *testing.T) {
	kb := &stubGraphKnowledge{}
	searchTool := NewKnowledgeSearchTool(kb)
	require.Equal(t, tool.OriginKnowledge, tool.OriginOf(searchTool))
	require.NotNil(t, searchTool.Declaration())

	agenticTool := NewAgenticFilterSearchTool(kb, map[string][]any{"category": {"doc"}})
	require.Equal(t, tool.OriginKnowledge, tool.OriginOf(agenticTool))
	require.NotNil(t, agenticTool.Declaration())

	traverseTool := NewGraphTraverseTool(kb)
	require.Equal(t, tool.OriginKnowledge, tool.OriginOf(traverseTool))
	require.NotNil(t, traverseTool.Declaration())

	findPathsTool := NewGraphFindPathsTool(kb)
	require.Equal(t, tool.OriginKnowledge, tool.OriginOf(findPathsTool))
	require.NotNil(t, findPathsTool.Declaration())

	graphSet := NewGraphToolSet(kb, map[string][]any{"content": {}})
	for _, member := range graphSet.Tools(context.Background()) {
		require.Equal(t, tool.OriginKnowledge, tool.OriginOf(member), member.Declaration().Name)
	}

	codeSet := NewCodeGraphSearchTool(&stubGraphKnowledge{})
	for _, member := range codeSet.Tools(context.Background()) {
		require.Equal(t, tool.OriginKnowledge, tool.OriginOf(member), member.Declaration().Name)
	}
	require.NoError(t, codeSet.Close())
	require.NoError(t, graphSet.Close())
}
