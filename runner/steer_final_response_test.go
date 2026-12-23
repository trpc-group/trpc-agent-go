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
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
)

// gatedFinalModel blocks each call until release is closed, then answers with
// a final assistant response (no tool calls). With respErr set, the final
// response carries that error instead, the way a provider reports an error
// inside a successful HTTP reply.
type gatedFinalModel struct {
	requests chan *model.Request
	release  chan struct{}
	respErr  *model.ResponseError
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
	if m.respErr != nil {
		out <- &model.Response{
			Object: model.ObjectTypeChatCompletion,
			Done:   true,
			Error:  m.respErr,
		}
		close(out)
		return out, nil
	}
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

// collectSteerRun drains events and reports whether the follow-up was consumed
// and how many runner completion events were emitted.
func collectSteerRun(events <-chan *event.Event, followUp string) (consumed bool, completions int) {
	for ev := range events {
		if ev.Response == nil {
			continue
		}
		if ev.Object == model.ObjectTypeRunnerCompletion {
			completions++
		}
		for _, c := range ev.Choices {
			if c.Message.Role == model.RoleUser && c.Message.Content == followUp {
				consumed = true
			}
		}
	}
	return consumed, completions
}

// A final response that carries a model error ends the run, even with a
// follow-up queued: the follow-up must not trigger another model call.
func TestRunner_SteerQueuedDuringTerminalErrorIsNotConsumed(t *testing.T) {
	const followUp = "follow-up"
	m := &gatedFinalModel{
		requests: make(chan *model.Request, 4),
		release:  make(chan struct{}),
		respErr:  &model.ResponseError{Type: "api_error", Message: "upstream failed"},
	}
	r := NewRunner("steer-error", llmagent.New("agent", llmagent.WithModel(m)))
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

	consumed, completions := collectSteerRun(events, followUp)
	require.False(t, consumed, "follow-up was consumed after a terminal error")
	require.Equal(t, 1, completions)
	require.Empty(t, m.requests, "model was called again after a terminal error")
}

// Hold the stream open after yield returns so the hook can rewrite the event
// before the flow decides whether to consume the queued follow-up.
type steerErrorStream struct {
	sequentialModel
	runner    Runner
	yielded   chan struct{}
	rewritten chan struct{}
}

func (m *steerErrorStream) GenerateContentIter(
	ctx context.Context,
	req *model.Request,
) (model.Seq[*model.Response], error) {
	responses, err := m.GenerateContent(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := EnqueueUserMessage(m.runner, "req", model.NewUserMessage("follow-up")); err != nil {
		return nil, err
	}
	return func(yield func(*model.Response) bool) {
		if !yield(<-responses) {
			return
		}
		close(m.yielded)
		select {
		case <-m.rewritten:
		case <-ctx.Done():
		}
	}, nil
}

func TestRunner_SteerStopsOnTerminalErrorRewrittenByOnEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m := &steerErrorStream{
		sequentialModel: sequentialModel{
			name: "steer-error",
			responses: []*model.Response{{
				ID:     "failed",
				Object: model.ObjectTypeChatCompletion,
				Done:   true,
				Error:  &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "upstream failed"},
			}},
		},
		yielded:   make(chan struct{}),
		rewritten: make(chan struct{}),
	}
	display := &testPlugin{
		name: "display-fallback",
		reg: func(registry *plugin.Registry) {
			registry.OnEvent(func(
				ctx context.Context,
				_ *agent.Invocation,
				e *event.Event,
			) (*event.Event, error) {
				if !e.IsTerminalError() || e.Response.ID != "failed" {
					return e, nil
				}
				select {
				case <-m.yielded:
				case <-ctx.Done():
					return e, ctx.Err()
				}
				if e.Choices != nil {
					t.Error("expected the original nil choices before the rewrite")
				}
				e.Error = nil
				e.Choices = []model.Choice{{Message: model.NewAssistantMessage("unavailable")}}
				close(m.rewritten)
				return e, nil
			})
		},
	}
	m.runner = NewRunner("app", llmagent.New("agent", llmagent.WithModel(m)), WithPlugins(display))
	defer m.runner.Close()
	events, err := m.runner.Run(
		ctx, "user", "session", model.NewUserMessage("first"), agent.WithRequestID("req"),
	)
	require.NoError(t, err)
	var messages []string
	var completions int
	for e := range events {
		if e.IsRunnerCompletion() {
			completions++
		} else if e.Response != nil {
			for _, choice := range e.Choices {
				messages = append(messages, choice.Message.Content)
			}
		}
	}
	require.NoError(t, ctx.Err())
	require.Len(t, m.Requests(), 1)
	require.Equal(t, []string{"unavailable"}, messages)
	require.Equal(t, 1, completions)
}

// isFlowStartEvent matches the empty event llmflow emits at the top of each
// loop iteration and waits on before draining queued messages.
func isFlowStartEvent(e *event.Event) bool {
	return e != nil && e.Response != nil && e.RequiresCompletion &&
		e.Object == "" && len(e.Choices) == 0 && e.Error == nil
}

// If the only follow-up is withdrawn after the final response but before the
// next iteration drains it, the run ends without calling the model again.
func TestRunner_SteerWithdrawnBeforeDrainEndsRun(t *testing.T) {
	const followUp = "follow-up"
	m := &gatedFinalModel{
		requests: make(chan *model.Request, 4),
		release:  make(chan struct{}),
	}
	var r Runner
	starts := 0
	withdraw := &testPlugin{
		name: "withdraw-on-second-start",
		reg: func(registry *plugin.Registry) {
			registry.OnEvent(func(
				_ context.Context,
				_ *agent.Invocation,
				e *event.Event,
			) (*event.Event, error) {
				if !isFlowStartEvent(e) {
					return e, nil
				}
				starts++
				if starts == 2 {
					// The flow is blocked on this event's completion notice,
					// so the follow-up is still queued and not yet drained.
					require.True(t, CancelQueuedUserMessages(r, "req"))
				}
				return e, nil
			})
		},
	}
	r = NewRunner(
		"steer-withdraw",
		llmagent.New("agent", llmagent.WithModel(m)),
		WithPlugins(withdraw),
	)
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

	consumed, completions := collectSteerRun(events, followUp)
	require.Equal(t, 2, starts, "expected exactly one follow-up iteration")
	require.False(t, consumed, "withdrawn follow-up was consumed")
	require.Equal(t, 1, completions)
	require.Empty(t, m.requests, "model was called again with no new message")
}
