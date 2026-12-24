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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type recordingCounter struct {
	messages  []model.Message
	singleErr error
	perCall   int
}

func (c *recordingCounter) CountTokens(_ context.Context, message model.Message) (int, error) {
	if c.singleErr != nil {
		return 0, c.singleErr
	}
	c.messages = append(c.messages, message)
	if c.perCall != 0 {
		return c.perCall, nil
	}
	return len(message.Content), nil
}

func (c *recordingCounter) CountTokensRange(
	context.Context,
	[]model.Message,
	int,
	int,
) (int, error) {
	return 0, nil
}

func TestCountToolDeclarationTokensUsesJSONSystemMessage(t *testing.T) {
	counter := &recordingCounter{}
	decl := &tool.Declaration{Name: "lookup", Description: strings.Repeat("d", 12)}
	tokens, err := CountToolDeclarationTokens(context.Background(), counter, "lookup", decl)
	require.NoError(t, err)
	require.Len(t, counter.messages, 1)
	require.Equal(t, model.RoleSystem, counter.messages[0].Role)
	require.Contains(t, counter.messages[0].Content, "lookup")
	require.Equal(t, len(counter.messages[0].Content), tokens)
}

func TestCountToolDeclarationTokensNilDeclarationUsesName(t *testing.T) {
	counter := &recordingCounter{}
	tokens, err := CountToolDeclarationTokens(context.Background(), counter, "search", nil)
	require.NoError(t, err)
	require.Len(t, counter.messages, 1)
	require.Equal(t, `"search"`, counter.messages[0].Content)
	require.Equal(t, len(counter.messages[0].Content), tokens)
}

func TestCountToolDeclarationTokensErrors(t *testing.T) {
	bad := &tool.Declaration{
		Name: "bad",
		InputSchema: &tool.Schema{
			Type:                 "object",
			AdditionalProperties: make(chan int),
		},
	}
	_, err := CountToolDeclarationTokens(context.Background(), &recordingCounter{}, "bad", bad)
	require.Error(t, err)
	require.Contains(t, err.Error(), "marshal tool declaration")
	require.Contains(t, err.Error(), "bad")

	countErr := fmt.Errorf("count failed")
	_, err = CountToolDeclarationTokens(context.Background(), &recordingCounter{singleErr: countErr}, "x", &tool.Declaration{Name: "x"})
	require.ErrorIs(t, err, countErr)
	require.Contains(t, err.Error(), "count tool declaration")

	_, err = CountToolDeclarationTokens(context.Background(), &recordingCounter{perCall: -1}, "x", &tool.Declaration{Name: "x"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "negative token count")
}
