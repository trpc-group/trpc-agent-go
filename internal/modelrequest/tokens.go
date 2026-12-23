//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package modelrequest shares input estimates across context observation and summarization.
package modelrequest

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// RequestTokenEstimate breaks down the local estimate of a model-visible
// request. MessageTokens counts messages in one range call. ToolTokens counts
// visible tool declarations in sorted tool-name order. Nil requests and empty
// fields estimate zero tokens.
type RequestTokenEstimate struct {
	MessageTokens int
	ToolTokens    int
	TotalTokens   int
}

// EstimateRequestInput estimates the messages and tool declarations of req.
// The total is the sum of both parts.
func EstimateRequestInput(
	ctx context.Context,
	counter model.TokenCounter,
	req *model.Request,
) (RequestTokenEstimate, error) {
	if req == nil {
		return RequestTokenEstimate{}, nil
	}
	var estimate RequestTokenEstimate
	if len(req.Messages) > 0 {
		messageTokens, err := counter.CountTokensRange(
			ctx,
			req.Messages,
			0,
			len(req.Messages),
		)
		if err != nil {
			return RequestTokenEstimate{}, err
		}
		estimate.MessageTokens = messageTokens
	}
	toolTokens, err := EstimateToolDeclarationsTokens(ctx, counter, req.Tools)
	if err != nil {
		return RequestTokenEstimate{}, err
	}
	estimate.ToolTokens = toolTokens
	estimate.TotalTokens = estimate.MessageTokens + toolTokens
	return estimate, nil
}

// EstimateToolDeclarationsTokens estimates the tokens of visible tool
// declarations in sorted tool-name order.
func EstimateToolDeclarationsTokens(
	ctx context.Context,
	counter model.TokenCounter,
	tools map[string]tool.Tool,
) (int, error) {
	if len(tools) == 0 {
		return 0, nil
	}
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	total := 0
	for _, name := range names {
		var decl *tool.Declaration
		if t := tools[name]; t != nil {
			decl = t.Declaration()
		}
		toolTokens, err := CountToolDeclarationTokens(ctx, counter, name, decl)
		if err != nil {
			return 0, err
		}
		total += toolTokens
	}
	return total, nil
}

// EstimateRequestTokens estimates the input token count of req using counter.
// It is equivalent to EstimateRequestInput(...).TotalTokens.
func EstimateRequestTokens(
	ctx context.Context,
	counter model.TokenCounter,
	req *model.Request,
) (int, error) {
	estimate, err := EstimateRequestInput(ctx, counter, req)
	if err != nil {
		return 0, err
	}
	return estimate.TotalTokens, nil
}

// CountToolDeclarationTokens estimates the tokens of one tool declaration as a
// system message. A nil declaration contributes the tool's name.
func CountToolDeclarationTokens(
	ctx context.Context,
	counter model.TokenCounter,
	name string,
	decl *tool.Declaration,
) (int, error) {
	var declaration any = name
	if decl != nil {
		declaration = decl
	}
	encoded, err := json.Marshal(declaration)
	if err != nil {
		return 0, fmt.Errorf("marshal tool declaration %q: %w", name, err)
	}
	tokens, err := counter.CountTokens(ctx, model.NewSystemMessage(string(encoded)))
	if err != nil {
		return 0, fmt.Errorf("count tool declaration %q: %w", name, err)
	}
	if tokens < 0 {
		return 0, fmt.Errorf("negative token count for tool declaration %q", name)
	}
	return tokens, nil
}
