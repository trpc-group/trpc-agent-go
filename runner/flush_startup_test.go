//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
)

type startupFlushChildAgent struct{}

func (startupFlushChildAgent) Info() agent.Info {
	return agent.Info{Name: "startup-flush-child"}
}

func (startupFlushChildAgent) SubAgents() []agent.Agent {
	return nil
}

func (startupFlushChildAgent) FindSubAgent(string) agent.Agent {
	return nil
}

func (startupFlushChildAgent) Tools() []tool.Tool {
	return nil
}

func (startupFlushChildAgent) Run(context.Context, *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 1)
	ch <- &event.Event{
		Response: &model.Response{
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("child")}},
		},
	}
	close(ch)
	return ch, nil
}

type startupFlushParentAgent struct {
	child agent.Agent
}

func (a startupFlushParentAgent) Info() agent.Info {
	return agent.Info{Name: "startup-flush-parent"}
}

func (startupFlushParentAgent) SubAgents() []agent.Agent {
	return nil
}

func (startupFlushParentAgent) FindSubAgent(string) agent.Agent {
	return nil
}

func (startupFlushParentAgent) Tools() []tool.Tool {
	return nil
}

func (a startupFlushParentAgent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	if _, err := agenttool.NewTool(a.child).Call(
		agenttool.WithStartupSessionSnapshot(agent.NewInvocationContext(ctx, inv)),
		[]byte(`{"request":"work"}`),
	); err != nil {
		return nil, err
	}
	ch := make(chan *event.Event, 1)
	ch <- &event.Event{
		InvocationID: inv.InvocationID,
		Author:       inv.AgentName,
		Response: &model.Response{
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("parent")}},
		},
	}
	close(ch)
	return ch, nil
}

func TestRunner_SynchronousStartupAgentToolCallDoesNotDeadlockOnFlush(t *testing.T) {
	r := runner.NewRunner(
		"flush-startup",
		startupFlushParentAgent{child: startupFlushChildAgent{}},
	)
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	events, err := r.Run(ctx, "user", "session", model.NewUserMessage("start"))
	require.NoError(t, err)

	var content string
	for evt := range events {
		if evt != nil && evt.Response != nil {
			for _, choice := range evt.Choices {
				content += choice.Message.Content
			}
		}
	}
	require.Equal(t, "parent", content)
	require.NoError(t, ctx.Err())
}

type startupFlushAsyncChildAgent struct{}

func (startupFlushAsyncChildAgent) Info() agent.Info {
	return agent.Info{Name: "startup-flush-async-child"}
}

func (startupFlushAsyncChildAgent) SubAgents() []agent.Agent { return nil }
func (startupFlushAsyncChildAgent) FindSubAgent(string) agent.Agent {
	return nil
}
func (startupFlushAsyncChildAgent) Tools() []tool.Tool { return nil }

func (startupFlushAsyncChildAgent) Run(
	_ context.Context,
	inv *agent.Invocation,
) (<-chan *event.Event, error) {
	seen := 0
	if inv.Session != nil {
		seen = len(inv.Session.GetEvents())
	}
	ch := make(chan *event.Event, 1)
	ch <- &event.Event{
		Response: &model.Response{
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("seen=" + strconv.Itoa(seen))}},
		},
	}
	close(ch)
	return ch, nil
}

type startupFlushAsyncParentAgent struct {
	child   agent.Agent
	started chan struct{}
	release chan struct{}
}

func (a startupFlushAsyncParentAgent) Info() agent.Info {
	return agent.Info{Name: "startup-flush-async-parent"}
}
func (startupFlushAsyncParentAgent) SubAgents() []agent.Agent { return nil }
func (startupFlushAsyncParentAgent) FindSubAgent(string) agent.Agent {
	return nil
}
func (startupFlushAsyncParentAgent) Tools() []tool.Tool { return nil }

func (a startupFlushAsyncParentAgent) Run(
	ctx context.Context,
	inv *agent.Invocation,
) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 3)
	ch <- &event.Event{
		InvocationID: inv.InvocationID,
		Author:       inv.AgentName,
		Response: &model.Response{
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("buffered")}},
		},
	}
	done := make(chan string, 1)
	go func() {
		close(a.started)
		result, err := agenttool.NewTool(a.child).Call(
			agent.NewInvocationContext(ctx, inv),
			[]byte(`{"request":"work"}`),
		)
		if err != nil {
			done <- "error"
			return
		}
		done <- result.(string)
	}()
	<-a.release
	go func() {
		ch <- &event.Event{
			InvocationID: inv.InvocationID,
			Author:       inv.AgentName,
			Response: &model.Response{
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage(<-done)}},
			},
		}
		close(ch)
	}()
	return ch, nil
}

func TestRunner_AsyncStartupAgentToolCallSeesBufferedHistory(t *testing.T) {
	parent := startupFlushAsyncParentAgent{
		child:   startupFlushAsyncChildAgent{},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	r := runner.NewRunner(
		"flush-startup-async",
		parent,
	)
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	type runResult struct {
		events <-chan *event.Event
		err    error
	}
	resultCh := make(chan runResult, 1)
	go func() {
		events, err := r.Run(ctx, "user", "session", model.NewUserMessage("start"))
		resultCh <- runResult{events: events, err: err}
	}()
	<-parent.started
	close(parent.release)
	result := <-resultCh
	events, err := result.events, result.err
	require.NoError(t, err)
	var content string
	for evt := range events {
		if evt != nil && evt.Response != nil {
			for _, choice := range evt.Choices {
				content += choice.Message.Content
			}
		}
	}
	require.Contains(t, content, "seen=2")
}
