//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	appName   = "canceltool-demo"
	userID    = "demo-user"
	agentName = "assistant"
	toolName  = "slow_search"

	parallelToolCalls = 2
	toolDuration      = 150 * time.Millisecond
	cancelAfter       = 120 * time.Millisecond
	timeoutAfter      = 120 * time.Millisecond
)

type queryArgs struct {
	Keyword string `json:"keyword"`
}

func main() {
	if err := demoManagedCancel(); err != nil {
		fmt.Fprintf(os.Stderr, "managed cancel demo failed: %v\n", err)
		os.Exit(1)
	}
	if err := demoContextTimeout(); err != nil {
		fmt.Fprintf(os.Stderr, "context timeout demo failed: %v\n", err)
		os.Exit(1)
	}
}

func demoManagedCancel() error {
	fmt.Println("Demo 1: ManagedRunner.Cancel while parallel slow tools are in flight")
	r, toolDone := newDemoRunner()
	defer r.Close()

	managedRunner, ok := r.(runner.ManagedRunner)
	if !ok {
		return errors.New("runner does not implement runner.ManagedRunner")
	}

	const reqID = "req-cancel-during-tool"
	start := time.Now()
	eventCh, err := managedRunner.Run(
		context.Background(),
		userID,
		"session-managed-cancel",
		model.NewUserMessage("Check today's order and inventory status."),
		agent.WithRequestID(reqID),
	)
	if err != nil {
		return err
	}

	go func() {
		time.Sleep(cancelAfter)
		canceled := managedRunner.Cancel(reqID)
		fmt.Printf("  -> ManagedRunner.Cancel(%q) = %v at %s\n", reqID, canceled, time.Since(start).Round(time.Millisecond))
	}()

	count := drainEvents(eventCh)
	// Wait for in-flight tool goroutines to finish their post-cancel cleanup.
	waitTools(toolDone, parallelToolCalls)
	fmt.Printf("  -> event stream closed after %s (%d events)\n\n", time.Since(start).Round(time.Millisecond), count)
	return nil
}

func demoContextTimeout() error {
	fmt.Println("Demo 2: context.WithTimeout while parallel slow tools are in flight")
	r, toolDone := newDemoRunner()
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), timeoutAfter)
	defer cancel()

	start := time.Now()
	eventCh, err := r.Run(
		ctx,
		userID,
		"session-context-timeout",
		model.NewUserMessage("Check today's order and inventory status."),
		agent.WithRequestID("req-timeout-during-tool"),
	)
	if err != nil {
		return err
	}

	count := drainEvents(eventCh)
	waitTools(toolDone, parallelToolCalls)
	fmt.Printf(
		"  -> event stream closed after %s (%d events, ctx.Err=%v)\n",
		time.Since(start).Round(time.Millisecond),
		count,
		ctx.Err(),
	)
	return nil
}

func newDemoRunner() (runner.Runner, <-chan struct{}) {
	toolDone := make(chan struct{}, parallelToolCalls)
	slowSearchTool := function.NewFunctionTool(
		func(ctx context.Context, args queryArgs) (string, error) {
			defer func() {
				toolDone <- struct{}{}
			}()

			fmt.Printf("  [tool] %s(%q) started\n", toolName, args.Keyword)
			// Simulate an external HTTP/DB call that completes shortly after cancellation.
			time.Sleep(toolDuration)
			fmt.Printf("  [tool] %s(%q) finished (ctx.Err=%v)\n", toolName, args.Keyword, ctx.Err())
			return fmt.Sprintf("search result for %s", args.Keyword), nil
		},
		function.WithName(toolName),
		function.WithDescription("Simulate a slow external search service."),
	)

	ag := llmagent.New(
		agentName,
		llmagent.WithModel(newToolCallingModel()),
		llmagent.WithTools([]tool.Tool{slowSearchTool}),
		llmagent.WithEnableParallelTools(true),
	)
	return runner.NewRunner(appName, ag), toolDone
}

func waitTools(toolDone <-chan struct{}, n int) {
	for i := 0; i < n; i++ {
		<-toolDone
	}
}

func drainEvents(eventCh <-chan *event.Event) int {
	count := 0
	for evt := range eventCh {
		if evt == nil {
			continue
		}
		count++
	}
	return count
}

// toolCallingModel is a self-contained model.Model stub that issues two parallel
// slow_search tool calls on its first invocation so the example runs without API keys.
type toolCallingModel struct {
	calls atomic.Int32
}

func newToolCallingModel() *toolCallingModel {
	return &toolCallingModel{}
}

func (m *toolCallingModel) Info() model.Info {
	return model.Info{Name: "stub-tool-calling-model"}
}

func (m *toolCallingModel) GenerateContent(
	_ context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 1)
	if m.calls.Add(1) == 1 {
		ch <- &model.Response{
			Object:  model.ObjectTypeChatCompletion,
			Created: time.Now().Unix(),
			Done:    true,
			Choices: []model.Choice{
				{
					Index: 0,
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{
								ID:   "call-orders",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      toolName,
									Arguments: []byte(`{"keyword":"orders"}`),
								},
							},
							{
								ID:   "call-inventory",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      toolName,
									Arguments: []byte(`{"keyword":"inventory"}`),
								},
							},
						},
					},
				},
			},
		}
	} else {
		ch <- &model.Response{
			Object:  model.ObjectTypeChatCompletion,
			Created: time.Now().Unix(),
			Done:    true,
			Choices: []model.Choice{
				{
					Index: 0,
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "All checks completed.",
					},
				},
			},
		}
	}
	close(ch)
	return ch, nil
}
