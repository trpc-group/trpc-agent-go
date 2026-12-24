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

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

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
