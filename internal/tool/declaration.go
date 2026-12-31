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
	"encoding/json"
	"maps"
	"slices"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// WithDeclarationEdit applies edit to a copy of each model-facing declaration.
func WithDeclarationEdit(t tool.Tool, edit func(*tool.Declaration)) tool.Tool {
	if t == nil || edit == nil {
		return t
	}
	return wrapConfiguredTool(&configuredTool{base: t, edit: edit})
}

func editDeclaration(src *tool.Declaration, edit func(*tool.Declaration)) *tool.Declaration {
	d := *src
	if src.Strict != nil {
		strict := *src.Strict
		d.Strict = &strict
	}
	d.InputSchema = cloneSchema(src.InputSchema)
	d.OutputSchema = cloneSchema(src.OutputSchema)
	edit(&d)
	// A declaration edit must not change the key used for execution.
	d.Name = src.Name
	return &d
}

// Tool implementations can share their schema across agents and invocations.
func cloneSchema(src *tool.Schema) *tool.Schema {
	if src == nil {
		return nil
	}
	s := *src
	s.Required = slices.Clone(src.Required)
	s.Items = cloneSchema(src.Items)
	s.Properties = cloneSchemaMap(src.Properties)
	s.Defs = cloneSchemaMap(src.Defs)
	s.AnyOf = slices.Clone(src.AnyOf)
	for i, branch := range s.AnyOf {
		s.AnyOf[i] = cloneSchema(branch)
	}
	s.AdditionalProperties = cloneSchemaValue(src.AdditionalProperties)
	s.Default = cloneSchemaValue(src.Default)
	s.Enum = cloneSchemaValues(src.Enum)
	return &s
}

func cloneSchemaMap(src map[string]*tool.Schema) map[string]*tool.Schema {
	out := maps.Clone(src)
	for key, schema := range src {
		out[key] = cloneSchema(schema)
	}
	return out
}

func cloneSchemaValues(src []any) []any {
	out := slices.Clone(src)
	for i, value := range src {
		out[i] = cloneSchemaValue(value)
	}
	return out
}

func cloneSchemaValue(value any) any {
	switch v := value.(type) {
	case *tool.Schema:
		return cloneSchema(v)
	case map[string]any:
		out := maps.Clone(v)
		for key, item := range v {
			out[key] = cloneSchemaValue(item)
		}
		return out
	case []any:
		return cloneSchemaValues(v)
	case []byte:
		return slices.Clone(v)
	case json.RawMessage:
		return slices.Clone(v)
	default:
		return v
	}
}
