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

// EstimateRequestTokens estimates the input token count of req using counter.
// Messages are counted in one range call when present. Visible tool
// declarations are then counted in sorted tool-name order. A nil request
// estimates zero tokens.
func EstimateRequestTokens(
	ctx context.Context,
	counter model.TokenCounter,
	req *model.Request,
) (int, error) {
	if req == nil {
		return 0, nil
	}
	tokens := 0
	if len(req.Messages) > 0 {
		messageTokens, err := counter.CountTokensRange(
			ctx,
			req.Messages,
			0,
			len(req.Messages),
		)
		if err != nil {
			return 0, err
		}
		tokens = messageTokens
	}
	names := make([]string, 0, len(req.Tools))
	for name := range req.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var decl *tool.Declaration
		if t := req.Tools[name]; t != nil {
			decl = t.Declaration()
		}
		toolTokens, err := CountToolDeclarationTokens(ctx, counter, name, decl)
		if err != nil {
			return 0, err
		}
		tokens += toolTokens
	}
	return tokens, nil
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
	return tokens, nil
}
