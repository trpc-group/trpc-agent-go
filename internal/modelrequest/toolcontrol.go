//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package modelrequest coordinates internal model request controls.
package modelrequest

import (
	"context"
	"encoding/json"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// BuiltinTools marks an adapter that offers tools even when Request.Tools is empty.
type BuiltinTools bool

func (b BuiltinTools) hasBuiltinTools() bool { return bool(b) }

// RequestTools lets an adapter signal a tool that is only offered for some
// inputs. The predicate must be side-effect free and safe for concurrent calls.
type RequestTools func(*model.Request) bool

func (f RequestTools) hasRequestTools(req *model.Request) bool { return f != nil && f(req) }

// HasBuiltinTools reports whether the selected model supplies tools for req.
func HasBuiltinTools(m model.Model, req *model.Request) bool {
	if surface, ok := m.(interface{ hasRequestTools(*model.Request) bool }); ok {
		return surface.hasRequestTools(req)
	}
	if surface, ok := m.(interface{ hasBuiltinTools() bool }); ok {
		return surface.hasBuiltinTools()
	}
	// A forwarding wrapper may expose only the public model capabilities.
	// Treat native action support as a potential tool surface in that case.
	_, ok := m.(model.ProviderActionCompleter)
	return ok && m.Info().ProviderDataProtocol != ""
}

type toolsDisabledKey struct{}

// WithToolsDisabled marks provider-level tool configuration as disabled.
func WithToolsDisabled(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolsDisabledKey{}, true)
}

// ToolsDisabled reports whether provider-level tool configuration is disabled.
func ToolsDisabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	disabled, _ := ctx.Value(toolsDisabledKey{}).(bool)
	return disabled
}

type summaryGenerationKey struct{}

// WithSummaryGeneration marks a summary call. Only a fork that kept its
// parent prefix can benefit from preserving model-level tool declarations.
func WithSummaryGeneration(ctx context.Context, preserveTools bool) context.Context {
	return context.WithValue(ctx, summaryGenerationKey{}, preserveTools)
}

// SummaryToolsFromContext reports whether to preserve tool declarations and
// whether the call is a summary. Neither summary mode should invoke tools.
func SummaryToolsFromContext(ctx context.Context) (preserveTools, isSummary bool) {
	if ctx == nil {
		return false, false
	}
	preserveTools, isSummary = ctx.Value(summaryGenerationKey{}).(bool)
	return preserveTools, isSummary
}

// DeleteToolControlFields removes provider-specific fields that can declare or
// force tool use.
func DeleteToolControlFields(fields map[string]any) {
	for key := range fields {
		if IsToolControlField(key) {
			delete(fields, key)
		}
	}
}

// FilterToolControlFields returns fields without provider-specific tool
// controls when filtering is enabled. It returns the original map otherwise.
func FilterToolControlFields(
	fields map[string]any,
	enabled bool,
) map[string]any {
	if !enabled {
		return fields
	}
	filtered := make(map[string]any, len(fields))
	for key, value := range fields {
		if !IsToolControlField(key) {
			filtered[key] = value
		}
	}
	return filtered
}

// FilterToolControlObject converts a JSON object to a map without
// provider-specific tool controls. It reports false when value cannot be
// encoded as a JSON object.
func FilterToolControlObject(value any) (map[string]any, bool) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	rawFields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(data, &rawFields); err != nil {
		return nil, false
	}
	if rawFields == nil {
		return nil, false
	}
	fields := make(map[string]any, len(rawFields))
	for key, value := range rawFields {
		fields[key] = value
	}
	DeleteToolControlFields(fields)
	return fields, true
}

// IsToolControlField reports whether a provider-specific field can declare or
// force tool use.
func IsToolControlField(key string) bool {
	switch key {
	case "tool_choice",
		"parallel_tool_calls",
		"tools",
		"function_call",
		"functions",
		"custom_tool",
		"ToolChoice",
		"ParallelToolCalls",
		"Tools",
		"FunctionCall",
		"Functions",
		"CustomTool":
		return true
	default:
		return false
	}
}
