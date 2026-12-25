//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package declaration customizes the model-facing declarations of registered
// tools without changing their names or execution bindings.
package declaration

import (
	"context"

	itool "trpc.group/trpc-go/trpc-agent-go/internal/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Tool returns a tool that runs edit on a fresh copy of each non-nil
// declaration. Changes to Name are ignored. A nil tool or edit returns t.
//
// The copy includes nested schemas and JSON objects and arrays represented
// by map[string]any and []any. Treat other application-defined values in
// schema defaults and enums as read-only. The edit may run concurrently and
// more than once per request. It should be deterministic and safe for reuse.
//
// The wrapper preserves synchronous and streaming calls and the tool's
// loading policy. It does not change the arguments accepted by the tool.
func Tool(t tool.Tool, edit func(*tool.Declaration)) tool.Tool {
	return itool.WithDeclarationEdit(t, edit)
}

// ToolSet applies Tool to the current members on each call to Tools, before
// the agent qualifies their names. It preserves the set's name and description
// and delegates Close to the original set. A nil set or edit returns ts.
func ToolSet(ts tool.ToolSet, edit func(*tool.Declaration)) tool.ToolSet {
	if ts == nil || edit == nil {
		return ts
	}
	return &editedSet{ToolSet: ts, edit: edit}
}

type editedSet struct {
	tool.ToolSet
	edit func(*tool.Declaration)
}

func (s *editedSet) Tools(ctx context.Context) []tool.Tool {
	members := s.ToolSet.Tools(ctx)
	if members == nil {
		return nil
	}
	out := make([]tool.Tool, len(members))
	for i, member := range members {
		out[i] = Tool(member, s.edit)
	}
	return out
}

func (s *editedSet) Description() string {
	if d, ok := s.ToolSet.(tool.ToolSetDescriber); ok {
		return d.Description()
	}
	return ""
}
