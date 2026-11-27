//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package clienthelper contains small helpers shared by agent-specific examples.
package clienthelper

import (
	"context"
	"fmt"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent/acpagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

// StringListFlag collects repeated string flag values.
type StringListFlag []string

// String implements flag.Value.
func (f *StringListFlag) String() string {
	return strings.Join(*f, " ")
}

// Set implements flag.Value.
func (f *StringListFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

// SelectAgentAuth selects the first advertised Agent Auth method.
func SelectAgentAuth(
	_ context.Context,
	challenge acpagent.AuthChallenge,
) (acpagent.AuthSelection, error) {
	for _, method := range challenge.Methods {
		if method.Type == acpagent.AuthMethodTypeAgent {
			return acpagent.AuthSelection{MethodID: method.ID}, nil
		}
	}
	return acpagent.AuthSelection{}, fmt.Errorf(
		"no agent authentication method is available for %s",
		challenge.Operation,
	)
}

// RunOnce sends one prompt and prints the resulting events.
func RunOnce(
	ctx context.Context,
	r runner.Runner,
	userID string,
	sessionID string,
	prompt string,
) error {
	events, err := r.Run(ctx, userID, sessionID, model.NewUserMessage(prompt))
	if err != nil {
		return err
	}
	for evt := range events {
		if evt == nil {
			continue
		}
		if evt.Error != nil {
			fmt.Printf("Error: %s (%s)\n", evt.Error.Message, evt.Error.Type)
			continue
		}
		PrintToolCall(evt)
		if evt.IsFinalResponse() && len(evt.Choices) > 0 {
			fmt.Printf("Assistant: %s\n", strings.TrimSpace(evt.Choices[0].Message.Content))
		}
	}
	return nil
}

// PrintToolCall prints tool calls from one response event.
func PrintToolCall(evt *event.Event) {
	if !evt.IsToolCallResponse() || len(evt.Choices) == 0 {
		return
	}
	for _, call := range evt.Choices[0].Message.ToolCalls {
		arguments := strings.TrimSpace(string(call.Function.Arguments))
		if arguments == "" {
			fmt.Printf("Tool call: %s\n", call.Function.Name)
			continue
		}
		fmt.Printf("Tool call: %s args=%s\n", call.Function.Name, arguments)
	}
}
