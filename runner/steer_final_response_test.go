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
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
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

// When the channels are set, hold the stream open until the hook rewrites
// the event so the flow makes its follow-up decision after the rewrite.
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
		if !yield(<-responses) || m.rewritten == nil {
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
	t.Run("rewrite before flow decision", func(t *testing.T) {
		testSteerErrorRewrite(t, true, nil)
	})
	// Let agent finalization and OnEvent run concurrently under -race.
	t.Run("stream returns immediately", func(t *testing.T) {
		testSteerErrorRewrite(t, false, nil)
	})
	t.Run("empty choices", func(t *testing.T) {
		testSteerErrorRewrite(t, false, []model.Choice{})
	})
	t.Run("tracing with existing content", func(t *testing.T) {
		exporter := installGlobalAfterRunTestTracer(t)
		reason := "content_filter"
		original := testSteerErrorRewrite(t, false, []model.Choice{{
			Message:      model.NewAssistantMessage("blocked"),
			FinishReason: &reason,
		}})
		require.Len(t, original.Choices, 1)
		require.Equal(t, "blocked", original.Choices[0].Message.Content)
		require.NotNil(t, original.Choices[0].FinishReason)
		require.Equal(t, "content_filter", *original.Choices[0].FinishReason)

		var reasons []string
		for _, span := range exporter.GetSpans() {
			for _, attr := range span.Attributes {
				if attr.Key == semconvtrace.KeyGenAIResponseFinishReasons {
					reasons = append(reasons, attr.Value.AsStringSlice()...)
				}
			}
		}
		require.Contains(t, reasons, "content_filter")
	})
}

func testSteerErrorRewrite(t *testing.T, waitForRewrite bool, choices []model.Choice) *event.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	code, param := "429", "input"
	m := &steerErrorStream{
		sequentialModel: sequentialModel{
			name: "steer-error",
			responses: []*model.Response{{
				ID:      "failed",
				Object:  model.ObjectTypeChatCompletion,
				Done:    true,
				Choices: choices,
				Error: &model.ResponseError{
					Type: model.ErrorTypeAPIError, Message: "upstream failed",
					Code: &code, Param: &param,
				},
			}},
		},
	}
	if waitForRewrite {
		m.yielded = make(chan struct{})
		m.rewritten = make(chan struct{})
	}
	var after []*agent.AfterAgentArgs
	display := &testPlugin{
		name: "display-fallback",
		reg: func(registry *plugin.Registry) {
			registry.AfterAgent(func(
				_ context.Context, args *agent.AfterAgentArgs,
			) (*agent.AfterAgentResult, error) {
				after = append(after, args)
				return nil, nil
			})
			registry.OnEvent(func(
				ctx context.Context,
				_ *agent.Invocation,
				e *event.Event,
			) (*event.Event, error) {
				if !e.IsTerminalError() || e.Response.ID != "failed" {
					return e, nil
				}
				if waitForRewrite {
					select {
					case <-m.yielded:
					case <-ctx.Done():
						return e, ctx.Err()
					}
					defer close(m.rewritten)
				}
				if len(e.Choices) != len(choices) || (e.Choices == nil) != (choices == nil) {
					t.Error("choices changed before the rewrite")
					return e, nil
				}
				if e.Error.Code == nil || e.Error.Param == nil {
					t.Error("missing error details before the rewrite")
					return e, nil
				}
				*e.Error.Code, *e.Error.Param = "redacted", "redacted"
				e.Error = nil
				if len(e.Choices) == 0 {
					e.Choices = []model.Choice{{Message: model.NewAssistantMessage("unavailable")}}
				} else {
					*e.Choices[0].FinishReason = "stop"
					e.Choices[0].Message.Content = "unavailable"
				}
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
	var replyID string
	var completions int
	for e := range events {
		if e.IsRunnerCompletion() {
			completions++
		} else if e.Response != nil {
			for _, choice := range e.Choices {
				require.Nil(t, e.Error)
				replyID = e.ID
				messages = append(messages, choice.Message.Content)
			}
		}
	}
	require.NoError(t, ctx.Err())
	require.Len(t, m.Requests(), 1)
	require.Equal(t, []string{"unavailable"}, messages)
	require.Equal(t, 1, completions)
	require.Len(t, after, 1)
	require.ErrorContains(t, after[0].Error, "upstream failed")
	original := after[0].FullResponseEvent
	require.True(t, original.IsTerminalError())
	require.NotEmpty(t, replyID)
	require.Equal(t, original.ID, replyID)
	require.NotNil(t, original.Error.Code)
	require.NotNil(t, original.Error.Param)
	require.Equal(t, "429", *original.Error.Code)
	require.Equal(t, "input", *original.Error.Param)
	return original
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
