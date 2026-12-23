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

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Deferral is an explicit decision about which tools a provider may
// load on demand. Within its scope it replaces the tools' own
// tool.DeferredTool preference.
type Deferral struct {
	// Filter selects deferred tools by their original declaration. A nil
	// Filter defers every tool in scope.
	Filter tool.FilterFunc
}

// Defers reports whether t is deferred under d.
func (d *Deferral) Defers(ctx context.Context, t tool.Tool) bool {
	return d.Filter == nil || d.Filter(ctx, t)
}

// WithDeferral exposes t with the deferral decision d. A nil d returns t.
// The wrapper keeps the declaration and execution methods of t, and
// ResolveDeclaration and ResolveSemantic unwrap it for capability checks.
func WithDeferral(t tool.Tool, d *Deferral) tool.Tool {
	if t == nil || d == nil {
		return t
	}
	return wrapConfiguredTool(&configuredTool{base: t, deferral: d})
}

// Share the execution methods of deferred tools and declaration edits without
// advertising Call or StreamableCall on tools that lack those methods.
func wrapConfiguredTool(wrapped *configuredTool) tool.Tool {
	t := wrapped.base
	callable, hasCallable := t.(tool.CallableTool)
	streamable, hasStreamable := t.(tool.StreamableTool)
	switch {
	case hasCallable && hasStreamable:
		return &callableStreamableConfiguredTool{
			configuredTool: wrapped,
			callable:       callable,
			streamable:     streamable,
		}
	case hasCallable:
		return &callableConfiguredTool{configuredTool: wrapped, callable: callable}
	case hasStreamable:
		return &streamableConfiguredTool{configuredTool: wrapped, streamable: streamable}
	default:
		return wrapped
	}
}

// ToolSetMember reports the ToolSet identity of a request tool: the ToolSet
// name, the member's original name inside it, and the ToolSet description.
// It reports false for tools that do not come from a named ToolSet.
func ToolSetMember(t tool.Tool) (toolSetName, memberName, description string, ok bool) {
	named, isNamed := toolSetIdentity(t).(*NamedTool)
	if !isNamed || named.toolSetName == "" {
		return "", "", "", false
	}
	decl := named.original.Declaration()
	if decl == nil {
		return "", "", "", false
	}
	return named.toolSetName, decl.Name, named.toolSetDescription, true
}

// toolSetIdentity follows wrappers only to find the owning ToolSet. Callers
// must still use the outer tool's Declaration, which may augment its schema.
func toolSetIdentity(t tool.Tool) tool.Tool {
	for t != nil {
		switch wrapped := t.(type) {
		case *NamedTool:
			return wrapped
		case declarationWrapper:
			t = wrapped.originalTool()
		case interface{ Original() tool.Tool }:
			t = wrapped.Original()
		default:
			return t
		}
	}
	return nil
}

type configuredTool struct {
	base     tool.Tool
	deferral *Deferral
	edit     func(*tool.Declaration)
}

func (t *configuredTool) Declaration() *tool.Declaration {
	decl := t.base.Declaration()
	if t.edit == nil || decl == nil {
		return decl
	}
	return editDeclaration(decl, t.edit)
}

func (t *configuredTool) ToolMetadata() tool.ToolMetadata {
	return tool.MetadataOf(t.base)
}

func (t *configuredTool) IsConcurrencySafe() bool {
	return tool.MetadataOf(t.base).ConcurrencySafe
}

// CheckPermission preserves tool-owned checks for callers that inspect the
// wrapper directly instead of using ResolveSemantic.
func (t *configuredTool) CheckPermission(ctx context.Context, req *tool.PermissionRequest) (tool.PermissionDecision, error) {
	if checker, ok := t.base.(tool.PermissionChecker); ok {
		return checker.CheckPermission(ctx, req)
	}
	return tool.AllowPermission(), nil
}

// SkipSummarization preserves the wrapped tool's completion preference.
func (t *configuredTool) SkipSummarization() bool {
	if pref, ok := t.base.(interface{ SkipSummarization() bool }); ok {
		return pref.SkipSummarization()
	}
	return false
}

// StreamInner keeps stream routing separate from the StreamableTool interface.
func (t *configuredTool) StreamInner() bool {
	return isReallyStreamable(t.base)
}

func (t *configuredTool) originalTool() tool.Tool {
	return t.base
}

// Original lets extensions inspect the wrapped tool's execution capabilities.
func (t *configuredTool) Original() tool.Tool {
	return t.base
}

// ShouldDefer applies the configured decision to the wrapped tool.
func (t *configuredTool) ShouldDefer(ctx context.Context) bool {
	if t.deferral == nil {
		return tool.ShouldDefer(ctx, t.base)
	}
	return t.deferral.Defers(ctx, t.base)
}

type callableConfiguredTool struct {
	*configuredTool
	callable tool.CallableTool
}

func (t *callableConfiguredTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	return t.callable.Call(ctx, jsonArgs)
}

type streamableConfiguredTool struct {
	*configuredTool
	streamable tool.StreamableTool
}

func (t *streamableConfiguredTool) StreamableCall(
	ctx context.Context,
	jsonArgs []byte,
) (*tool.StreamReader, error) {
	return t.streamable.StreamableCall(ctx, jsonArgs)
}

type callableStreamableConfiguredTool struct {
	*configuredTool
	callable   tool.CallableTool
	streamable tool.StreamableTool
}

func (t *callableStreamableConfiguredTool) Call(
	ctx context.Context,
	jsonArgs []byte,
) (any, error) {
	return t.callable.Call(ctx, jsonArgs)
}

func (t *callableStreamableConfiguredTool) StreamableCall(
	ctx context.Context,
	jsonArgs []byte,
) (*tool.StreamReader, error) {
	return t.streamable.StreamableCall(ctx, jsonArgs)
}
