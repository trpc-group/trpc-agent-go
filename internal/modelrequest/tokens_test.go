//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package modelrequest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type recordingCounter struct {
	rangeCalls int
	rangeEnd   int
	messages   []model.Message
	rangeErr   error
	singleErr  error
	perCall    int
}

func (c *recordingCounter) CountTokens(_ context.Context, message model.Message) (int, error) {
	if c.singleErr != nil {
		return 0, c.singleErr
	}
	c.messages = append(c.messages, message)
	if c.perCall > 0 {
		return c.perCall, nil
	}
	return len(message.Content), nil
}

func (c *recordingCounter) CountTokensRange(
	_ context.Context,
	messages []model.Message,
	start, end int,
) (int, error) {
	c.rangeCalls++
	c.rangeEnd = end
	if c.rangeErr != nil {
		return 0, c.rangeErr
	}
	total := 0
	for _, message := range messages[start:end] {
		total += len(message.Content)
	}
	return total, nil
}

type declarationTool struct {
	declaration *tool.Declaration
}

func (t *declarationTool) Declaration() *tool.Declaration { return t.declaration }

func TestEstimateRequestTokensNilRequest(t *testing.T) {
	counter := &recordingCounter{}
	tokens, err := EstimateRequestTokens(context.Background(), counter, nil)
	require.NoError(t, err)
	require.Zero(t, tokens)
	require.Zero(t, counter.rangeCalls)
	require.Empty(t, counter.messages)
}

func TestEstimateRequestTokensMessagesAndTools(t *testing.T) {
	counter := &recordingCounter{perCall: 1}
	req := &model.Request{
		Messages: []model.Message{
			model.NewUserMessage("hello"),
			model.NewSystemMessage("world"),
		},
		Tools: map[string]tool.Tool{
			"zeta":  &declarationTool{declaration: &tool.Declaration{Name: "zeta", Description: "z"}},
			"alpha": &declarationTool{declaration: &tool.Declaration{Name: "alpha", Description: "a"}},
		},
	}
	tokens, err := EstimateRequestTokens(context.Background(), counter, req)
	require.NoError(t, err)
	require.Equal(t, 1, counter.rangeCalls, "messages must be counted in one range call")
	require.Equal(t, 2, counter.rangeEnd)
	require.Equal(t, 10+2, tokens, "messages plus one token per tool declaration")

	require.Len(t, counter.messages, 2)
	require.Contains(t, counter.messages[0].Content, `"name":"alpha"`)
	require.Contains(t, counter.messages[1].Content, `"name":"zeta"`,
		"tool declarations are counted in sorted name order")
}

func TestEstimateRequestInputBreakdown(t *testing.T) {
	counter := &recordingCounter{perCall: 1}
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("hello")},
		Tools: map[string]tool.Tool{
			"alpha": &declarationTool{declaration: &tool.Declaration{Name: "alpha"}},
			"zeta":  &declarationTool{declaration: &tool.Declaration{Name: "zeta"}},
		},
	}
	estimate, err := EstimateRequestInput(context.Background(), counter, req)
	require.NoError(t, err)
	require.Equal(t, 5, estimate.MessageTokens)
	require.Equal(t, 2, estimate.ToolTokens)
	require.Equal(t, 7, estimate.TotalTokens)

	tools, err := EstimateToolDeclarationsTokens(context.Background(), counter, nil)
	require.NoError(t, err)
	require.Zero(t, tools)
}

func TestEstimateRequestTokensFallsBackToToolName(t *testing.T) {
	counter := &recordingCounter{}
	req := &model.Request{
		Tools: map[string]tool.Tool{
			"nilTool":  nil,
			"nilDecl":  &declarationTool{},
			"withDecl": &declarationTool{declaration: &tool.Declaration{Name: "withDecl", Description: "d"}},
		},
	}
	tokens, err := EstimateRequestTokens(context.Background(), counter, req)
	require.NoError(t, err)
	require.Len(t, counter.messages, 3)
	require.Equal(t, `"nilDecl"`, counter.messages[0].Content)
	require.Equal(t, `"nilTool"`, counter.messages[1].Content)
	require.Contains(t, counter.messages[2].Content, `"name":"withDecl"`)
	require.Equal(t, len(`"nilDecl"`)+len(`"nilTool"`)+len(counter.messages[2].Content), tokens)
}

func TestEstimateRequestTokensErrors(t *testing.T) {
	rangeErr := errors.New("range failed")
	_, err := EstimateRequestTokens(context.Background(), &recordingCounter{rangeErr: rangeErr}, &model.Request{
		Messages: []model.Message{model.NewUserMessage("hello")},
	})
	require.ErrorIs(t, err, rangeErr)

	decl := &declarationTool{declaration: &tool.Declaration{
		Name: "bad",
		InputSchema: &tool.Schema{
			Type:                 "object",
			AdditionalProperties: make(chan int),
		},
	}}
	_, err = EstimateRequestTokens(context.Background(), &recordingCounter{}, &model.Request{
		Tools: map[string]tool.Tool{"bad": decl},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), `marshal tool declaration "bad"`)

	countErr := errors.New("count failed")
	validDecl := &tool.Declaration{Name: "x"}
	_, err = CountToolDeclarationTokens(context.Background(), &recordingCounter{singleErr: countErr}, "x", validDecl)
	require.ErrorIs(t, err, countErr)
	require.Contains(t, err.Error(), `count tool declaration "x"`)
}

func TestCountToolDeclarationTokensUsesJSONSystemMessage(t *testing.T) {
	counter := &recordingCounter{}
	decl := &tool.Declaration{Name: "lookup", Description: strings.Repeat("d", 12)}
	tokens, err := CountToolDeclarationTokens(context.Background(), counter, "lookup", decl)
	require.NoError(t, err)
	require.Len(t, counter.messages, 1)
	require.Equal(t, model.RoleSystem, counter.messages[0].Role)
	require.Equal(t, len(counter.messages[0].Content), tokens)
}
