//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package llmflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/callbackctx"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/calllimit"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type enqueueRequestProcessor struct{ queue *steer.Queue }

func (p enqueueRequestProcessor) ProcessRequest(
	_ context.Context,
	_ *agent.Invocation,
	req *model.Request,
	_ chan<- *event.Event,
) {
	req.Messages = []model.Message{model.NewUserMessage("Q1")}
	p.queue.Enqueue(model.NewUserMessage("Q2"))
}

func TestInterruptInputDuringPreprocess(t *testing.T) {
	inv := agent.NewInvocation()
	q := steer.NewQueue()
	steer.Attach(inv, q)
	receipt.Attach(inv, receipt.NewTracker())
	steer.EnableInterrupt(inv)
	f := New([]flow.RequestProcessor{enqueueRequestProcessor{q}}, nil, Options{})
	// A nil model would fail if inference were reached with the stale request.
	evt, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 4))
	require.Nil(t, evt)
	require.ErrorIs(t, err, errQueuedInput)
	require.Len(t, q.Drain(), 1)
}

func TestInterruptClosedQueueExitsCleanlyWithoutSpinning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	inv := agent.NewInvocation()
	q := steer.NewQueue()
	steer.Attach(inv, q)
	receipt.Attach(inv, receipt.NewTracker())

	var calls atomic.Int32
	m := &interruptFlowModel{generate: func(context.Context, int) model.Seq[*model.Response] {
		calls.Add(1)
		return func(yield func(*model.Response) bool) {
			yield(&model.Response{ID: "unexpected", Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("no")}}})
		}
	}}
	inv.Model = m

	closeOnPreprocess := flowFuncProcessor(func(_ context.Context, _ *agent.Invocation, req *model.Request, _ chan<- *event.Event) {
		req.Messages = []model.Message{model.NewUserMessage("Q1")}
		q.Close()
	})
	f := New([]flow.RequestProcessor{closeOnPreprocess}, nil, Options{InterruptOnUserMessage: true})
	ch, err := f.Run(ctx, inv)
	require.NoError(t, err)
	events := readInterruptFlow(t, ctx, inv, ch, func(*event.Event) error { return nil })
	require.Zero(t, calls.Load())
	for _, evt := range events {
		require.Nil(t, evt.Error)
	}
}

type flowFuncProcessor func(context.Context, *agent.Invocation, *model.Request, chan<- *event.Event)

func (fn flowFuncProcessor) ProcessRequest(
	ctx context.Context,
	inv *agent.Invocation,
	req *model.Request,
	ch chan<- *event.Event,
) {
	fn(ctx, inv, req, ch)
}

func TestInterruptContextsPreserveRunCauseAndCallbackValues(t *testing.T) {
	type key struct{}
	run, cancelRun := context.WithCancelCause(context.Background())
	defer cancelRun(nil)
	modelCtx, cancelModel := context.WithCancelCause(run)
	values := context.WithValue(modelCtx, key{}, "callback")
	tools := contextWithRunLifetime(run, values)

	cancelModel(steer.ErrPreempted)
	require.NoError(t, tools.Err())
	require.Nil(t, context.Cause(tools))
	require.Equal(t, "callback", tools.Value(key{}))

	cause := errors.New("caller stopped")
	cancelRun(cause)
	require.ErrorIs(t, tools.Err(), context.Canceled)
	require.ErrorIs(t, context.Cause(tools), cause)
}

func TestInterruptCycleNotInheritedByChildFlow(t *testing.T) {
	parent := agent.NewInvocation()
	q := steer.NewQueue()
	steer.Attach(parent, q)
	receipt.Attach(parent, receipt.NewTracker())
	steer.EnableInterrupt(parent)

	parentCtx, cycle, err := beginModelCycle(context.Background(), parent)
	require.NoError(t, err)
	defer cycle.control.End()
	defer cycle.cancel(nil)

	child := agent.NewInvocation()
	child.Model = &mockModel{responses: []*model.Response{{
		ID:      "child",
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
	}}}
	f := New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{messages: []model.Message{model.NewUserMessage("child input")}}},
		nil,
		Options{},
	)
	events, err := f.Run(parentCtx, child)
	require.NoError(t, err)
	for evt := range events {
		if evt.RequiresCompletion {
			child.NotifyCompletion(context.Background(), agent.GetAppendEventNoticeKey(evt.ID))
		}
	}
	require.Empty(t, cycle.responseID)
	require.Empty(t, cycle.modelBridgeCleanup)
	require.Nil(t, cycle.afterBridgeStop)
	require.True(t, q.Enqueue(model.NewUserMessage("parent input")))
	require.True(t, cycle.control.Interrupted(), "child completion must not accept the parent's response")
}

func TestInterruptDoesNotHideUnrelatedResponseErrorOrCallbackTimeout(t *testing.T) {
	t.Run("unrelated response errors", func(t *testing.T) {
		inv := agent.NewInvocation()
		q := steer.NewQueue()
		steer.Attach(inv, q)
		steer.EnableInterrupt(inv)
		_, cycle, err := beginModelCycle(context.Background(), inv)
		require.NoError(t, err)
		defer cycle.cancel(nil)
		defer cycle.control.End()
		require.True(t, q.Enqueue(model.NewUserMessage("Q2")))

		code := "quota_exceeded"
		param := "max_tokens"
		for _, responseError := range []*model.ResponseError{
			{Type: model.ErrorTypeAPIError, Message: "database failed (context canceled)"},
			{Type: model.ErrorTypeAPIError, Message: "quota exhausted: context canceled"},
			{Type: model.ErrorTypeAPIError, Message: `Post "https://api.example.com/v1": context canceled`, Code: &code},
			{Type: model.ErrorTypeAPIError, Message: "quota exhausted: context canceled", Param: &param},
			{Type: model.ErrorTypeStreamError, Message: "stream: context canceled", Code: &code},
			{Type: model.ErrorTypeCancelled, Message: context.DeadlineExceeded.Error()},
			{Type: model.ErrorTypeFlowError, Message: context.Canceled.Error()},
		} {
			var result error
			p := &streamingResponseProcessor{cycle: cycle, err: &result}
			require.True(t, p.stopForInterruptedResponse(&model.Response{Error: responseError}))
			require.ErrorContains(t, result, responseError.Message)
		}

		for _, cancelError := range []*model.ResponseError{
			{Type: model.ErrorTypeStreamError, Message: "stream: context canceled"},
			{Type: model.ErrorTypeStreamError, Message: context.Canceled.Error()},
			{Type: model.ErrorTypeAPIError, Message: context.Canceled.Error()},
			{Type: model.ErrorTypeAPIError, Message: `Post "https://api.example.com/v1/chat/completions": context canceled`},
			{Type: model.ErrorTypeCancelled, Message: context.Canceled.Error()},
		} {
			var result error
			p := &streamingResponseProcessor{cycle: cycle, err: &result}
			require.True(t, p.stopForInterruptedResponse(&model.Response{Error: cancelError}))
			require.NoError(t, result)
		}
	})

	t.Run("both select paths preserve original ResponseError fields", func(t *testing.T) {
		code, param := "quota_exceeded", "max_tokens"
		original := &model.ResponseError{
			Type:    model.ErrorTypeAPIError,
			Message: "quota exhausted: context canceled",
			Code:    &code,
			Param:   &param,
		}
		var count, exact [2]int
		for i := 0; i < 64; i++ {
			root := context.Background()
			inv := agent.NewInvocation()
			q := steer.NewQueue()
			steer.Attach(inv, q)
			steer.EnableInterrupt(inv)
			mc, c, err := beginModelCycle(root, inv)
			require.NoError(t, err)
			stream := make(chan *model.Response, 1)
			stream <- &model.Response{ID: "first", Done: true, Error: original}
			close(stream)
			require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
			require.ErrorIs(t, mc.Err(), context.Canceled)
			route := 0
			p := streamingResponseProcessor{cycle: c, err: &err}
			channelResponseSeq(mc, inv, stream)(func(frame *model.Response) bool {
				route = 1
				require.True(t, p.stopForInterruptedResponse(frame))
				return false
			})
			count[route]++
			events := make(chan *event.Event, 2)
			finishModelCycle(root, inv, events, c, &err)
			require.ErrorContains(t, err, original.Message)
			require.Empty(t, events)
			flow := &Flow{}
			flow.handleRunStepError(root, inv, events, err)
			require.Len(t, events, 1)
			got := (<-events).Error
			if got != nil &&
				got.Message == original.Message &&
				got.Type == original.Type &&
				got.Code != nil && *got.Code == code &&
				got.Param != nil && *got.Param == param {
				exact[route]++
			}
		}
		require.Positive(t, count[0])
		require.Positive(t, count[1])
		require.Equal(t, count, exact)
	})

	t.Run("callback timeout before steer is preserved", func(t *testing.T) {
		inv := agent.NewInvocation()
		q := steer.NewQueue()
		steer.Attach(inv, q)
		receipt.Attach(inv, receipt.NewTracker())
		steer.EnableInterrupt(inv)
		modelCtx, cycle, err := beginModelCycle(context.Background(), inv)
		require.NoError(t, err)
		defer cycle.cancel(nil)

		cbCtx, cbCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cbCancel()
		bridged := bridgeBeforeModelContext(modelCtx, cbCtx)
		require.ErrorIs(t, bridged.Err(), context.DeadlineExceeded)
		// Enqueue arrives AFTER callback deadline already fired.
		require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
		require.True(t, cycle.control.Interrupted())
		require.NotErrorIs(t, context.Cause(bridged), steer.ErrPreempted)

		var stepErr error
		out := make(chan *event.Event, 1)
		finishModelCycle(context.Background(), inv, out, cycle, &stepErr)
		require.ErrorIs(t, stepErr, context.DeadlineExceeded)
		require.Empty(t, out)
	})
}

func TestResponseCommitsDecisionIncludesProviderActions(t *testing.T) {
	require.False(t, responseCommitsDecision(nil))
	require.False(t, responseCommitsDecision(&model.Response{IsPartial: true, Done: true}))
	require.False(t, responseCommitsDecision(&model.Response{Object: "model.metadata"}))
	require.True(t, responseCommitsDecision(&model.Response{Done: true}))
	require.True(t, responseCommitsDecision(&model.Response{Error: &model.ResponseError{Message: "err"}}))
	require.True(t, responseCommitsDecision(&model.Response{
		Choices: []model.Choice{{Message: model.Message{
			Role:      model.RoleAssistant,
			ToolCalls: []model.ToolCall{{ID: "c1"}},
		}}},
	}))
	// Done=false native provider action response must commit and close the interruption window.
	require.True(t, responseCommitsDecision(&model.Response{
		Done: false,
		Choices: []model.Choice{{Message: model.Message{
			Role: model.RoleAssistant,
			ProviderData: &model.ProviderData{
				Protocol: "openai.responses",
				Model:    "gpt-test",
				Payload:  json.RawMessage(`{"type":"action"}`),
			},
		}}},
	}))
}

type interruptFlowModel struct {
	calls    atomic.Int32
	generate func(context.Context, int) model.Seq[*model.Response]
}

func (m *interruptFlowModel) Info() model.Info { return model.Info{Name: "interrupt-flow"} }

func (m *interruptFlowModel) sequence(ctx context.Context) model.Seq[*model.Response] {
	return m.generate(ctx, int(m.calls.Add(1)))
}

func (m *interruptFlowModel) GenerateContent(
	ctx context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	seq := m.sequence(ctx)
	out := make(chan *model.Response)
	go func() {
		defer close(out)
		seq(func(resp *model.Response) bool {
			select {
			case out <- resp:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	return out, nil
}

type interruptFlowIterModel struct{ *interruptFlowModel }

func (m interruptFlowIterModel) GenerateContentIter(
	ctx context.Context,
	_ *model.Request,
) (model.Seq[*model.Response], error) {
	return m.sequence(ctx), nil
}

func readInterruptFlow(
	t *testing.T,
	ctx context.Context,
	inv *agent.Invocation,
	events <-chan *event.Event,
	onEvent func(*event.Event) error,
) []*event.Event {
	t.Helper()
	var result []*event.Event
	for {
		select {
		case evt, ok := <-events:
			if !ok {
				return result
			}
			result = append(result, evt)
			require.Equal(t, inv.InvocationID, evt.InvocationID)
			err := onEvent(evt)
			if evt.RequiresCompletion {
				receipt.Acknowledge(inv, evt.ID, err)
			}
		case <-ctx.Done():
			t.Fatal("flow did not finish", ctx.Err())
		}
	}
}

func TestInterruptFlowResumesAtInputBoundary(t *testing.T) {
	for _, iter := range []bool{false, true} {
		for _, stage := range []string{"stream", "metadata", "before_model", "completed"} {
			iter, stage := iter, stage
			t.Run(fmt.Sprintf("iter=%t/%s", iter, stage), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				inv := agent.NewInvocation()
				q := steer.NewQueue()
				steer.Attach(inv, q)
				receipt.Attach(inv, receipt.NewTracker())

				m := &interruptFlowModel{generate: func(ctx context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 && stage != "completed" && stage != "before_model" {
							resp := &model.Response{
								ID:        "old",
								IsPartial: true,
								Choices:   []model.Choice{{Delta: model.NewAssistantMessage("partial")}},
							}
							if stage == "metadata" {
								resp = &model.Response{ID: "old", Object: "model.metadata"}
							}
							yield(resp)
							<-ctx.Done()
							yield(&model.Response{
								ID:        "old",
								IsPartial: true,
								Choices:   []model.Choice{{Delta: model.NewAssistantMessage("late")}},
							})
							return
						}
						yield(&model.Response{
							ID:      fmt.Sprint(n),
							Done:    true,
							Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
						})
					}
				}}
				inv.Model = m
				if iter {
					inv.Model = interruptFlowIterModel{m}
				}
				var beforeModelCalls atomic.Int32
				callbacks := model.NewCallbacks()
				callbacks.RegisterBeforeModel(func(context.Context, *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
					if stage == "before_model" && beforeModelCalls.Add(1) == 1 {
						require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
						// Even a callback that replaces its context must still observe
						// preemption from the registered model cycle.
						return &model.BeforeModelResult{Context: context.Background()}, nil
					}
					return nil, nil
				})
				f := New(
					[]flow.RequestProcessor{&seedMessagesRequestProcessor{messages: []model.Message{model.NewUserMessage("Q1")}}},
					nil,
					Options{InterruptOnUserMessage: true, ModelCallbacks: callbacks},
				)
				ch, err := f.Run(ctx, inv)
				require.NoError(t, err)
				wantCallsBeforeConsume := int32(1)
				wantTotalCalls := int32(2)
				if stage == "before_model" {
					// Preemption in BeforeModel cancels before generateContentSeq
					// admits the first provider call, so M2 is the first call the
					// provider actually receives.
					wantCallsBeforeConsume = 0
					wantTotalCalls = 1
				}
				queued, consumed, interrupted := false, false, 0
				events := readInterruptFlow(t, ctx, inv, ch, func(evt *event.Event) error {
					if stage != "before_model" && !queued && evt.Response != nil &&
						(evt.IsPartial || evt.Object == "model.metadata" || evt.IsFinalResponse()) {
						queued = true
						require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
					}
					if evt.IsUserMessage() {
						require.Equal(t, "Q2", evt.Choices[0].Message.Content)
						require.Equal(t, wantCallsBeforeConsume, m.calls.Load(), "input must be acknowledged before the replacement request")
						consumed = true
					}
					if evt.Response != nil && evt.Object == model.ObjectTypeModelInterrupted {
						interrupted++
					}
					if interrupted > 0 && evt.Response != nil && evt.IsPartial {
						t.Error("old generation emitted after interruption")
					}
					return nil
				})
				require.True(t, consumed)
				require.Equal(t, wantTotalCalls, m.calls.Load())
				wantMarkers := 1
				if stage == "completed" {
					wantMarkers = 0
				}
				require.Equal(t, wantMarkers, interrupted)
				for _, evt := range events {
					require.Nil(t, evt.Error)
				}
				require.False(t, q.Enqueue(model.NewUserMessage("late")))
			})
		}
	}
}

func TestInterruptFlowPreflightConsecutiveRebuildsAndCancel(t *testing.T) {
	t.Run("8 consecutive preflight rebuilds preserve FIFO and MaxLLMCalls", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		inv := agent.NewInvocation()
		inv.MaxLLMCalls = 2
		q := steer.NewQueue()
		steer.Attach(inv, q)
		receipt.Attach(inv, receipt.NewTracker())

		var consumedHistory []string
		var prepCount atomic.Int32
		m := &interruptFlowModel{generate: func(context.Context, int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				yield(&model.Response{ID: "first", Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("ok")}}})
			}
		}}
		inv.Model = m

		proc := flowFuncProcessor(func(_ context.Context, _ *agent.Invocation, req *model.Request, _ chan<- *event.Event) {
			req.Messages = []model.Message{model.NewUserMessage("Q1")}
			for _, u := range consumedHistory {
				req.Messages = append(req.Messages, model.NewUserMessage(u))
			}
			n := prepCount.Add(1)
			if n <= 8 {
				require.True(t, q.Enqueue(model.NewUserMessage(fmt.Sprintf("U%d", n))))
			}
		})
		f := New([]flow.RequestProcessor{proc}, nil, Options{InterruptOnUserMessage: true})
		ch, err := f.Run(ctx, inv)
		require.NoError(t, err)
		markers := 0
		events := readInterruptFlow(t, ctx, inv, ch, func(evt *event.Event) error {
			if evt.IsUserMessage() {
				consumedHistory = append(consumedHistory, evt.Choices[0].Message.Content)
			}
			if evt.Response != nil && evt.Object == model.ObjectTypeModelInterrupted {
				markers++
			}
			return nil
		})
		require.EqualValues(t, 9, prepCount.Load())
		require.EqualValues(t, 1, m.calls.Load())
		require.Zero(t, markers)
		require.Equal(t, []string{"U1", "U2", "U3", "U4", "U5", "U6", "U7", "U8"}, consumedHistory)
		for _, evt := range events {
			require.Nil(t, evt.Error)
		}
	})

	t.Run("continuous preflight stops on cancel with zero model calls", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		inv := agent.NewInvocation()
		q := steer.NewQueue()
		steer.Attach(inv, q)
		receipt.Attach(inv, receipt.NewTracker())

		m := &interruptFlowModel{generate: func(context.Context, int) model.Seq[*model.Response] {
			t.Error("model must not be called when cancelled during preflight rebuild")
			return nil
		}}
		inv.Model = m

		var prepCount atomic.Int32
		proc := flowFuncProcessor(func(_ context.Context, _ *agent.Invocation, req *model.Request, _ chan<- *event.Event) {
			req.Messages = []model.Message{model.NewUserMessage("Q1")}
			n := prepCount.Add(1)
			if n < 9 {
				q.Enqueue(model.NewUserMessage(fmt.Sprintf("U%d", n)))
			} else {
				cancel()
			}
		})
		f := New([]flow.RequestProcessor{proc}, nil, Options{InterruptOnUserMessage: true})
		ch, err := f.Run(ctx, inv)
		require.NoError(t, err)
		readCtx, readCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer readCancel()
		readInterruptFlow(t, readCtx, inv, ch, func(*event.Event) error { return nil })
		require.Zero(t, m.calls.Load())
	})
}

func TestInterruptFlowReceiptFailureStopsInference(t *testing.T) {
	for _, stage := range []string{"start", "input", "response", "interruption"} {
		stage := stage
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			inv := agent.NewInvocation()
			q := steer.NewQueue()
			steer.Attach(inv, q)
			receipt.Attach(inv, receipt.NewTracker())
			if stage == "input" {
				q.Enqueue(model.NewUserMessage("Q2"))
			}
			m := &interruptFlowModel{generate: func(ctx context.Context, _ int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if stage == "interruption" {
						yield(&model.Response{ID: "old", IsPartial: true})
						<-ctx.Done()
						return
					}
					yield(&model.Response{
						ID:      "final",
						Done:    true,
						Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
					})
				}
			}}
			inv.Model = interruptFlowIterModel{m}
			f := New(
				[]flow.RequestProcessor{&seedMessagesRequestProcessor{messages: []model.Message{model.NewUserMessage("Q1")}}},
				nil,
				Options{InterruptOnUserMessage: true},
			)
			ch, err := f.Run(ctx, inv)
			require.NoError(t, err)
			failure := errors.New("required history unavailable")
			failed := false
			events := readInterruptFlow(t, ctx, inv, ch, func(evt *event.Event) error {
				if evt.Response != nil && evt.IsPartial {
					require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
				}
				if !failed && evt.RequiresCompletion &&
					(stage == "start" ||
						(stage == "input" && evt.IsUserMessage()) ||
						(stage == "response" && evt.IsFinalResponse()) ||
						(stage == "interruption" && evt.Response != nil && evt.Object == model.ObjectTypeModelInterrupted)) {
					failed = true
					return failure
				}
				return nil
			})
			require.True(t, failed)
			require.ErrorIs(t, steer.Err(inv), failure)
			wantCalls := 1
			if stage == "start" || stage == "input" {
				wantCalls = 0
			}
			require.EqualValues(t, wantCalls, m.calls.Load())
			found := false
			for _, evt := range events {
				if evt.Error != nil {
					require.Contains(t, evt.Error.Message, failure.Error())
					found = true
				}
			}
			require.True(t, found, "receipt failures must be observable")
		})
	}
}

func TestInterruptRejectsInferenceAfterFailureOrCancellation(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelled), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			inv := agent.NewInvocation()
			steer.Attach(inv, steer.NewQueue())
			receipt.Attach(inv, receipt.NewTracker())
			steer.EnableInterrupt(inv)
			var cause error = errors.New("history write failed")
			if cancelled {
				cancel()
				cause = context.Canceled
			} else {
				steer.Fail(inv, cause)
			}
			m := &interruptFlowModel{generate: func(context.Context, int) model.Seq[*model.Response] {
				t.Error("terminal state must not start a model request")
				return nil
			}}
			f := New(nil, nil, Options{})
			_, seq, called, cycle, err := f.callSteeredLLM(
				ctx,
				inv,
				&model.Request{Messages: []model.Message{model.NewUserMessage("Q1")}},
				m,
			)
			require.ErrorIs(t, err, cause)
			require.Nil(t, seq)
			require.False(t, called)
			require.Nil(t, cycle)
			require.Zero(t, m.calls.Load())
		})
	}
}

func TestInterruptDoesNotRestartAfterProviderFailure(t *testing.T) {
	inv := agent.NewInvocation()
	q := steer.NewQueue()
	steer.Attach(inv, q)
	receipt.Attach(inv, receipt.NewTracker())
	steer.EnableInterrupt(inv)
	ctx, cycle, err := beginModelCycle(context.Background(), inv)
	require.NoError(t, err)
	require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
	failure := errors.New("provider unavailable")
	err = failure
	out := make(chan *event.Event, 1)
	finishModelCycle(context.Background(), inv, out, cycle, &err)
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Empty(t, out, "a fatal provider failure must not become an interruption marker")
	require.Len(t, q.Drain(), 1, "terminal failure leaves unconsumed input for caller recovery")
}

func TestModelCyclePreemptedAttributionWithBridgedCallbackContext(t *testing.T) {
	t.Run("bridged BeforeModel ctx preempted before AfterFunc runs", func(t *testing.T) {
		inv := agent.NewInvocation()
		q := steer.NewQueue()
		steer.Attach(inv, q)
		receipt.Attach(inv, receipt.NewTracker())
		steer.EnableInterrupt(inv)

		modelLifetime, cycle, err := beginModelCycle(context.Background(), inv)
		require.NoError(t, err)
		// Wrap modelLifetime so bridgeBeforeModelContext installs an async AfterFunc.
		cbCtx := context.WithValue(context.Background(), struct{}{}, "detached")
		_ = bridgeBeforeModelContext(modelLifetime, cbCtx)

		require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
		require.True(t, cycle.preempted())

		out := make(chan *event.Event, 1)
		go func() {
			evt := <-out
			receipt.Acknowledge(inv, evt.ID, nil)
		}()
		var stepErr error
		finishModelCycle(context.Background(), inv, out, cycle, &stepErr)
		require.ErrorIs(t, stepErr, errQueuedInput)
	})

	t.Run("callback cancel before Enqueue is not misattributed to steering", func(t *testing.T) {
		inv := agent.NewInvocation()
		q := steer.NewQueue()
		steer.Attach(inv, q)
		receipt.Attach(inv, receipt.NewTracker())
		steer.EnableInterrupt(inv)

		modelLifetime, cycle, err := beginModelCycle(context.Background(), inv)
		require.NoError(t, err)
		cbCtx, cbCancel := context.WithCancel(modelLifetime)
		_ = bridgeBeforeModelContext(modelLifetime, cbCtx)
		cbCancel()

		require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
		require.False(t, cycle.preempted())

		out := make(chan *event.Event, 1)
		var stepErr error
		finishModelCycle(context.Background(), inv, out, cycle, &stepErr)
		require.ErrorIs(t, stepErr, context.Canceled)
		require.NotErrorIs(t, stepErr, errQueuedInput)
		require.Empty(t, out)
	})
}

func TestIsPurePreemptionError(t *testing.T) {
	indep := errors.New("backend broken")
	require.True(t, isPurePreemptionError(nil))
	require.True(t, isPurePreemptionError(context.Canceled))
	require.True(t, isPurePreemptionError(steer.ErrPreempted))
	require.True(t, isPurePreemptionError(fmt.Errorf("transport: %w", steer.ErrPreempted)))
	require.True(t, isPurePreemptionError(fmt.Errorf("transport: %w", context.Canceled)))
	require.True(t, isPurePreemptionError(errors.Join(context.Canceled, steer.ErrPreempted)))

	require.False(t, isPurePreemptionError(indep))
	require.False(t, isPurePreemptionError(context.DeadlineExceeded))
	require.False(t, isPurePreemptionError(errors.Join(context.Canceled, indep)))
	require.False(t, isPurePreemptionError(errors.Join(steer.ErrPreempted, indep)))
	require.False(t, isPurePreemptionError(fmt.Errorf("multi: %w + %w", context.Canceled, indep)))
}

func TestChannelDrainTimeoutFailsWithoutStartingNextModel(t *testing.T) {
	orig := channelCleanupTimeout
	channelCleanupTimeout = 40 * time.Millisecond
	defer func() { channelCleanupTimeout = orig }()

	inv := agent.NewInvocation()
	q := steer.NewQueue()
	steer.Attach(inv, q)
	receipt.Attach(inv, receipt.NewTracker())
	steer.EnableInterrupt(inv)

	neverClose := make(chan *model.Response)
	m := &channelOnlyInterruptModel{
		generate: func(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
			return neverClose, nil
		},
	}
	f := New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{messages: []model.Message{model.NewUserMessage("Q1")}}},
		nil,
		Options{InterruptOnUserMessage: true},
	)
	inv.Model = m
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out := make(chan *event.Event, 8)
	go func() {
		time.Sleep(15 * time.Millisecond)
		q.Enqueue(model.NewUserMessage("Q2"))
	}()
	_, err := f.runOneStep(ctx, inv, out)
	require.ErrorContains(t, err, "timed out waiting for interrupted model channel to close")
	require.NotErrorIs(t, err, errQueuedInput)
	require.EqualValues(t, 1, m.calls.Load())
}

type channelOnlyInterruptModel struct {
	calls    atomic.Int32
	generate func(context.Context, *model.Request) (<-chan *model.Response, error)
}

func (m *channelOnlyInterruptModel) Info() model.Info { return model.Info{Name: "chan-only"} }

func (m *channelOnlyInterruptModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.calls.Add(1)
	return m.generate(ctx, req)
}

func TestInterruptHelpersUnitCoverage(t *testing.T) {
	// newModelResponseError & Error()
	require.Nil(t, newModelResponseError(nil))
	require.Nil(t, newModelResponseError(&model.Response{}))
	var nilModelErr *modelResponseError
	require.Equal(t, "", nilModelErr.Error())
	code := "E1"
	mErr := newModelResponseError(&model.Response{
		Error: &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "boom", Code: &code},
	})
	require.Equal(t, "boom", mErr.Error())

	// prepareActiveSteering with failing verifier
	f := New(nil, nil, Options{InterruptOnUserMessage: true})
	inv := agent.NewInvocation()
	steer.Attach(inv, steer.NewQueue())
	verifyErr := errors.New("bad initial history")
	steer.AttachInitialInputVerifier(inv, func() error { return verifyErr })
	require.ErrorIs(t, f.prepareActiveSteering(inv), verifyErr)
	require.ErrorIs(t, steer.Err(inv), verifyErr)

	// emitAndWaitForSteerValue without tracker
	_, err := emitAndWaitForSteerValue(context.Background(), agent.NewInvocation(), make(chan *event.Event, 1), event.New("i", "a"), time.Second)
	require.ErrorContains(t, err, "requires a Runner-managed invocation")

	// isPurePreemptionError edge cases
	require.True(t, isPurePreemptionError(nil))
	require.True(t, isPurePreemptionError(errors.Join(nil, context.Canceled, steer.ErrPreempted)))
	require.False(t, isPurePreemptionError(errors.Join(nil, context.Canceled, errors.New("other"))))
	require.False(t, isPurePreemptionError(fmt.Errorf("wrapped: %w", errors.New("other"))))

	// rebindAfterModel & rebindBeforeModel edge cases
	var nilCycle *modelCycle
	require.Nil(t, nilCycle.rebindAfterModel(nil))
	require.Nil(t, nilCycle.rebindBeforeModel(nil))
	require.False(t, nilCycle.preempted())
	require.Equal(t, context.Background(), bridgeBeforeModelContext(context.Background(), context.Background()))

	runCtx, runCancel := context.WithCancelCause(context.Background())
	defer runCancel(nil)
	inv2 := agent.NewInvocation()
	q2 := steer.NewQueue()
	steer.Attach(inv2, q2)
	steer.EnableInterrupt(inv2)
	modelCtx, cycle, err := beginModelCycle(runCtx, inv2)
	require.NoError(t, err)
	defer cycle.runCleanups()

	// Same Done channel without rebinder
	type ctxKey struct{}
	sameDone := context.WithValue(modelCtx, ctxKey{}, "v1")
	reboundSame := cycle.rebindAfterModel(sameDone)
	require.NotNil(t, callbackctx.Rebinder(reboundSame))
	require.Equal(t, reboundSame, cycle.rebindAfterModel(reboundSame))

	// Distinct Done channel creates afterBridge; rebinding again with same token vs new token
	cbCtx1, cbCancel1 := context.WithCancel(context.Background())
	defer cbCancel1()
	b1 := cycle.rebindAfterModel(cbCtx1)
	b1Child, b1ChildCancel := context.WithCancel(b1)
	defer b1ChildCancel()
	b2 := cycle.rebindAfterModel(b1Child)
	cbCtx2, cbCancel2 := context.WithCancel(context.Background())
	defer cbCancel2()
	b3 := cycle.rebindAfterModel(cbCtx2)
	require.NotNil(t, b2)
	require.NotNil(t, b3)

	// Rebinding after modelCtx is already canceled cancels bridged context immediately.
	cycle.cancel(steer.ErrPreempted)
	b4 := cycle.rebindAfterModel(context.Background())
	require.ErrorIs(t, b4.Err(), context.Canceled)
	b5 := cycle.rebindBeforeModel(context.Background())
	require.ErrorIs(t, b5.Err(), context.Canceled)

	// capturePreCallbackModelError & resolveAfterModelCallbackError
	p := &streamingResponseProcessor{cycle: cycle}
	require.Nil(t, p.capturePreCallbackModelError(nil))
	require.Nil(t, p.capturePreCallbackModelError(&model.Response{}))
	require.NoError(t, p.resolveAfterModelCallbackError(nil, nil))
	indErr := errors.New("callback err")
	require.ErrorIs(t, p.resolveAfterModelCallbackError(indErr, mErr), indErr)
	// Preempted cycle
	q2.Enqueue(model.NewUserMessage("Q2"))
	require.True(t, cycle.preempted())
	require.Nil(t, p.capturePreCallbackModelError(&model.Response{
		Error: &model.ResponseError{Type: model.ErrorTypeCancelled, Message: context.Canceled.Error()},
	}))
	require.ErrorIs(t, p.resolveAfterModelCallbackError(context.Canceled, mErr), mErr)
	// When runCtx is canceled, resolveAfterModelCallbackError keeps cbErr.
	runCancel(context.Canceled)
	require.ErrorIs(t, p.resolveAfterModelCallbackError(context.Canceled, mErr), context.Canceled)
	require.False(t, cycle.preempted())

	// isSteeringCancellation & isHTTPTransportCancelMessage
	runCtx3, runCancel3 := context.WithCancel(context.Background())
	defer runCancel3()
	inv3 := agent.NewInvocation()
	q3 := steer.NewQueue()
	steer.Attach(inv3, q3)
	steer.EnableInterrupt(inv3)
	_, cycle3, err := beginModelCycle(runCtx3, inv3)
	require.NoError(t, err)
	defer cycle3.runCleanups()
	q3.Enqueue(model.NewUserMessage("Q2"))
	require.False(t, isSteeringCancellation(nil, nil))
	require.False(t, isSteeringCancellation(cycle3, nil))
	nonEmpty := "x"
	require.False(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeCancelled, Code: &nonEmpty}))
	require.False(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeCancelled, Param: &nonEmpty}))
	require.True(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeCancelled, Message: "context canceled"}))
	require.False(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeCancelled, Message: "context deadline exceeded"}))
	require.True(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeStreamError, Message: "read: context canceled"}))
	require.True(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeStreamError, Message: `Post "http://127.0.0.1:11434/api/chat": ` + steer.ErrPreempted.Error()}))
	require.True(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeAPIError, Message: `Post "https://example.com/v1": context canceled`}))
	require.True(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeAPIError, Message: `Post "http://127.0.0.1:11434/api/chat": ` + steer.ErrPreempted.Error()}))
	require.True(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "ollama chat failed: " + steer.ErrPreempted.Error()}))
	require.True(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeAPIError, Message: steer.ErrPreempted.Error()}))
	require.False(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "upstream: context canceled"}))
	require.False(t, isSteeringCancellation(cycle3, &model.ResponseError{Type: model.ErrorTypeFlowError, Message: "context canceled"}))

	// snapshotFlowLastEvent
	require.Nil(t, snapshotFlowLastEvent(nil, nil))
	partial := &model.Response{
		ID:        "p1",
		IsPartial: true,
		Usage:     &model.Usage{TotalTokens: 10},
		Error:     &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "err"},
	}
	snap := snapshotFlowLastEvent(event.New("i", "a"), partial)
	require.NotNil(t, snap.Response)
	require.Equal(t, 10, snap.Response.Usage.TotalTokens)
	require.Equal(t, "err", snap.Response.Error.Message)

	// drainInterruptedChannel when runCtx already canceled vs buffered independent error
	canceledRunCtx, cancelRun := context.WithCancel(context.Background())
	cancelRun()
	drainInterruptedChannel(canceledRunCtx, &modelCycle{runCtx: canceledRunCtx}, make(chan *model.Response))

	chErr := make(chan *model.Response, 1)
	chErr <- &model.Response{Error: &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "real err", Code: &nonEmpty}}
	close(chErr)
	drainInterruptedChannel(runCtx3, cycle3, chErr)
	require.ErrorContains(t, cycle3.drainErr, "real err")
}

func TestActiveSteering_RealHTTPTransportCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		streaming bool
		errType   string
	}{
		{name: "non_streaming_api_error", streaming: false, errType: model.ErrorTypeAPIError},
		{name: "streaming_stream_error", streaming: true, errType: model.ErrorTypeStreamError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reqNum atomic.Int32
			req1Started := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := reqNum.Add(1)
				if n == 1 {
					if tc.streaming {
						w.Header().Set("Content-Type", "text/plain")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("chunk1\n"))
						if fl, ok := w.(http.Flusher); ok {
							fl.Flush()
						}
					}
					close(req1Started)
					<-r.Context().Done()
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("steered-ok"))
			}))
			defer srv.Close()

			var firstHTTPErr atomic.Value
			client := srv.Client()
			mdl := &channelOnlyInterruptModel{
				generate: func(ctx context.Context, _ *model.Request) (<-chan *model.Response, error) {
					// Buffered channel mirrors Ollama/Anthropic/Gemini adapters where
					// sendErrorResponse can still enqueue an error frame after cancel.
					ch := make(chan *model.Response, 4)
					go func() {
						defer close(ch)
						httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/chat", nil)
						if err != nil {
							ch <- &model.Response{Error: &model.ResponseError{Type: tc.errType, Message: err.Error()}, Done: true}
							return
						}
						resp, err := client.Do(httpReq)
						if err != nil {
							firstHTTPErr.CompareAndSwap(nil, err)
							ch <- &model.Response{
								ID:    "http-resp-1",
								Error: &model.ResponseError{Type: tc.errType, Message: err.Error()},
								Done:  true,
							}
							return
						}
						defer resp.Body.Close()
						if tc.streaming && reqNum.Load() == 1 {
							ch <- &model.Response{
								ID:        "http-resp-1",
								Object:    model.ObjectTypeChatCompletionChunk,
								IsPartial: true,
								Choices:   []model.Choice{{Delta: model.NewAssistantMessage("partial")}},
							}
							_, err = io.ReadAll(resp.Body)
							if err != nil {
								firstHTTPErr.CompareAndSwap(nil, err)
								ch <- &model.Response{
									ID:    "http-resp-1",
									Error: &model.ResponseError{Type: tc.errType, Message: err.Error()},
									Done:  true,
								}
								return
							}
						}
						body, err := io.ReadAll(resp.Body)
						if err != nil {
							firstHTTPErr.CompareAndSwap(nil, err)
							ch <- &model.Response{
								ID:    "http-resp-1",
								Error: &model.ResponseError{Type: tc.errType, Message: err.Error()},
								Done:  true,
							}
							return
						}
						ch <- &model.Response{
							ID:      "http-resp-2",
							Object:  model.ObjectTypeChatCompletion,
							Done:    true,
							Choices: []model.Choice{{Message: model.NewAssistantMessage(string(body))}},
						}
					}()
					return ch, nil
				},
			}

			inv := agent.NewInvocation(agent.WithInvocationID("inv-http-" + tc.name))
			inv.AgentName = "http-agent"
			inv.Model = mdl
			q := steer.NewQueue()
			steer.Attach(inv, q)
			receipt.Attach(inv, receipt.NewTracker())
			steer.EnableInterrupt(inv)

			f := New(
				[]flow.RequestProcessor{&seedMessagesRequestProcessor{messages: []model.Message{model.NewUserMessage("Q1")}}},
				nil,
				Options{InterruptOnUserMessage: true},
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			out := make(chan *event.Event, 16)
			doneAck := make(chan struct{})
			var interruptedCount atomic.Int32
			go func() {
				defer close(doneAck)
				for evt := range out {
					if evt.Object == model.ObjectTypeModelInterrupted {
						interruptedCount.Add(1)
					}
					receipt.Acknowledge(inv, evt.ID, nil)
				}
			}()

			go func() {
				<-req1Started
				q.Enqueue(model.NewUserMessage("Q2"))
			}()

			// Step 1 must convert real net/http ErrPreempted cancellation to errQueuedInput.
			_, step1Err := f.runOneStep(ctx, inv, out)
			require.ErrorIs(t, step1Err, errQueuedInput)

			rawErr, ok := firstHTTPErr.Load().(error)
			require.True(t, ok, "expected real net/http cancellation error")
			require.ErrorIs(t, rawErr, context.Canceled)
			require.ErrorIs(t, rawErr, steer.ErrPreempted)

			// Drain queued message and run step 2 cleanly.
			require.Len(t, q.Drain(), 1)
			lastEvt, step2Err := f.runOneStep(ctx, inv, out)
			require.NoError(t, step2Err)
			require.NotNil(t, lastEvt)
			require.Equal(t, "steered-ok", lastEvt.Choices[0].Message.Content)

			close(out)
			<-doneAck
			require.EqualValues(t, 1, interruptedCount.Load())
			require.EqualValues(t, 2, reqNum.Load())
		})
	}
}

type fnResponseProcessor func(context.Context, *agent.Invocation, *model.Request, *model.Response, chan<- *event.Event)

func (fn fnResponseProcessor) ProcessResponse(
	ctx context.Context,
	inv *agent.Invocation,
	req *model.Request,
	rsp *model.Response,
	ch chan<- *event.Event,
) {
	fn(ctx, inv, req, rsp, ch)
}

func TestPostprocessStopsAfterSteerFailure(t *testing.T) {
	for _, traceDetails := range []bool{false, true} {
		t.Run(fmt.Sprintf("trace=%t", traceDetails), func(t *testing.T) {
			var secondCalled atomic.Int32
			f := New(nil, []flow.ResponseProcessor{
				fnResponseProcessor(func(_ context.Context, inv *agent.Invocation, _ *model.Request, _ *model.Response, _ chan<- *event.Event) {
					steer.Fail(inv, errors.New("tool persist failed"))
				}),
				fnResponseProcessor(func(_ context.Context, _ *agent.Invocation, _ *model.Request, _ *model.Response, _ chan<- *event.Event) {
					secondCalled.Add(1)
				}),
			}, Options{InterruptOnUserMessage: true})
			inv := agent.NewInvocation(agent.WithInvocationID("inv-stop"))
			steer.Attach(inv, steer.NewQueue())
			steer.EnableInterrupt(inv)
			f.postprocessWithLatencySpans(
				context.Background(),
				inv,
				&model.Request{},
				&model.Response{Done: true},
				make(chan *event.Event, 1),
				traceDetails,
			)
			require.Zero(t, secondCalled.Load())
		})
	}
}

func TestBeginModelCycle_CallLimitFinalizationLock(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationID("inv-limit"))
	inv.MaxLLMCalls = 1
	inst := ""
	calllimit.Configure(inv, &inst, nil)
	q := steer.NewQueue()
	steer.Attach(inv, q)
	steer.EnableInterrupt(inv)

	ctx, cycle, err := beginModelCycle(context.Background(), inv)
	require.NoError(t, err)
	require.NotNil(t, cycle)
	defer cycle.runCleanups()
	defer cycle.control.End()

	// Enqueue during locked finalization must NOT cancel modelCtx.
	require.True(t, q.Enqueue(model.NewUserMessage("late")))
	require.NoError(t, ctx.Err())
	require.False(t, cycle.preempted())
	require.True(t, cycle.control.Accept())
}
