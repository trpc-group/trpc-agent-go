//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// gatedFinalModel blocks each call until release is closed, then answers with
// a final assistant response (no tool calls).
type gatedFinalModel struct {
	requests chan *model.Request
	release  chan struct{}
}

func (*gatedFinalModel) Info() model.Info { return model.Info{Name: "gated-final"} }

func (m *gatedFinalModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.requests <- req
	select {
	case <-m.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	out := make(chan *model.Response, 1)
	out <- &model.Response{
		Object: model.ObjectTypeChatCompletion,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role:    model.RoleAssistant,
				Content: "final",
			},
		}},
	}
	close(out)
	return out, nil
}

// A follow-up accepted while the last model call is running must be consumed,
// not dropped when that call returns the final response.
func TestRunner_SteerAcceptedDuringFinalModelCallIsConsumed(t *testing.T) {
	const followUp = "follow-up"
	m := &gatedFinalModel{
		requests: make(chan *model.Request, 4),
		release:  make(chan struct{}),
	}
	r := NewRunner("steer-final", llmagent.New("agent", llmagent.WithModel(m)))
	defer r.Close()

	events, err := r.Run(
		context.Background(),
		"user",
		"session",
		model.NewUserMessage("first"),
		agent.WithRequestID("req"),
	)
	require.NoError(t, err)

	<-m.requests
	require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage(followUp)))
	close(m.release)

	consumed := false
	for ev := range events {
		if ev.Response == nil {
			continue
		}
		for _, c := range ev.Choices {
			if c.Message.Role == model.RoleUser && c.Message.Content == followUp {
				consumed = true
			}
		}
	}
	require.True(t, consumed, "accepted follow-up never produced a user event")

	// The follow-up triggered a second model call that saw it.
	require.Len(t, m.requests, 1)
	second := <-m.requests
	last := second.Messages[len(second.Messages)-1]
	require.Equal(t, model.RoleUser, last.Role)
	require.Equal(t, followUp, last.Content)

	// After the run ends the request is gone, so later enqueues are rejected.
	require.Error(t, EnqueueUserMessage(r, "req", model.NewUserMessage("late")))
}

// With nothing queued, the run still ends right after the final response.
func TestRunner_FinalResponseWithEmptySteerQueueEndsRun(t *testing.T) {
	m := &gatedFinalModel{
		requests: make(chan *model.Request, 4),
		release:  make(chan struct{}),
	}
	close(m.release)
	r := NewRunner("steer-empty", llmagent.New("agent", llmagent.WithModel(m)))
	defer r.Close()

	events, err := r.Run(
		context.Background(),
		"user",
		"session",
		model.NewUserMessage("first"),
		agent.WithRequestID("req"),
	)
	require.NoError(t, err)
	for range events {
	}
	require.Len(t, m.requests, 1)
}
