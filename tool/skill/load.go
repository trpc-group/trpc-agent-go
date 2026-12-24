//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package skill provides skill-related tools (function calls)
// for loading skills on demand.
package skill

import (
	"context"
	"encoding/json"
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// stateDeltaProvider is consumed by the flow to attach state delta
// on tool.response events.
type stateDeltaProvider interface {
	StateDelta(toolCallID string, args []byte, resultJSON []byte) map[string][]byte
}

// LoadTool enables loading a skill into session state.
// It produces deltas under prefixes defined by skill package.
type LoadTool struct {
	repo        skill.Repository
	description string
}

const defaultLoadToolDescription = "Load a skill body and optional docs. " +
	"Prefer progressive disclosure: load SKILL.md first, " +
	"then load only needed docs. " +
	"Safe to call multiple times to add or replace docs. " +
	"Do not call this to list skills; names and descriptions " +
	"are already in context. Use when a task needs a skill's " +
	"SKILL.md body and selected docs in context."

type loadToolOptions struct {
	description string
}

// LoadToolOption configures LoadTool.
type LoadToolOption func(*loadToolOptions)

// WithLoadToolDescription overrides the skill_load tool description.
func WithLoadToolDescription(
	description string,
) LoadToolOption {
	return func(o *loadToolOptions) {
		o.description = description
	}
}

// NewLoadTool creates a new LoadTool.
func NewLoadTool(repo skill.Repository) *LoadTool {
	return NewLoadToolWithOptions(repo)
}

// NewLoadToolWithOptions creates a new LoadTool with optional overrides.
func NewLoadToolWithOptions(
	repo skill.Repository,
	opts ...LoadToolOption,
) *LoadTool {
	options := loadToolOptions{
		description: defaultLoadToolDescription,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	return &LoadTool{
		repo:        repo,
		description: options.description,
	}
}

// loadInput is the schema for skill_load.
type loadInput struct {
	Skill          string   `json:"skill"`
	Docs           []string `json:"docs,omitempty"`
	IncludeAllDocs bool     `json:"include_all_docs,omitempty"`
}

// Declaration implements tool.Tool.
func (t *LoadTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        "skill_load",
		Description: t.description,
		InputSchema: &tool.Schema{
			Type:        "object",
			Description: "Load skill input",
			Required:    []string{"skill"},
			Properties: map[string]*tool.Schema{
				"skill": skillNameSchema(
					t.repo, "Skill name to load",
				),
				"docs": {
					Type: "array",
					Items: &tool.Schema{
						Type: "string",
					},
					Description: "Optional doc names to include (prefer few)",
				},
				"include_all_docs": {
					Type:        "boolean",
					Description: "Include all docs if true (use sparingly)",
				},
			},
		},
		OutputSchema: &tool.Schema{
			Type:        "string",
			Description: "Status message",
		},
	}
}

// Call validates and returns a message for user feedback.
func (t *LoadTool) Call(ctx context.Context, args []byte) (any, error) {
	var in loadInput
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("invalid args: %w", err)
	}
	if in.Skill == "" {
		return nil, fmt.Errorf("skill is required")
	}
	if t.repo != nil {
		// validate existence
		if _, err := skill.GetForContext(ctx, t.repo, in.Skill); err != nil {
			return nil, fmt.Errorf("unknown skill: %s", in.Skill)
		}
	}
	return fmt.Sprintf("loaded: %s", in.Skill), nil
}

// StateDelta builds delta keys to mark loaded skill and doc selection.
func (t *LoadTool) StateDelta(_ string, args []byte, _ []byte) map[string][]byte {
	delta, _ := t.stateDelta("", args)
	return delta
}

// StateDeltaForInvocation writes agent-scoped state for the invocation.
func (t *LoadTool) StateDeltaForInvocation(
	inv *agent.Invocation,
	toolCallID string,
	args []byte,
	resultJSON []byte,
) map[string][]byte {
	_ = toolCallID
	_ = resultJSON

	var agentName string
	if inv != nil {
		agentName = inv.AgentName
	}
	delta, skillName := t.stateDelta(agentName, args)
	return appendLoadedOrderStateDelta(
		inv,
		agentName,
		delta,
		skillName,
	)
}

func (t *LoadTool) stateDelta(
	agentName string,
	args []byte,
) (map[string][]byte, string) {
	var in loadInput
	if err := json.Unmarshal(args, &in); err != nil {
		log.Warnf("skill_load state parse failed: %v", err)
		return nil, ""
	}
	if in.Skill == "" {
		return nil, ""
	}
	delta := make(map[string][]byte)
	// Mark as loaded.
	k := skill.LoadedKey(agentName, in.Skill)
	delta[k] = []byte("1")
	// Docs selection
	if in.IncludeAllDocs {
		dk := skill.DocsKey(agentName, in.Skill)
		delta[dk] = []byte("*")
	} else if len(in.Docs) > 0 {
		dk := skill.DocsKey(agentName, in.Skill)
		b, err := json.Marshal(in.Docs)
		if err == nil {
			delta[dk] = b
		}
	}
	return delta, in.Skill
}

var _ tool.Tool = (*LoadTool)(nil)
var _ tool.CallableTool = (*LoadTool)(nil)
var _ stateDeltaProvider = (*LoadTool)(nil)

// ToolOrigin identifies the declaration source for context usage estimates.
func (*LoadTool) ToolOrigin() tool.Origin { return tool.OriginSkill }
