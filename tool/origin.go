//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package tool

import "context"

// Origin identifies the source that contributed a tool declaration to a model
// request. Origins are lower-case labels used for attribution and
// observability. Custom tools may define additional values.
type Origin string

const (
	// OriginFunction identifies tools backed by local functions.
	OriginFunction Origin = "function"
	// OriginMCP identifies tools exposed by MCP servers.
	OriginMCP Origin = "mcp"
	// OriginSkill identifies tools that load, list, or execute skills.
	OriginSkill Origin = "skill"
	// OriginSubAgent identifies tools that delegate work to sub-agents.
	OriginSubAgent Origin = "subagent"
	// OriginKnowledge identifies tools that query knowledge bases.
	OriginKnowledge Origin = "knowledge"
	// OriginPlugin identifies tools supplied by plugins.
	OriginPlugin Origin = "plugin"
	// OriginUnknown is the fallback for tools without a declared origin.
	OriginUnknown Origin = "unknown"
)

// OriginProvider is implemented by tools that declare their declaration origin.
type OriginProvider interface {
	// ToolOrigin returns the tool's origin. An empty value falls back to the
	// wrapped tool, or to OriginUnknown when no wrapped origin exists.
	ToolOrigin() Origin
}

const maxOriginDepth = 64

// OriginOf returns the origin reported by t or by a tool wrapped through
// Original. A nil tool or one without a non-empty origin returns
// OriginUnknown.
func OriginOf(t Tool) Origin {
	for i := 0; t != nil && i < maxOriginDepth; i++ {
		if provider, ok := t.(OriginProvider); ok {
			if origin := provider.ToolOrigin(); origin != "" {
				return origin
			}
		}
		wrapper, ok := t.(interface{ Original() Tool })
		if !ok {
			break
		}
		t = wrapper.Original()
	}
	return OriginUnknown
}

// WithOrigin returns t wrapped to report origin. A nil tool or an empty origin
// returns t unchanged. The wrapper preserves the declaration, execution
// methods, and metadata, permission, deferral, and summarization preferences
// of t, and exposes t through Original. Framework capability resolution
// unwraps the wrapper so semantic checks reach t.
func WithOrigin(t Tool, origin Origin) Tool {
	if t == nil || origin == "" {
		return t
	}
	wrapped := &originTool{base: t, origin: origin}
	callable, hasCallable := t.(CallableTool)
	streamable, hasStreamable := t.(StreamableTool)
	switch {
	case hasCallable && hasStreamable:
		return &callableStreamableOriginTool{
			originTool: wrapped,
			callable:   callable,
			streamable: streamable,
		}
	case hasCallable:
		return &callableOriginTool{originTool: wrapped, callable: callable}
	case hasStreamable:
		return &streamableOriginTool{originTool: wrapped, streamable: streamable}
	default:
		return wrapped
	}
}

type originTool struct {
	base   Tool
	origin Origin
}

func (t *originTool) Declaration() *Declaration {
	return t.base.Declaration()
}

// ToolOrigin returns the configured origin.
func (t *originTool) ToolOrigin() Origin {
	return t.origin
}

// Original returns the wrapped tool.
func (t *originTool) Original() Tool {
	return t.base
}

// IsToolOriginWrapper marks the wrapper for framework capability resolution.
// The marker keeps unrelated tools that define Original from matching.
func (t *originTool) IsToolOriginWrapper() {}

// ToolMetadata delegates to the wrapped tool.
func (t *originTool) ToolMetadata() ToolMetadata {
	return MetadataOf(t.base)
}

// IsConcurrencySafe delegates to the wrapped tool.
func (t *originTool) IsConcurrencySafe() bool {
	return MetadataOf(t.base).ConcurrencySafe
}

// ShouldDefer delegates to the wrapped tool.
func (t *originTool) ShouldDefer(ctx context.Context) bool {
	return ShouldDefer(ctx, t.base)
}

// CheckPermission delegates to the wrapped tool when it implements
// PermissionChecker.
func (t *originTool) CheckPermission(
	ctx context.Context,
	req *PermissionRequest,
) (PermissionDecision, error) {
	if checker, ok := t.base.(PermissionChecker); ok {
		return checker.CheckPermission(ctx, req)
	}
	return AllowPermission(), nil
}

// SkipSummarization preserves the wrapped tool's completion preference.
func (t *originTool) SkipSummarization() bool {
	if pref, ok := t.base.(interface{ SkipSummarization() bool }); ok {
		return pref.SkipSummarization()
	}
	return false
}

// StreamInner preserves the wrapped tool's stream routing preference. Tools
// without a preference report true only when they support streaming.
func (t *originTool) StreamInner() bool {
	if pref, ok := t.base.(interface{ StreamInner() bool }); ok {
		return pref.StreamInner()
	}
	_, streamable := t.base.(StreamableTool)
	return streamable
}

type callableOriginTool struct {
	*originTool
	callable CallableTool
}

func (t *callableOriginTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	return t.callable.Call(ctx, jsonArgs)
}

type streamableOriginTool struct {
	*originTool
	streamable StreamableTool
}

func (t *streamableOriginTool) StreamableCall(
	ctx context.Context,
	jsonArgs []byte,
) (*StreamReader, error) {
	return t.streamable.StreamableCall(ctx, jsonArgs)
}

type callableStreamableOriginTool struct {
	*originTool
	callable   CallableTool
	streamable StreamableTool
}

func (t *callableStreamableOriginTool) Call(
	ctx context.Context,
	jsonArgs []byte,
) (any, error) {
	return t.callable.Call(ctx, jsonArgs)
}

func (t *callableStreamableOriginTool) StreamableCall(
	ctx context.Context,
	jsonArgs []byte,
) (*StreamReader, error) {
	return t.streamable.StreamableCall(ctx, jsonArgs)
}
