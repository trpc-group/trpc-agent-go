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
	"sync"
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
	cancelAfterStart  = 30 * time.Millisecond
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
	r, tracker := newDemoRunner()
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

	cancelWaitCtx, stopCancelWait := context.WithCancel(context.Background())
	defer stopCancelWait()
	go func() {
		if !tracker.waitStarted(cancelWaitCtx, parallelToolCalls) {
			return
		}
		timer := time.NewTimer(cancelAfterStart)
		defer timer.Stop()
		select {
		case <-timer.C:
			canceled := managedRunner.Cancel(reqID)
			fmt.Printf(
				"  -> ManagedRunner.Cancel(%q) = %v at %s\n",
				reqID,
				canceled,
				time.Since(start).Round(time.Millisecond),
			)
		case <-cancelWaitCtx.Done():
		}
	}()

	count := drainEvents(eventCh)
	streamClosedAfter := time.Since(start).Round(time.Millisecond)
	stopCancelWait()
	// Wait only for tool callbacks that actually started to finish post-cancel cleanup.
	completed := tracker.waitInFlight()
	fmt.Printf(
		"  -> event stream closed after %s (%d events); %d in-flight tool(s) finished by %s\n\n",
		streamClosedAfter,
		count,
		completed,
		time.Since(start).Round(time.Millisecond),
	)
	return nil
}

func demoContextTimeout() error {
	fmt.Println("Demo 2: context.WithTimeout while parallel slow tools are in flight")
	r, tracker := newDemoRunner()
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
	streamClosedAfter := time.Since(start).Round(time.Millisecond)
	completed := tracker.waitInFlight()
	fmt.Printf(
		"  -> event stream closed after %s (%d events, ctx.Err=%v); %d in-flight tool(s) finished by %s\n",
		streamClosedAfter,
		count,
		ctx.Err(),
		completed,
		time.Since(start).Round(time.Millisecond),
	)
	return nil
}

func newDemoRunner() (runner.Runner, *toolTracker) {
	tracker := newToolTracker(parallelToolCalls)
	slowSearchTool := function.NewFunctionTool(
		func(ctx context.Context, args queryArgs) (string, error) {
			tracker.onStart()
			defer tracker.onDone()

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
	return runner.NewRunner(appName, ag), tracker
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

type toolTracker struct {
	mu        sync.Mutex
	started   int
	done      int
	notifyCh  chan struct{}
	startedCh chan struct{}
}

func newToolTracker(expected int) *toolTracker {
	return &toolTracker{
		notifyCh:  make(chan struct{}, 1),
		startedCh: make(chan struct{}, expected),
	}
}

func (t *toolTracker) onStart() {
	t.mu.Lock()
	t.started++
	t.mu.Unlock()
	select {
	case t.startedCh <- struct{}{}:
	default:
	}
}

func (t *toolTracker) onDone() {
	t.mu.Lock()
	t.done++
	t.mu.Unlock()
	select {
	case t.notifyCh <- struct{}{}:
	default:
	}
}

func (t *toolTracker) waitStarted(ctx context.Context, n int) bool {
	for i := 0; i < n; i++ {
		select {
		case <-t.startedCh:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

func (t *toolTracker) waitInFlight() int {
	for {
		t.mu.Lock()
		pending := t.started - t.done
		completed := t.done
		t.mu.Unlock()
		if pending <= 0 {
			return completed
		}
		<-t.notifyCh
	}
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
