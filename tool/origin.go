//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package tool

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
