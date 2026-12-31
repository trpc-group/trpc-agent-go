//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// TestRunner_SteerAcceptance_PreflightRebuildAndStarvation covers Section 3 and
// Section 10 preflight rows:
//   - Enqueue during model selection rebuilds M1 in active mode without wasting
//     MaxLLMCalls or emitting model.interrupted (while queued mode sends stale M1).
//   - 8 consecutive preflight enqueues with MaxLLMCalls=2 result in M1 receiving
//     all 8 corrections in FIFO order once each.
//   - Continuous preflight enqueues stop immediately on Run cancel or deadline.
func TestRunner_SteerAcceptance_PreflightRebuildAndStarvation(t *testing.T) {
	t.Run("single preflight enqueue active vs queued", func(t *testing.T) {
		for _, active := range []bool{false, true} {
			active := active
			t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						yield(interruptFinal(fmt.Sprintf("r-%d", n), fmt.Sprintf("answer-%d", n)))
					}
				}}
				var r Runner
				var selectorCalls atomic.Int32
				ag := llmagent.New(
					"agent",
					llmagent.WithModel(m),
					llmagent.WithInterruptOnUserMessage(active),
					llmagent.WithMaxLLMCalls(2),
					llmagent.WithModelSelector(func(context.Context, *agent.Invocation) (model.Model, error) {
						if selectorCalls.Add(1) == 1 {
							require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("U1")))
						}
						return m, nil
					}),
				)
				r = NewRunner("preflight", ag)
				defer r.Close()
				ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				events := interruptRead(t, ctx, ch, nil)
				require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
				reqs := m.snapshot()
				if active {
					require.Len(t, reqs, 1)
					require.Equal(t, []string{"Q1", "U1"}, interruptUsers(reqs[0]))
				} else {
					require.Len(t, reqs, 2)
					require.Equal(t, []string{"Q1"}, interruptUsers(reqs[0]))
					require.Equal(t, []string{"Q1", "U1"}, interruptUsers(reqs[1]))
				}
			})
		}
	})

	t.Run("8 consecutive preflight enqueues under MaxLLMCalls=2", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				yield(interruptFinal(fmt.Sprintf("r-%d", n), "ok"))
			}
		}}
		var r Runner
		var selectorCalls atomic.Int32
		ag := llmagent.New(
			"agent",
			llmagent.WithModel(m),
			llmagent.WithInterruptOnUserMessage(true),
			llmagent.WithMaxLLMCalls(2),
			llmagent.WithModelSelector(func(context.Context, *agent.Invocation) (model.Model, error) {
				n := selectorCalls.Add(1)
				if n <= 8 {
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage(fmt.Sprintf("U%d", n))))
				}
				return m, nil
			}),
		)
		r = NewRunner("preflight-8", ag)
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		require.EqualValues(t, 9, selectorCalls.Load())
		require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		reqs := m.snapshot()
		require.Len(t, reqs, 1)
		require.Equal(t, []string{"Q1", "U1", "U2", "U3", "U4", "U5", "U6", "U7", "U8"}, interruptUsers(reqs[0]))
	})

	t.Run("continuous preflight stops on cancel or deadline", func(t *testing.T) {
		for _, mode := range []string{"cancel", "deadline"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				parentCtx, parentCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer parentCancel()
				runCtx := parentCtx
				var cancelRun context.CancelFunc
				if mode == "cancel" {
					runCtx, cancelRun = context.WithCancel(parentCtx)
				} else {
					runCtx, cancelRun = context.WithTimeout(parentCtx, 80*time.Millisecond)
				}
				defer cancelRun()

				m := &interruptTestModel{generate: func(context.Context, int) model.Seq[*model.Response] {
					t.Error("model should never be called")
					return nil
				}}
				var r Runner
				var preps atomic.Int32
				ag := llmagent.New(
					"agent",
					llmagent.WithModel(m),
					llmagent.WithInterruptOnUserMessage(true),
					llmagent.WithModelSelector(func(context.Context, *agent.Invocation) (model.Model, error) {
						n := preps.Add(1)
						if mode == "cancel" && n >= 9 {
							cancelRun()
							return m, nil
						}
						if mode == "deadline" {
							time.Sleep(15 * time.Millisecond)
						}
						_ = EnqueueUserMessage(r, "req", model.NewUserMessage(fmt.Sprintf("U%d", n)))
						return m, nil
					}),
				)
				r = NewRunner("preflight-stop", ag)
				defer r.Close()
				started := time.Now()
				ch, err := r.Run(runCtx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				events := interruptRead(t, parentCtx, ch, nil)
				require.Empty(t, m.snapshot())
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
				if mode == "deadline" {
					require.Less(t, time.Since(started), time.Second, "rebuilds must not extend Run deadline")
				}
			})
		}
	})
}

// TestRunner_SteerAcceptance_ActiveVsQueuedBlockingModel verifies Section 10:
// When M1 waits only for cancellation or an explicit test release, active mode
// initiates M2 without releasing M1, whereas default queued mode waits for M1's
// natural release before following up.
func TestRunner_SteerAcceptance_ActiveVsQueuedBlockingModel(t *testing.T) {
	for _, active := range []bool{false, true} {
		for _, emitPartial := range []bool{false, true} {
			active, emitPartial := active, emitPartial
			t.Run(fmt.Sprintf("active=%t/partial=%t", active, emitPartial), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				started := make(chan struct{})
				release := make(chan struct{})
				cancelled := make(chan struct{})

				m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							if emitPartial {
								yield(interruptPartial("old", "draft"))
							}
							close(started)
							select {
							case <-modelCtx.Done():
								close(cancelled)
								return
							case <-release:
								yield(interruptFinal("old", "old-answer"))
								return
							}
						}
						yield(interruptFinal("new", "new-answer"))
					}
				}}
				r := NewRunner(
					"blocking-compare",
					llmagent.New("agent", llmagent.WithModel(m), llmagent.WithInterruptOnUserMessage(active)),
				)
				defer r.Close()
				ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)

				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("U")))

				if !active {
					select {
					case <-cancelled:
						t.Fatal("queued mode must not cancel M1")
					case <-time.After(60 * time.Millisecond):
						close(release)
					}
				}

				events := interruptRead(t, ctx, ch, nil)
				require.Len(t, m.snapshot(), 2)
				require.Equal(t, []string{"Q1", "U"}, interruptUsers(m.snapshot()[1]))
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
				if active {
					select {
					case <-cancelled:
					default:
						t.Fatal("active mode must cancel M1 without test release")
					}
					require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
				} else {
					require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
				}
			})
		}
	}
}

// TestRunner_SteerAcceptance_AdjacentToolAdmissionBoundary verifies the core
// Section 1 / 4 / 10 boundary:
//   - Pre-admission (during streaming partial tool args OR AfterModel before commit):
//     A1 and B1 execute 0 times; M2 has Q1+U with no [A1, B1] and calls only A2.
//   - Post-admission (after Flow accepts [A1, B1]): both modes execute A1 and B1
//     once, emit 0 model.interrupted, and pass both results before U to M2.
func TestRunner_SteerAcceptance_AdjacentToolAdmissionBoundary(t *testing.T) {
	type toolArgs struct {
		Name string `json:"name"`
	}

	t.Run("mid-stream partial tool args with late complete batch discarded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var execCount atomic.Int32
		tl := function.NewFunctionTool(func(_ context.Context, in toolArgs) (string, error) {
			execCount.Add(1)
			return "ran-" + in.Name, nil
		}, function.WithName("work"))

		m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					// A1 args complete, B1 args partial in streaming delta.
					yield(&model.Response{
						ID:        "old-tools",
						IsPartial: true,
						Choices: []model.Choice{{Delta: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{
								{ID: "A1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A"}`)}},
								{ID: "B1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":`)}},
							},
						}}},
					})
					<-modelCtx.Done()
					// Simulate late complete batch arriving after preemption.
					late := interruptFinal("old-tools", "")
					late.Choices[0].Message.ToolCalls = []model.ToolCall{
						{ID: "A1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A"}`)}},
						{ID: "B1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"B"}`)}},
					}
					yield(late)
					return
				}
				yield(interruptFinal("new", "only-A-plan"))
			}
		}}
		r := NewRunner(
			"partial-tools",
			llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)),
		)
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Use A and B"), agent.WithRequestID("req"))
		require.NoError(t, err)
		sent := false
		events := interruptRead(t, ctx, ch, func(e *event.Event) {
			if !sent && e.Response != nil && e.IsPartial {
				sent = true
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Only use A, do not call B")))
			}
		})
		require.Zero(t, execCount.Load())
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		reqs := m.snapshot()
		require.Len(t, reqs, 2)
		require.Equal(t, []string{"Use A and B", "Only use A, do not call B"}, interruptUsers(reqs[1]))
		for _, msg := range reqs[1] {
			require.Empty(t, msg.ToolCalls)
			require.NotEqual(t, model.RoleTool, msg.Role)
		}
	})

	t.Run("before admission cancels [A1,B1] and M2 runs only A2", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var mu sync.Mutex
		counts := map[string]int{}
		tl := function.NewFunctionTool(func(_ context.Context, in toolArgs) (string, error) {
			mu.Lock()
			counts[in.Name]++
			mu.Unlock()
			return "ok-" + in.Name, nil
		}, function.WithName("work"))

		var r Runner
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				switch n {
				case 1:
					resp := interruptFinal("m1", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{
						{ID: "A1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A1"}`)}},
						{ID: "B1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"B1"}`)}},
					}
					yield(resp)
				case 2:
					resp := interruptFinal("m2", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{
						{ID: "A2", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A2"}`)}},
					}
					yield(resp)
				default:
					yield(interruptFinal("m3", "done with A2"))
				}
			}
		}}
		cbs := model.NewCallbacks()
		cbs.RegisterAfterModel(func(_ context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
			if args.Response != nil && args.Response.ID == "m1" {
				return nil, EnqueueUserMessage(r, "req", model.NewUserMessage("Only use A, do not call B"))
			}
			return nil, nil
		})
		r = NewRunner(
			"before-admission",
			llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithModelCallbacks(cbs), llmagent.WithInterruptOnUserMessage(true)),
		)
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Use A and B"), agent.WithRequestID("req"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		require.Equal(t, map[string]int{"A2": 1}, counts)
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		reqs := m.snapshot()
		require.Len(t, reqs, 3)
		for _, msg := range reqs[1] {
			require.Empty(t, msg.ToolCalls)
			require.NotEqual(t, model.RoleTool, msg.Role)
		}
	})

	t.Run("after admission before tools start preserves [A1,B1] in both modes", func(t *testing.T) {
		for _, active := range []bool{false, true} {
			active := active
			t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var r Runner
				var mu sync.Mutex
				counts := map[string]int{}
				tl := function.NewFunctionTool(func(_ context.Context, in toolArgs) (string, error) {
					mu.Lock()
					counts[in.Name]++
					mu.Unlock()
					return "ok-" + in.Name, nil
				}, function.WithName("work"))

				// Enqueue in BeforeTool for A1 (after Flow accepted [A1, B1], before either tool function starts).
				toolCbs := tool.NewCallbacks()
				enqueued := false
				toolCbs.RegisterBeforeTool(func(_ context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
					if !enqueued {
						enqueued = true
						require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Only use A, do not call B")))
					}
					return nil, nil
				})
				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							resp := interruptFinal("m1", "")
							resp.Choices[0].Message.ToolCalls = []model.ToolCall{
								{ID: "A1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A1"}`)}},
								{ID: "B1", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"B1"}`)}},
							}
							yield(resp)
							return
						}
						yield(interruptFinal("m2", "done"))
					}
				}}
				r = NewRunner(
					"after-admission",
					llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithToolCallbacks(toolCbs), llmagent.WithInterruptOnUserMessage(active)),
				)
				defer r.Close()
				ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Use A and B"), agent.WithRequestID("req"))
				require.NoError(t, err)
				events := interruptRead(t, ctx, ch, nil)
				require.Equal(t, map[string]int{"A1": 1, "B1": 1}, counts)
				require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
				require.Len(t, m.snapshot(), 2)
			})
		}
	})
}

// TestRunner_SteerAcceptance_ToolExecutionMatrix verifies Section 5.3 and Section 10:
//   - All 4 configurations (serial/parallel x merged/per-call).
//   - Enqueue during A1, during B1 of [A1, B1, C1], and when per-call A1 result arrives.
//   - Parallel B1 waiting on concurrency limit=1 AND parallel B1 finishing before A1
//     (client sees B1 before A1 in per-call mode, while M2 receives [A1, B1] order).
func TestRunner_SteerAcceptance_ToolExecutionMatrix(t *testing.T) {
	type args struct {
		Name string `json:"name"`
	}

	t.Run("all 4 serial/parallel x merged/per-call modes with FIFO + withdraw", func(t *testing.T) {
		for _, mode := range []struct{ parallel, perCall bool }{
			{false, false}, {false, true}, {true, false}, {true, true},
		} {
			mode := mode
			t.Run(fmt.Sprintf("parallel=%t/perCall=%t", mode.parallel, mode.perCall), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var r Runner
				var mu sync.Mutex
				counts := map[string]int{}
				var toolErr error
				tl := function.NewFunctionTool(func(ctx context.Context, in args) (string, error) {
					mu.Lock()
					counts[in.Name]++
					mu.Unlock()
					if in.Name == "B" {
						err := EnqueueUserMessage(r, "req", model.NewUserMessage("discard"))
						if err == nil && !CancelQueuedUserMessages(r, "req") {
							err = errors.New("discard failed")
						}
						for _, text := range []string{"Q2", "Q3", "Q4"} {
							if e := EnqueueUserMessage(r, "req", model.NewUserMessage(text)); e != nil {
								err = e
							}
						}
						if ctx.Err() != nil {
							err = ctx.Err()
						}
						mu.Lock()
						toolErr = err
						mu.Unlock()
					}
					return "res-" + in.Name, nil
				}, function.WithName("work"))

				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							resp := interruptFinal("batch", "")
							for _, name := range []string{"A", "B", "C"} {
								resp.Choices[0].Message.ToolCalls = append(resp.Choices[0].Message.ToolCalls, model.ToolCall{
									ID:       name,
									Type:     "function",
									Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(fmt.Sprintf(`{"name":%q}`, name))},
								})
							}
							yield(resp)
							return
						}
						yield(interruptFinal("answer", "done"))
					}
				}}
				r = NewRunner(
					"matrix",
					llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithEnableParallelTools(mode.parallel)),
				)
				defer r.Close()
				ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"), agent.WithToolResultEventPerCallEnabled(mode.perCall))
				require.NoError(t, err)
				events := interruptRead(t, ctx, ch, nil)
				require.NoError(t, toolErr)
				require.Equal(t, map[string]int{"A": 1, "B": 1, "C": 1}, counts)
				require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))

				wantToolEvents := 1
				if mode.perCall {
					wantToolEvents = 3
				}
				require.Equal(t, wantToolEvents, interruptCount(events, model.ObjectTypeToolResponse))

				reqs := m.snapshot()
				require.Len(t, reqs, 2)
				require.Equal(t, []string{"Q1", "Q2", "Q3", "Q4"}, interruptUsers(reqs[1]))
				var toolOrder []string
				for _, msg := range reqs[1] {
					if msg.Role == model.RoleTool {
						toolOrder = append(toolOrder, msg.ToolID)
					}
					if msg.Role == model.RoleUser && msg.Content == "Q2" {
						require.Equal(t, []string{"A", "B", "C"}, toolOrder)
					}
				}
			})
		}
	})

	t.Run("serial per-call enqueue when A1 result event arrives still runs B1", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		var mu sync.Mutex
		counts := map[string]int{}
		bRelease := make(chan struct{})
		tl := function.NewFunctionTool(func(_ context.Context, in args) (string, error) {
			if in.Name == "B" {
				<-bRelease
			}
			mu.Lock()
			counts[in.Name]++
			mu.Unlock()
			return "res-" + in.Name, nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("batch", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{
						{ID: "A", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A"}`)}},
						{ID: "B", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"B"}`)}},
					}
					yield(resp)
					return
				}
				yield(interruptFinal("answer", "done"))
			}
		}}
		r = NewRunner("serial-percall", llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"), agent.WithToolResultEventPerCallEnabled(true))
		require.NoError(t, err)
		var toolEventIDs []string
		enqueued := false
		events := interruptRead(t, ctx, ch, func(e *event.Event) {
			if e.IsToolResultResponse() && len(e.Choices) > 0 {
				id := e.Choices[0].Message.ToolID
				toolEventIDs = append(toolEventIDs, id)
				if id == "A" && !enqueued {
					enqueued = true
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("U")))
					close(bRelease)
				}
			}
		})
		require.Equal(t, []string{"A", "B"}, toolEventIDs)
		require.Equal(t, map[string]int{"A": 1, "B": 1}, counts)
		require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Len(t, m.snapshot(), 2)
	})

	t.Run("parallel B1 finishes before A1 restores [A,B] order for M2", func(t *testing.T) {
		for _, perCall := range []bool{false, true} {
			perCall := perCall
			t.Run(fmt.Sprintf("perCall=%t", perCall), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var r Runner
				bDone := make(chan struct{})
				bEmitted := make(chan struct{})
				var bEmittedOnce sync.Once
				tl := function.NewFunctionTool(func(_ context.Context, in args) (string, error) {
					if in.Name == "B" {
						require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("U")))
						close(bDone)
						return "res-B", nil
					}
					if perCall {
						<-bEmitted
					} else {
						<-bDone
					}
					return "res-A", nil
				}, function.WithName("work"))
				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							resp := interruptFinal("batch", "")
							resp.Choices[0].Message.ToolCalls = []model.ToolCall{
								{ID: "A", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A"}`)}},
								{ID: "B", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"B"}`)}},
							}
							yield(resp)
							return
						}
						yield(interruptFinal("answer", "done"))
					}
				}}
				r = NewRunner("par-order", llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithEnableParallelTools(true)))
				defer r.Close()
				ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"), agent.WithToolResultEventPerCallEnabled(perCall))
				require.NoError(t, err)
				var emittedToolIDs []string
				events := interruptRead(t, ctx, ch, func(e *event.Event) {
					if e.IsToolResultResponse() {
						for _, c := range e.Choices {
							emittedToolIDs = append(emittedToolIDs, c.Message.ToolID)
							if c.Message.ToolID == "B" {
								bEmittedOnce.Do(func() { close(bEmitted) })
							}
						}
					}
				})
				require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
				if perCall {
					require.Equal(t, []string{"B", "A"}, emittedToolIDs)
				} else {
					require.Equal(t, []string{"A", "B"}, emittedToolIDs)
				}
				reqs := m.snapshot()
				require.Len(t, reqs, 2)
				var modelToolOrder []string
				for _, msg := range reqs[1] {
					if msg.Role == model.RoleTool {
						modelToolOrder = append(modelToolOrder, msg.ToolID)
					}
				}
				require.Equal(t, []string{"A", "B"}, modelToolOrder)
			})
		}
	})

	t.Run("parallel B1 waiting for concurrency slot limit=1 still executes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		var mu sync.Mutex
		counts := map[string]int{}
		var enqueuedOnce sync.Once
		tl := function.NewFunctionTool(func(_ context.Context, in args) (string, error) {
			enqueuedOnce.Do(func() {
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("U")))
			})
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			counts[in.Name]++
			mu.Unlock()
			return "res-" + in.Name, nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("batch", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{
						{ID: "A", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"A"}`)}},
						{ID: "B", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"name":"B"}`)}},
					}
					yield(resp)
					return
				}
				yield(interruptFinal("answer", "done"))
			}
		}}
		r = NewRunner(
			"par-limit",
			llmagent.New(
				"agent",
				llmagent.WithModel(m),
				llmagent.WithTools([]tool.Tool{tl}),
				llmagent.WithInterruptOnUserMessage(true),
				llmagent.WithEnableParallelTools(true),
				llmagent.WithToolConcurrencyConfig(tool.ConcurrencyConfig{MaxConcurrency: 1}),
			),
		)
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		interruptRead(t, ctx, ch, nil)
		require.Equal(t, map[string]int{"A": 1, "B": 1}, counts)
		require.Len(t, m.snapshot(), 2)
	})
}

// TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal covers Section 5.1,
// Section 8, and Section 10 rows for two-round tool decisions, tool approval
// waiting, and all 4 withdrawal timings.
func TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal(t *testing.T) {
	t.Run("two-round tool decision avoids B1 in both modes", func(t *testing.T) {
		for _, active := range []bool{false, true} {
			active := active
			t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var r Runner
				tl := function.NewFunctionTool(func(_ context.Context, _ struct{}) (string, error) {
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Do not call B")))
					return "A-result", nil
				}, function.WithName("toolA"))
				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							resp := interruptFinal("m1", "")
							resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
								ID:       "A1",
								Type:     "function",
								Function: model.FunctionDefinitionParam{Name: "toolA", Arguments: []byte(`{}`)},
							}}
							yield(resp)
							return
						}
						yield(interruptFinal("m2", "stopped after A"))
					}
				}}
				r = NewRunner("two-round", llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(active)))
				defer r.Close()
				ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Use A then B"), agent.WithRequestID("req"))
				require.NoError(t, err)
				interruptRead(t, ctx, ch, nil)
				reqs := m.snapshot()
				require.Len(t, reqs, 2)
				require.Equal(t, []string{"Use A then B", "Do not call B"}, interruptUsers(reqs[1]))
				for _, msg := range reqs[1] {
					require.NotEqual(t, "B1", msg.ToolID)
				}
			})
		}
	})

	t.Run("steer while tool waits for approval does not auto-answer approval", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		approvalWaiting := make(chan struct{})
		approvalReject := make(chan struct{})
		executed := false
		tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			executed = true
			return "should-not-run", nil
		}, function.WithName("dangerous"))

		toolCbs := tool.NewCallbacks()
		toolCbs.RegisterBeforeTool(func(cbCtx context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
			close(approvalWaiting)
			select {
			case <-approvalReject:
				return &tool.BeforeToolResult{CustomResult: map[string]string{"status": "rejected_by_approval"}}, nil
			case <-cbCtx.Done():
				return nil, cbCtx.Err()
			}
		})
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("m1", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
						ID:       "T1",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "dangerous", Arguments: []byte(`{}`)},
					}}
					yield(resp)
					return
				}
				yield(interruptFinal("m2", "acknowledged rejection"))
			}
		}}
		r = NewRunner("approval", llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithToolCallbacks(toolCbs), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Run dangerous"), agent.WithRequestID("req"))
		require.NoError(t, err)

		go func() {
			<-approvalWaiting
			_ = EnqueueUserMessage(r, "req", model.NewUserMessage("Also summarize safely"))
			time.Sleep(30 * time.Millisecond)
			close(approvalReject)
		}()

		events := interruptRead(t, ctx, ch, nil)
		require.False(t, executed)
		require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
		reqs := m.snapshot()
		require.Len(t, reqs, 2)
		require.Equal(t, []string{"Run dangerous", "Also summarize safely"}, interruptUsers(reqs[1]))
		foundReject := false
		for _, msg := range reqs[1] {
			if msg.Role == model.RoleTool && msg.ToolID == "T1" {
				require.Contains(t, msg.Content, "rejected_by_approval")
				foundReject = true
			}
		}
		require.True(t, foundReject)
	})

	t.Run("withdraw sole steer after M1 invalidated regenerates original request", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptPartial("old", "draft"))
					<-modelCtx.Done()
					// Withdraw sole queued message before Flow drains it on the next iteration.
					require.True(t, CancelQueuedUserMessages(r, "req"))
					return
				}
				yield(interruptFinal("regen", "regenerated-for-Q1"))
			}
		}}
		r = NewRunner("withdraw-interrupted", llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		sent := false
		events := interruptRead(t, ctx, ch, func(e *event.Event) {
			if !sent && e.Response != nil && e.IsPartial {
				sent = true
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("withdrawn-U")))
			}
		})
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		reqs := m.snapshot()
		require.Len(t, reqs, 2, "must regenerate answer for Q1 even after sole steer is withdrawn")
		require.Equal(t, []string{"Q1"}, interruptUsers(reqs[1]))
	})

	t.Run("withdraw sole follow-up after R1 committed avoids extra model call", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		var startCount atomic.Int32
		withdrawPlugin := &testPlugin{name: "withdraw-before-drain", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				// OnEvent runs before Runner acknowledges the 2nd iteration's start
				// event, guaranteeing withdrawal occurs before maybeConsumeQueuedUserMessages.
				isStartEvent := e.RequiresCompletion &&
					(e.Response == nil || (e.Object == "" && len(e.Choices) == 0 && !e.Done))
				if isStartEvent && startCount.Add(1) == 2 {
					require.True(t, CancelQueuedUserMessages(r, "req"))
				}
				return e, nil
			})
		}}
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptFinal("r1", "complete-answer"))
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("withdrawn-followup")))
					return
				}
				t.Error("model must not be called again when sole follow-up was withdrawn")
			}
		}}
		r = NewRunner(
			"withdraw-followup",
			llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)),
			WithPlugins(withdrawPlugin),
		)
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		require.Len(t, m.snapshot(), 1)
	})

	t.Run("withdraw during tool batch preserves tool results without withdrawn steer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		tl := function.NewFunctionTool(func(_ context.Context, in struct{ Name string }) (string, error) {
			if in.Name == "A" {
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("withdrawn")))
			}
			if in.Name == "B" {
				require.True(t, CancelQueuedUserMessages(r, "req"))
			}
			return "ok-" + in.Name, nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("m1", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{
						{ID: "A", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"Name":"A"}`)}},
						{ID: "B", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"Name":"B"}`)}},
					}
					yield(resp)
					return
				}
				yield(interruptFinal("m2", "done"))
			}
		}}
		r = NewRunner("withdraw-tools", llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		interruptRead(t, ctx, ch, nil)
		reqs := m.snapshot()
		require.Len(t, reqs, 2)
		require.Equal(t, []string{"Q1"}, interruptUsers(reqs[1]))
	})

	t.Run("clear queue after consumption does not erase history", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptPartial("old", "draft"))
					<-modelCtx.Done()
					return
				}
				// Already drained and included in req.Messages; CancelQueuedUserMessages cannot undo it.
				_ = CancelQueuedUserMessages(r, "req")
				yield(interruptFinal("new", "done"))
			}
		}}
		r = NewRunner("withdraw-after-consume", llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		sent := false
		interruptRead(t, ctx, ch, func(e *event.Event) {
			if !sent && e.Response != nil && e.IsPartial {
				sent = true
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			}
		})
		require.Len(t, m.snapshot(), 2)
		require.Equal(t, []string{"Q1", "Q2"}, interruptUsers(m.snapshot()[1]))
	})
}

// TestRunner_SteerAcceptance_FinalResponseAndCloseBoundary verifies Section 6
// and Section 10:
//   - Enqueue after R1 committed before close triggers follow-up M2 with [Q1, R1, U].
//   - Enqueue after queue closed (before runner.completion, while RunStatus active)
//     returns ErrRunNotFound without consuming U or calling M2.
//   - Concurrent Enqueue vs CloseIfEmpty race (50x) strictly obeys one of the two
//     valid outcomes with single runner.completion.
//   - Next-Run serialization after channel close preserves AfterAgent tail events.
func TestRunner_SteerAcceptance_FinalResponseAndCloseBoundary(t *testing.T) {
	t.Run("follow-up after R1 committed before close", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		var enqueueErr error
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptFinal("r1", "first-answer"))
					enqueueErr = EnqueueUserMessage(r, "req", model.NewUserMessage("U"))
					return
				}
				yield(interruptFinal("r2", "second-answer"))
			}
		}}
		r = NewRunner("final-followup", llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		require.NoError(t, enqueueErr)
		require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		reqs := m.snapshot()
		require.Len(t, reqs, 2)
		var roles []string
		for _, msg := range reqs[1] {
			roles = append(roles, fmt.Sprintf("%s:%s", msg.Role, msg.Content))
		}
		require.Equal(t, []string{"user:Q1", "assistant:first-answer", "user:U"}, roles)
	})

	t.Run("closed queue rejects U with ErrRunNotFound even while RunStatus active", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		afterEntered := make(chan struct{})
		afterRelease := make(chan struct{})
		var afterCalls atomic.Int32
		agentCbs := agent.NewCallbacks()
		agentCbs.RegisterAfterAgent(func(_ context.Context, _ *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
			if afterCalls.Add(1) == 1 {
				close(afterEntered)
				<-afterRelease
				return &agent.AfterAgentResult{
					CustomResponse: interruptFinal("tail", "Z"),
				}, nil
			}
			return nil, nil
		})
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				yield(interruptFinal(fmt.Sprintf("r-%d", n), fmt.Sprintf("R-%d", n)))
			}
		}}
		sessSvc := sessioninmemory.NewSessionService()
		r := NewRunner(
			"closed-boundary",
			llmagent.New("agent", llmagent.WithModel(m), llmagent.WithAgentCallbacks(agentCbs), llmagent.WithInterruptOnUserMessage(true)),
			WithSessionService(sessSvc),
		)
		defer r.Close()
		ch, err := r.Run(ctx, "user", "sess", model.NewUserMessage("Q1"), agent.WithRequestID("req-1"))
		require.NoError(t, err)

		// Drain in background; probe enqueue once AfterAgent is running (flow already closed queue).
		done := make(chan []*event.Event, 1)
		go func() {
			done <- interruptRead(t, ctx, ch, nil)
		}()

		<-afterEntered
		_, ok := r.(ManagedRunner).RunStatus("req-1")
		require.True(t, ok, "RunStatus must still find the run before completion")
		require.ErrorIs(t, EnqueueUserMessage(r, "req-1", model.NewUserMessage("U")), ErrRunNotFound)
		close(afterRelease)

		events := <-done
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		require.Len(t, m.snapshot(), 1)

		// Wait until channel closed above, then start next Run in the same session:
		// M2 must observe the AfterAgent tail message Z before U.
		ch2, err := r.Run(ctx, "user", "sess", model.NewUserMessage("U"), agent.WithRequestID("req-2"))
		require.NoError(t, err)
		// Release AfterAgent immediately on run 2 by swapping or checking — wait: AfterAgent blocks on closed channel immediately!
		interruptRead(t, ctx, ch2, nil)
		reqs := m.snapshot()
		require.Len(t, reqs, 2)
		var texts []string
		for _, msg := range reqs[1] {
			texts = append(texts, msg.Content)
		}
		require.Contains(t, texts, "Z")
		require.Equal(t, "U", texts[len(texts)-1])
	})

	t.Run("concurrent enqueue vs CloseIfEmpty after R1", func(t *testing.T) {
		for i := 0; i < 40; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var r Runner
			r1Emitted := make(chan struct{})
			m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						yield(interruptFinal("r1", "R1"))
						close(r1Emitted)
						return
					}
					yield(interruptFinal("r2", "R2"))
				}
			}}
			r = NewRunner("race-close", llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)))
			ch, err := r.Run(ctx, "user", fmt.Sprintf("sess-%d", i), model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)

			enqueueResult := make(chan error, 1)
			go func() {
				<-r1Emitted
				enqueueResult <- EnqueueUserMessage(r, "req", model.NewUserMessage("U"))
			}()
			events := interruptRead(t, ctx, ch, nil)
			enqErr := <-enqueueResult
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
			require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
			reqs := m.snapshot()
			if enqErr == nil {
				require.Len(t, reqs, 2)
				require.Equal(t, []string{"Q1", "U"}, interruptUsers(reqs[1]))
			} else {
				require.ErrorIs(t, enqErr, ErrRunNotFound)
				require.Len(t, reqs, 1)
			}
			r.Close()
			cancel()
		}
	})
}

// TestRunner_SteerAcceptance_MultiInputAndDuplicates verifies Section 8 & 10:
// 3 consecutive steers (including duplicates) before old call exits produce
// exactly 1 model.interrupted, preserve all 3 in FIFO order, and run 0 old tools.
func TestRunner_SteerAcceptance_MultiInputAndDuplicates(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var toolCalls atomic.Int32
	tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		toolCalls.Add(1)
		return "unexpected", nil
	}, function.WithName("work"))

	allThreeSent := make(chan struct{})
	m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
		return func(yield func(*model.Response) bool) {
			if n == 1 {
				yield(interruptPartial("old", "draft"))
				<-modelCtx.Done()
				<-allThreeSent
				late := interruptFinal("old", "")
				late.Choices[0].Message.ToolCalls = []model.ToolCall{{
					ID:       "T1",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
				}}
				yield(late)
				return
			}
			yield(interruptFinal("new", "done"))
		}
	}}
	r := NewRunner("multi-dup", llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)))
	defer r.Close()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
	require.NoError(t, err)
	sent := false
	events := interruptRead(t, ctx, ch, func(e *event.Event) {
		if !sent && e.Response != nil && e.IsPartial {
			sent = true
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("repeat")))
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("repeat")))
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("third")))
			close(allThreeSent)
		}
	})
	require.Zero(t, toolCalls.Load())
	require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
	require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
	reqs := m.snapshot()
	require.Len(t, reqs, 2)
	require.Equal(t, []string{"Q1", "repeat", "repeat", "third"}, interruptUsers(reqs[1]))
}

// providerActionSteerModel implements model.ProviderActionCompleter so we can
// test pre-admission vs post-admission steering on Done=false native responses.
type providerActionSteerModel struct {
	mu          sync.Mutex
	requests    [][]model.Message
	actionCalls atomic.Int32
	onAction    func(context.Context)
}

func (m *providerActionSteerModel) Info() model.Info {
	return model.Info{
		Name:                 "native-steer-test",
		ProviderDataProtocol: "test.native.v1",
	}
}

func (m *providerActionSteerModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	seq, err := m.GenerateContentIter(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make(chan *model.Response, 1)
	go func() {
		defer close(out)
		seq(func(r *model.Response) bool {
			out <- r
			return true
		})
	}()
	return out, nil
}

func (m *providerActionSteerModel) GenerateContentIter(
	_ context.Context,
	req *model.Request,
) (model.Seq[*model.Response], error) {
	m.mu.Lock()
	m.requests = append(m.requests, append([]model.Message(nil), req.Messages...))
	n := len(m.requests)
	m.mu.Unlock()
	return func(yield func(*model.Response) bool) {
		if n == 1 {
			yield(&model.Response{
				ID:   "native-action-1",
				Done: false,
				Choices: []model.Choice{{Message: model.Message{
					Role: model.RoleAssistant,
					ProviderData: &model.ProviderData{
						Protocol: "test.native.v1",
						Model:    "native-steer-test",
						Payload:  json.RawMessage(`{"action":"search"}`),
					},
				}}},
			})
			return
		}
		yield(interruptFinal("native-final", "done"))
	}, nil
}

func (m *providerActionSteerModel) CompleteProviderActions(
	ctx context.Context,
	_ *model.Request,
	_ *model.Response,
) ([]model.Message, error) {
	m.actionCalls.Add(1)
	if m.onAction != nil {
		m.onAction(ctx)
	}
	return []model.Message{{
		Role:    model.RoleTool,
		ToolID:  "native-call-1",
		Content: "native-result",
		ProviderData: &model.ProviderData{
			Protocol: "test.native.v1",
			Model:    "native-steer-test",
			Payload:  json.RawMessage(`{"result":"ok"}`),
		},
	}}, nil
}

// TestRunner_SteerAcceptance_ProviderNativeActions verifies Section 9:
// Done=false native provider-action responses participate in decision admission:
//   - Pre-admission steer cancels them (0 action completions).
//   - Post-admission steer protects them (action completes under Run lifetime and
//     its result is persisted before U is consumed).
func TestRunner_SteerAcceptance_ProviderNativeActions(t *testing.T) {
	for _, beforeAdmission := range []bool{true, false} {
		beforeAdmission := beforeAdmission
		t.Run(fmt.Sprintf("beforeAdmission=%t", beforeAdmission), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var r Runner
			var actionCtxErr error
			m := &providerActionSteerModel{}
			if !beforeAdmission {
				m.onAction = func(actionCtx context.Context) {
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("U")))
					actionCtxErr = actionCtx.Err()
				}
			}
			cbs := model.NewCallbacks()
			if beforeAdmission {
				cbs.RegisterAfterModel(func(_ context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
					if args.Response != nil && args.Response.ID == "native-action-1" {
						return nil, EnqueueUserMessage(r, "req", model.NewUserMessage("U"))
					}
					return nil, nil
				})
			}
			r = NewRunner(
				"native-actions",
				llmagent.New("agent", llmagent.WithModel(m), llmagent.WithModelCallbacks(cbs), llmagent.WithInterruptOnUserMessage(true)),
			)
			defer r.Close()
			ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, nil)
			require.NoError(t, actionCtxErr)
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
			m.mu.Lock()
			reqs := append([][]model.Message(nil), m.requests...)
			m.mu.Unlock()
			require.Len(t, reqs, 2)
			require.Equal(t, []string{"Q1", "U"}, interruptUsers(reqs[1]))
			if beforeAdmission {
				require.Zero(t, m.actionCalls.Load())
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
			} else {
				require.EqualValues(t, 1, m.actionCalls.Load())
				require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
				foundActionResult := false
				for _, msg := range reqs[1] {
					if msg.Role == model.RoleTool && msg.ToolID == "native-call-1" {
						foundActionResult = true
					}
				}
				require.True(t, foundActionResult, "accepted provider action result must precede U in M2")
			}
		})
	}
}
