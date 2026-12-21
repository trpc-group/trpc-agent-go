//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package processor

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/contextusage"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/skill"
)

type usageModel struct{ model.Model }

func (usageModel) Info() model.Info { return model.Info{Name: "test"} }

func observeSegments(inv *agent.Invocation, req *model.Request) (context.Context, func() map[string]int) {
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	counts := make(map[string]int)
	agent.WithContextWindowUsage(counter, func(_ context.Context, u agent.ContextWindowUsage) {
		for _, part := range u.Segments {
			counts[part.Source+"/"+part.Name] += part.EstimatedTokens
		}
	})(&inv.RunOptions)
	ctx, meter := contextusage.Start(context.Background(), inv, req, false)
	return ctx, func() map[string]int {
		meter.Prepare(ctx, inv, usageModel{})
		meter.Finish(ctx)
		return counts
	}
}

func TestContextWindowSkillWrites(t *testing.T) {
	repo := &mockRepo{
		sums: []skill.Summary{{Name: "calc", Description: "math"}, {Name: "file", Description: "files"}},
		full: map[string]*skill.Skill{
			"calc": {Body: "compute", Docs: []skill.Doc{{Path: "help.md", Content: "examples"}}},
			"file": {Body: "read"},
		},
	}
	inv := &agent.Invocation{AgentName: "a", Session: &session.Session{State: session.StateMap{
		skill.LoadedKey("a", "calc"): []byte("1"), skill.DocsKey("a", "calc"): []byte("*"),
		skill.LoadedKey("a", "file"): []byte("1"),
	}}}
	req := &model.Request{}
	ctx, finish := observeSegments(inv, req)
	p := NewSkillsRequestProcessor(repo, WithSkillLoadMode(SkillLoadModeSession))
	p.ProcessRequest(ctx, inv, req, nil)
	p.injectOverview(ctx, inv, req, repo) // Already merged: no second contribution.
	counts := finish()
	require.Positive(t, counts["skills_overview/calc"])
	require.Positive(t, counts["skills_overview/file"])
	require.Positive(t, counts["skills_overview/"])
	require.Greater(t, counts["skills_loaded/calc"], len("compute")+len("examples"))
	require.Positive(t, counts["skills_loaded/file"])
	text := req.Messages[0].Content
	require.Contains(t, text, "examples")
	loadedAt := strings.Index(text, "\n[Loaded] calc")
	require.Positive(t, loadedAt)
	require.Equal(t, loadedAt-len("\n\n"),
		counts["skills_overview/"]+counts["skills_overview/calc"]+counts["skills_overview/file"])
	require.Equal(t, len(text)-loadedAt,
		counts["skills_loaded/calc"]+counts["skills_loaded/file"])
}

func TestContextWindowSkillOverviewBoundaries(t *testing.T) {
	repo := &mockRepo{sums: []skill.Summary{{Name: "first"}, {Name: "hidden", Description: "omitted"}}}
	p := NewSkillsRequestProcessor(repo, WithMaxOverviewSkills(1), WithSkillsProtocolGuidance("protocol"))
	inv := &agent.Invocation{Session: &session.Session{}}
	req := &model.Request{}
	ctx, finish := observeSegments(inv, req)
	p.ProcessRequest(ctx, inv, req, nil)
	counts := finish()
	require.Positive(t, counts["skills_overview/first"])
	require.Zero(t, counts["skills_overview/hidden"])
	require.NotContains(t, req.Messages[0].Content, "omitted")

	inv.RunOptions.AvailableSkillsRenderer = func(context.Context, agent.AvailableSkillsRenderRequest) string {
		return "- first: arbitrary custom text"
	}
	req = &model.Request{}
	ctx, finish = observeSegments(inv, req)
	p.ProcessRequest(ctx, inv, req, nil)
	counts = finish()
	require.Equal(t, len(req.Messages[0].Content), counts["skills_overview/"])
	require.Zero(t, counts["skills_overview/first"])
}

func TestContextWindowToolResultsAndMaterializedSkills(t *testing.T) {
	repo := &mockRepo{full: map[string]*skill.Skill{"calc": {Body: "compute"}, "file": {Body: "read"}}}
	inv := &agent.Invocation{AgentName: "a", Session: &session.Session{State: session.StateMap{
		skill.LoadedKey("a", "calc"): []byte("1"), skill.LoadedKey("a", "file"): []byte("1"),
	}}}
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("question"),
		model.NewToolMessage("one", "lookup", "abc"),
		model.NewToolMessage("two", "lookup", "de"),
		model.NewToolMessage("three", skillToolLoad, "loaded: calc"),
	}}
	ctx, finish := observeSegments(inv, req)
	contextusage.Conversation(ctx, req, "history", req.Messages)
	p := NewSkillsToolResultRequestProcessor(repo, WithSkillsToolResultLoadMode(SkillLoadModeSession))
	p.ProcessRequest(ctx, inv, req, nil)
	counts := finish()
	require.Equal(t, len("question"), counts["history/"])
	require.Equal(t, len("abcde"), counts["tool_result/lookup"])
	require.Zero(t, counts["tool_result/skill_load"])
	require.Positive(t, counts["skills_loaded/file"])
	require.Positive(t, counts["skills_loaded/calc"])
	var total, attributed int
	for _, msg := range req.Messages {
		total += len(msg.Content)
	}
	for _, n := range counts {
		attributed += n
	}
	require.Equal(t, total, attributed)
}

func TestContextWindowProjectedInputBeforeToolRound(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationMessage(model.NewUserMessage("hello")),
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationRunOptions(agent.NewRunOptions(agent.WithRequestID("request"))))
	assistant := model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{
		{ID: "one", Function: model.FunctionDefinitionParam{Name: "lookup"}},
	}}
	for _, msg := range []model.Message{inv.Message, assistant, model.NewToolMessage("one", "", "result")} {
		evt := event.NewResponseEvent(inv.InvocationID, "agent", &model.Response{
			Done: true, Choices: []model.Choice{{Message: msg}},
		})
		evt.RequestID = inv.RunOptions.RequestID
		inv.Session.Events = append(inv.Session.Events, *evt)
	}
	req := &model.Request{}
	ctx, finish := observeSegments(inv, req)
	NewContentRequestProcessor().ProcessRequest(ctx, inv, req, nil)
	counts := finish()
	require.Equal(t, len("hello"), counts["current_input/"])
	require.Equal(t, len("result"), counts["tool_result/lookup"])
	require.Equal(t, len("onelookup"), counts["history/"])
}

func TestContextWindowToolResultWithoutName(t *testing.T) {
	call := model.ToolCall{ID: "id", Function: model.FunctionDefinitionParam{Name: "search"}}
	req := &model.Request{Messages: []model.Message{
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{call}},
		model.NewToolMessage("id", "", "answer"),
		model.NewToolMessage("unknown", "", "other"),
		model.NewUserMessage("next"),
	}}
	ctx, finish := observeSegments(&agent.Invocation{}, req)
	contextusage.Conversation(ctx, req, "history", req.Messages)
	counts := finish()
	require.Equal(t, len("answer"), counts["tool_result/search"])
	require.Equal(t, len("other"), counts["tool_result/"])
	require.Equal(t, len(call.ID)+len(call.Function.Name)+len("next"), counts["history/"])
}
