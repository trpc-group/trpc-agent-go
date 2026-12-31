//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package suites

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// Mainline 8: the caller must receive exactly one completion as the final
// event, a consistent session with zero persisted partials, in both streaming
// and non-streaming modes.
func TestDeliveryCompletionOnce(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "delivery_completion_once",
		Name:         "正常运行的完成事件与落盘一致（流式/非流式）",
		Scenario:     "在流式分帧与非流式两种模式下：调用方恰好收到一条末尾 completion，非 partial 事件与 session 落盘一致，partial 不落盘",
		Mainline:     evalkit.MainlineDelivery,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"completion", "delivery", "streaming"},
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		runMode := func(label string, streamMode bool, step scripted.Step) (*evalkit.Collector, error) {
			sessions := sessioninmemory.NewSessionService()
			t.Cleanup(func() { _ = sessions.Close() })
			sid := "delivery-completion-" + label
			appName := "delivery-app-" + label
			r := runner.NewRunner(appName, llmagent.New(
				"delivery-agent-"+label,
				llmagent.WithModel(scripted.New("delivery-model-"+label, step)),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: streamMode}),
			), runner.WithSessionService(sessions))
			t.Cleanup(func() { _ = r.Close() })

			c, opts, err := run.NewRun(label)
			if err != nil {
				return nil, err
			}
			events, err := r.Run(ctx, "u1", sid, model.NewUserMessage("say hello"), opts...)
			if err != nil {
				return nil, fmt.Errorf("run %s: %w", label, err)
			}
			stream := c.ConsumeContext(ctx, events)
			sess := getSessionOrNil(ctx, sessions, appName, "u1", sid)
			snap := c.Snapshot()

			run.Assert(evalkit.AssertStreamCompletions(stream, 1))
			run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
			run.Assert(evalkit.AssertStreamContains(stream, "hello"))
			run.Assert(evalkit.AssertSessionContains(sess, "hello"))
			run.Assert(evalkit.AssertCompletionCount(&snap, 1))
			run.Assert(evalkit.AssertTerminal(&snap, evalkit.TerminalCompleted))
			for _, result := range evalkit.AssertSessionMatchesStream(stream, sess) {
				result.Name += ":" + label
				run.Assert(result)
			}
			isLast := len(stream.Events) > 0 && stream.Events[len(stream.Events)-1].IsCompletion
			run.Assert(evalkit.AssertionResult{
				Name:     "completion_is_last:" + label,
				Passed:   isLast,
				Expected: "runner.completion is the last caller event",
				Actual:   stream.DescribeStream(16),
				Message:  "callers must be able to stop at the completion event",
			})
			if streamMode {
				partials := partialEventContents(stream)
				run.Assert(evalkit.AssertionResult{
					Name:     "streaming_partials_delivered:" + label,
					Passed:   strings.Join(partials, "") == "hello" && len(partials) >= 2,
					Expected: "at least 2 partial chunks whose concatenation is hello",
					Actual:   partials,
					Message:  "streaming mode must forward IsPartial deltas, not only the final frame",
				})
			}
			return c, nil
		}

		cStream, err := runMode("stream", true, scripted.Text("he", "llo"))
		if err != nil {
			return err
		}
		cNonStream, err := runMode("non_stream", false, scripted.Reply("hello"))
		if err != nil {
			return err
		}
		run.UseSnapshot(evalkit.MergeSnapshots(cStream.Snapshot(), cNonStream.Snapshot()))
		return nil
	})
}

// Mainline 8: a failure before the event channel exists must be a synchronous
// error, not a half-open stream.
func TestDeliverySyncStartFailure(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "delivery_sync_start_failure",
		Name:                     "启动前失败同步返回错误",
		Scenario:                 "空 session ID 让 Run 在返回事件通道前失败：调用方拿到 error 且没有通道，不产生 completion",
		Mainline:                 evalkit.MainlineDelivery,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"error", "startup"},
		ExpectTerminal:           evalkit.TerminalNone,
		ExpectTrajectoryComplete: boolPtr(false),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("delivery-app", llmagent.New(
			"delivery-agent",
			llmagent.WithModel(scripted.New("delivery-model", scripted.Reply("unused"))),
		), runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		events, err := r.Run(ctx, "u1", "", model.NewUserMessage("hi"), run.RunOptions()...)
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertionResult{
			Name:     "startup_error_is_synchronous",
			Passed:   err != nil && events == nil,
			Expected: "non-nil error and nil channel",
			Actual:   fmt.Sprintf("err=%v channel=%v", err, events != nil),
			Message:  "a run that cannot start must fail before streaming",
		})
		run.Assert(evalkit.AssertCompletionCount(&snap, 0))
		return nil
	})
}

// Mainline 8: both API-level and system-level failures after the run started
// must still produce an error event, exactly one completion, and persist the
// user input once.
func TestDeliveryRuntimeFailure(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "delivery_runtime_failure",
		Name:                     "启动后失败仍有错误事件和 completion",
		Scenario:                 "脚本模型分别返回 API 级错误与系统级错误：调用方均收到错误事件与唯一 completion，终态为 error，用户输入落盘一次",
		Mainline:                 evalkit.MainlineDelivery,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"error", "completion"},
		ExpectTerminal:           evalkit.TerminalError,
		ExpectTrajectoryComplete: boolPtr(false),
		ExpectedRuns:             intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		runFailure := func(label string, step scripted.Step) (*evalkit.Collector, error) {
			sessions := sessioninmemory.NewSessionService()
			t.Cleanup(func() { _ = sessions.Close() })
			sid := "delivery-runtime-error-" + label
			appName := "delivery-err-" + label
			inputToken := uniqueToken("INPUT-" + label)
			r := runner.NewRunner(appName, llmagent.New(
				"delivery-agent-"+label,
				llmagent.WithModel(scripted.New("delivery-model-"+label, step)),
			), runner.WithSessionService(sessions))
			t.Cleanup(func() { _ = r.Close() })

			c, opts, err := run.NewRun(label)
			if err != nil {
				return nil, err
			}
			events, err := r.Run(ctx, "u1", sid, model.NewUserMessage(inputToken+" ask"), opts...)
			if err != nil {
				return nil, fmt.Errorf("%s run must start: %w", label, err)
			}
			stream := c.ConsumeContext(ctx, events)
			sess := getSessionOrNil(ctx, sessions, appName, "u1", sid)
			snap := c.Snapshot()

			run.Assert(evalkit.AssertStreamCompletions(stream, 1))
			run.Assert(evalkit.AssertStreamHasError(stream))
			run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalError))
			run.Assert(evalkit.AssertCompletionCount(&snap, 1))
			run.Assert(evalkit.AssertionResult{
				Name:     "user_message_persisted_once:" + label,
				Passed:   countUserMessages(sess, inputToken) == 1,
				Expected: "exactly one user message with the run input",
				Actual:   countUserMessages(sess, inputToken),
				Message:  "input must be durable exactly once even when the model fails",
			})
			return c, nil
		}

		cAPI, err := runFailure("api_error", scripted.APIError(model.ErrorTypeAPIError, "provider down"))
		if err != nil {
			return err
		}
		cSys, err := runFailure("system_error", scripted.SystemError(errors.New("transport reset")))
		if err != nil {
			return err
		}
		run.UseSnapshot(evalkit.MergeSnapshots(cAPI.Snapshot(), cSys.Snapshot()))
		return nil
	})
}

// Mainline 8: a timed-out run reports timed_out once and does not hang.
func TestDeliveryTimeoutTerminal(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "delivery_timeout_terminal",
		Name:                     "超时运行上报 timed_out",
		Scenario:                 "模型阻塞超过 MaxRunDuration：调用方恰好收到一条 timed_out completion，通道关闭",
		Mainline:                 evalkit.MainlineDelivery,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"timeout", "terminal"},
		ExpectTerminal:           evalkit.TerminalTimedOut,
		ExpectTrajectoryComplete: boolPtr(false),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		gate, release := scripted.Gate()
		t.Cleanup(release)
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("delivery-app", llmagent.New(
			"delivery-agent",
			llmagent.WithModel(scripted.New("delivery-model",
				scripted.Blocked(gate, scripted.Reply("too late")))),
		), runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		opts := append(run.RunOptions(), agent.WithMaxRunDuration(150*time.Millisecond))
		events, err := r.Run(ctx, "u1", "delivery-timeout", model.NewUserMessage("hi"), opts...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamCompletions(stream, 1))
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalTimedOut))
		run.Assert(evalkit.AssertCompletionCount(&snap, 1))
		return nil
	})
}

// Mainline 8: a sub-agent finishing must not end the parent run; the parent
// still delivers its own final answer.
func TestDeliveryAgentToolParentFinal(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "delivery_agenttool_parent_final",
		Name:     "子 Agent 结束后父 Agent 仍交付最终回答",
		Scenario: "父 Agent 通过 AgentTool 调用子 Agent，子 Agent 先完成，父 Agent 继续一轮并交付自己的最终回答",
		Mainline: evalkit.MainlineDelivery,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"agent_tool", "completion"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		childToken := uniqueToken("CHILD")
		parentToken := uniqueToken("PARENT")
		child := llmagent.New(
			"child-specialist",
			llmagent.WithModel(scripted.New("child-model", scripted.Reply(childToken))),
		)
		parentModel := scripted.New("parent-model",
			scripted.ToolCall("call-child", "child-specialist", map[string]any{"request": "lookup"}),
			scripted.Reply(parentToken),
		)
		parent := llmagent.New(
			"parent-agent",
			llmagent.WithModel(parentModel),
			llmagent.WithTools([]tool.Tool{agenttool.NewTool(child)}),
		)
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("delivery-app", parent, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		events, err := r.Run(ctx, "u1", "delivery-agenttool", model.NewUserMessage("delegate"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamCompletions(stream, 1))
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, parentToken))
		run.Assert(evalkit.AssertionResult{
			Name:     "final_answer_is_parent",
			Passed:   strings.Contains(snap.FinalAnswer, parentToken),
			Expected: "final answer contains " + parentToken,
			Actual:   snap.FinalAnswer,
			Message:  "the child answer is a tool result, not the run answer",
		})
		run.Assert(evalkit.AssertCompletionCount(&snap, 1))
		run.Assert(evalkit.AssertionResult{
			Name:     "final_author_is_parent",
			Passed:   snap.FinalAuthor == "parent-agent",
			Expected: "parent-agent",
			Actual:   snap.FinalAuthor,
			Message:  "the child's completion must not become the run's final author",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "parent_made_second_request",
			Passed:   parentModel.RequestCount() == 2,
			Expected: 2,
			Actual:   parentModel.RequestCount(),
			Message:  "the parent must run another model step after the child finishes",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "child_answer_used_as_tool_result",
			Passed:   toolResultContains(snap, "call-child", childToken),
			Expected: "AgentTool result contains " + childToken,
			Actual:   toolResultOf(snap, "call-child"),
			Message:  "the child result must be fed back to the parent",
		})
		return nil
	})
}

// Mainline 8: panics inside BeforeAgent, BeforeModel, and BeforeTool callbacks
// must be recovered without crashing the process and surfaced cleanly.
func TestDeliveryCallbackPanicRecovery(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "delivery_callback_panic_recovery",
		Name:                     "回调 Panic 恢复与错误事件交付",
		Scenario:                 "BeforeAgent、BeforeModel、BeforeTool 发生 panic 时进程不崩溃，错误被捕获并正常关闭事件通道",
		Mainline:                 evalkit.MainlineDelivery,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"panic", "callback", "error"},
		ExpectTrajectoryComplete: boolPtr(false),
		RunExpectations: []evalkit.RunExpectation{
			{Terminal: evalkit.TerminalError, TrajectoryComplete: boolPtr(false)},
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
		},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		// Run 1: BeforeAgent panic -> recovered synchronously as a non-nil error without crashing.
		ag1 := llmagent.New("panic-before-agent",
			llmagent.WithModel(scripted.New("m1", scripted.Reply("unused"))),
			llmagent.WithAgentCallbacks(agent.NewCallbacks().RegisterBeforeAgent(
				func(_ context.Context, _ *agent.BeforeAgentArgs) (*agent.BeforeAgentResult, error) {
					panic("boom-before-agent")
				},
			)),
		)
		r1 := newRunner(t, "panic-ag-app", ag1)
		ev1, err1 := r1.Run(ctx, "u1", sessionID("pa1"), model.NewUserMessage("hi"))
		run.Assert(evalkit.AssertionResult{
			Name:     "before_agent_panic_recovered_synchronously",
			Passed:   err1 != nil && ev1 == nil && strings.Contains(err1.Error(), "boom-before-agent"),
			Expected: "synchronous error containing boom-before-agent and nil channel",
			Actual:   fmt.Sprintf("err=%v ch=%v", err1, ev1 != nil),
			Message:  "BeforeAgent callback panic must be recovered into an error instead of crashing",
		})

		// Run 2: BeforeModel panic -> TerminalError with error event.
		ag2 := llmagent.New("panic-before-model",
			llmagent.WithModel(scripted.New("m2", scripted.Reply("unused"))),
			llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
				func(_ context.Context, _ *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
					panic("boom-before-model")
				},
			)),
		)
		r2 := newRunner(t, "panic-mod-app", ag2)
		c2, opts2, err := run.NewRun("before_model_panic")
		if err != nil {
			return err
		}
		ev2, err := r2.Run(ctx, "u1", sessionID("pa2"), model.NewUserMessage("hi"), opts2...)
		if err != nil {
			return fmt.Errorf("run 2: %w", err)
		}
		st2 := c2.ConsumeContext(ctx, ev2)

		// Run 3: BeforeTool panic -> recovered into tool error feedback so model can conclude cleanly.
		noopTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				return map[string]any{"ok": true}, nil
			},
			function.WithName("noop"),
			function.WithDescription("No-op tool."),
		)
		ag3 := llmagent.New("panic-before-tool",
			llmagent.WithModel(scripted.New("m3",
				scripted.ToolCall("call-panic", "noop", map[string]any{}),
				scripted.Reply("RECOVERED-AFTER-TOOL-PANIC"),
			)),
			llmagent.WithTools([]tool.Tool{noopTool}),
			llmagent.WithToolCallbacks(tool.NewCallbacks().RegisterBeforeTool(
				func(_ context.Context, _ *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
					panic("boom-before-tool")
				},
			)),
		)
		r3 := newRunner(t, "panic-tool-app", ag3)
		c3, opts3, err := run.NewRun("before_tool_panic")
		if err != nil {
			return err
		}
		c3.CaptureRequests(true)
		ev3, err := r3.Run(ctx, "u1", sessionID("pa3"), model.NewUserMessage("hi"), opts3...)
		if err != nil {
			return fmt.Errorf("run 3: %w", err)
		}
		st3 := c3.ConsumeContext(ctx, ev3)
		snap3 := c3.Snapshot()

		run.UseSnapshot(evalkit.MergeSnapshots(c2.Snapshot(), snap3))

		run.Assert(evalkit.AssertStreamHasError(st2))
		run.Assert(evalkit.AssertStreamCompletions(st2, 1))
		run.Assert(evalkit.AssertStreamTerminal(st3, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertToolResultInRequest(&snap3, 1, "call-panic", "boom-before-tool"))
		return nil
	})
}

type panickingOnEventPlugin struct {
	triggered atomic.Bool
}

func (p *panickingOnEventPlugin) Name() string { return "panicking-on-event" }

func (p *panickingOnEventPlugin) Register(reg *plugin.Registry) {
	reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		if e != nil && e.Response != nil && !e.IsUserMessage() && !e.IsRunnerCompletion() {
			p.triggered.Store(true)
			panic("boom-in-on-event")
		}
		return nil, nil
	})
}

// Mainline 8: a panic in an OnEvent observer must preserve the original event stream.
func TestDeliveryOnEventPluginPanicContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "delivery_onevent_plugin_panic",
		Name:     "OnEvent 插件 panic 后保留原事件流（契约）",
		Scenario: "OnEvent 插件触发 panic 后，调用方仍收到原回答和唯一的完成事件，且没有错误事件",
		Mainline: evalkit.MainlineDelivery,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"panic", "plugin"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		const answer = "ANSWER"
		observer := &panickingOnEventPlugin{}
		ag := llmagent.New("onevent-panic-agent",
			llmagent.WithModel(scripted.New("onevent-panic-model", scripted.Reply(answer))),
		)
		r := newRunner(t, "onevent-panic-app", ag, runner.WithPlugins(observer))
		ev, err := r.Run(ctx, "u1", sessionID("oep"), model.NewUserMessage("hi"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		if !observer.triggered.Load() {
			return evalkit.Failf("on_event_panic", "OnEvent did not trigger the panic")
		}
		if errs := stream.Errors(); len(errs) != 0 {
			return evalkit.Failf("caller_error_event", "unexpected error after OnEvent panic: %s", errs[0].ErrorMessage)
		}
		if got := stream.Content(); got != answer {
			return evalkit.Failf("caller_answer", "got %q after OnEvent panic, want %q", got, answer)
		}
		return nil
	})
}

// Mainline 8: the framework default path (no collector plugin, no execution
// trace) must still deliver exactly one completion and match session history.
func TestDeliveryDefaultFastPathContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "delivery_default_fast_path",
		Name:                     "默认快路径交付（无插件、无 Trace）",
		Scenario:                 "不注入 Collector/ExecutionTrace 的普通 Runner.Run 仍交付唯一 completion、完整回答与一致的会话历史",
		Mainline:                 evalkit.MainlineDelivery,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"default_path", "delivery", "no_trace"},
		ExpectTerminal:           evalkit.TerminalCompleted,
		ExpectTrajectoryComplete: boolPtr(false),
		ExpectedRuns:             intPtr(1),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		answer := uniqueToken("FAST-PATH")
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		appName := "default-path-app"
		sid := sessionID("default-path")
		r := runner.NewRunner(appName, llmagent.New(
			"default-path-agent",
			llmagent.WithModel(scripted.New("default-path-model", scripted.Text("FAST-", answer))),
			llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
		), runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		events, err := r.Run(ctx, "u1", sid, model.NewUserMessage("hello"))
		if err != nil {
			return fmt.Errorf("default run: %w", err)
		}
		stream := evalkit.ConsumeContext(ctx, events)
		run.UseSnapshot(callerStreamSnapshot("default_fast_path", stream))
		sess := getSessionOrNil(ctx, sessions, appName, "u1", sid)

		run.Assert(evalkit.AssertStreamCompletions(stream, 1))
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, answer))
		run.Assert(evalkit.AssertSessionContains(sess, answer))
		for _, result := range evalkit.AssertSessionMatchesStream(stream, sess) {
			run.Assert(result)
		}
		partials := partialEventContents(stream)
		run.Assert(evalkit.AssertionResult{
			Name:     "default_path_forwards_partials",
			Passed:   len(partials) > 0,
			Expected: "streaming partial chunks on the default path",
			Actual:   partials,
			Message:  "the no-plugin fast path must not collapse streaming into one final frame",
		})
		return nil
	})
}

// callerStreamSnapshot records caller-observed evidence for a no-plugin
// Runner.Run so the trial artifact preserves events, answer, and terminal state
// without attaching Collector or ExecutionTrace to the framework path.
func callerStreamSnapshot(label string, stream *evalkit.Stream) evalkit.TraceSnapshot {
	if stream == nil {
		return evalkit.TraceSnapshot{Terminal: evalkit.TerminalIncomplete}
	}
	terminal := stream.Terminal()
	var drainErr string
	if stream.DrainErr != nil {
		drainErr = stream.DrainErr.Error()
		if errors.Is(stream.DrainErr, context.DeadlineExceeded) {
			terminal = evalkit.TerminalTimedOut
		} else if terminal == evalkit.TerminalCompleted {
			terminal = evalkit.TerminalIncomplete
		}
	}
	completions := stream.Completions()
	errs := stream.Errors()
	var (
		requestID            string
		finalAuthor          string
		runOutcome           string
		lastObject           string
		completionsWithError int
		errorMessages        []string
		authorsSeen          []string
	)
	seenAuthor := make(map[string]struct{})
	for _, evt := range stream.Events {
		if requestID == "" && evt.RequestID != "" {
			requestID = evt.RequestID
		}
		if evt.Author != "" {
			if _, ok := seenAuthor[evt.Author]; !ok {
				seenAuthor[evt.Author] = struct{}{}
				authorsSeen = append(authorsSeen, evt.Author)
			}
		}
		if evt.IsAssistantFinal() && evt.Author != "" {
			finalAuthor = evt.Author
		}
		if evt.IsCompletion {
			if evt.RunOutcome != "" {
				runOutcome = evt.RunOutcome
			}
			if evt.HasError {
				completionsWithError++
			}
		}
		if evt.HasError && evt.ErrorMessage != "" {
			errorMessages = append(errorMessages, evt.ErrorMessage)
		}
	}
	if len(stream.Events) > 0 {
		lastObject = stream.Events[len(stream.Events)-1].Object
	}
	finalAnswer := strings.TrimSpace(stream.Content())
	caller := &evalkit.CallerSummary{
		EventCount:      len(stream.Events),
		CompletionCount: len(completions),
		Terminal:        terminal,
		ErrorCount:      len(errs),
		LastObject:      lastObject,
		DrainErr:        drainErr,
	}
	runSnap := evalkit.RunSnapshot{
		Label:                label,
		RequestID:            requestID,
		Terminal:             terminal,
		RunOutcome:           runOutcome,
		CompletionCount:      len(completions),
		CompletionsWithError: completionsWithError,
		ErrorMessages:        errorMessages,
		FinalAnswer:          finalAnswer,
		FinalAuthor:          finalAuthor,
		TrajectoryComplete:   false,
		Caller:               caller,
	}
	return evalkit.TraceSnapshot{
		AuthorsSeen:          authorsSeen,
		FinalAuthor:          finalAuthor,
		FinalAnswer:          finalAnswer,
		Terminal:             terminal,
		RunOutcome:           runOutcome,
		CallerDrainErr:       drainErr,
		CompletionCount:      len(completions),
		CompletionsWithError: completionsWithError,
		ErrorMessages:        errorMessages,
		Runs:                 []evalkit.RunSnapshot{runSnap},
		CallerEvents:         append([]evalkit.EventRecord(nil), stream.Events...),
		TrajectoryComplete:   false,
	}
}

type erroringOnEventPlugin struct{}

func (p erroringOnEventPlugin) Name() string { return "erroring-on-event" }

func (p erroringOnEventPlugin) Register(reg *plugin.Registry) {
	reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		if e != nil && e.Response != nil && !e.IsUserMessage() && !e.IsRunnerCompletion() {
			return nil, errors.New("plugin on_event failed")
		}
		return nil, nil
	})
}

// Mainline 8: an OnEvent plugin error must not drop events or abort a healthy
// run; the caller still receives the answer and a single completion.
func TestDeliveryOnEventPluginErrorContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "delivery_onevent_plugin_error",
		Name:     "OnEvent 插件返回错误时交付不受影响",
		Scenario: "OnEvent 插件对助手事件返回 error：框架记录错误但继续交付事件、回答、唯一 completion 与会话历史",
		Mainline: evalkit.MainlineDelivery,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"plugin", "on_event", "delivery"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		answer := uniqueToken("ON-EVENT-OK")
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		appName := "onevent-error-app"
		sid := sessionID("onevent-error")
		r := runner.NewRunner(appName, llmagent.New(
			"onevent-error-agent",
			llmagent.WithModel(scripted.New("onevent-error-model", scripted.Reply(answer))),
		), runner.WithSessionService(sessions), runner.WithPlugins(erroringOnEventPlugin{}))
		t.Cleanup(func() { _ = r.Close() })

		events, err := r.Run(ctx, "u1", sid, model.NewUserMessage("hi"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()
		sess := getSessionOrNil(ctx, sessions, appName, "u1", sid)

		run.Assert(evalkit.AssertStreamCompletions(stream, 1))
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, answer))
		run.Assert(evalkit.AssertSessionContains(sess, answer))
		run.Assert(evalkit.AssertTerminal(&snap, evalkit.TerminalCompleted))
		return nil
	})
}

// Mainline 8: an AfterTool panic must be converted into tool error feedback so
// the model can still produce a clean final answer.
func TestDeliveryAfterToolPanicRecoveryContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "delivery_after_tool_panic_recovery",
		Name:     "AfterTool 回调 Panic 回填（契约）",
		Scenario: "AfterTool 回调 panic 被捕获为工具错误结果，按 call_id 回填后模型继续产出最终回答",
		Mainline: evalkit.MainlineDelivery,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"panic", "callback", "after_tool"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		noopTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				return map[string]any{"ok": true}, nil
			},
			function.WithName("noop"),
			function.WithDescription("No-op tool."),
		)
		ag := llmagent.New("after-tool-panic-agent",
			llmagent.WithModel(scripted.New("after-tool-panic-model",
				scripted.ToolCall("call-after-panic", "noop", map[string]any{}),
				scripted.Reply("RECOVERED-AFTER-TOOL-PANIC"),
			)),
			llmagent.WithTools([]tool.Tool{noopTool}),
			llmagent.WithToolCallbacks(tool.NewCallbacks().RegisterAfterTool(
				func(_ context.Context, _ *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
					panic("boom-after-tool")
				},
			)),
		)
		r := newRunner(t, "after-tool-panic-app", ag)
		run.Collector.CaptureRequests(true)
		ev, err := r.Run(ctx, "u1", sessionID("atp"), model.NewUserMessage("go"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, "RECOVERED-AFTER-TOOL-PANIC"))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-after-panic", "boom-after-tool"))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		return nil
	})
}

func countUserMessages(sess *session.Session, token string) int {
	if sess == nil || token == "" {
		return 0
	}
	count := 0
	for _, evt := range sess.GetEvents() {
		if !evt.IsUserMessage() {
			continue
		}
		for _, choice := range evt.Choices {
			if strings.Contains(choice.Message.Content, token) ||
				strings.Contains(choice.Delta.Content, token) {
				count++
				break
			}
		}
	}
	return count
}

func toolResultOf(snap evalkit.TraceSnapshot, callID string) string {
	for _, call := range snap.ToolCalls {
		if call.CallID == callID && call.ResultObserved {
			return call.Result
		}
	}
	return ""
}

func toolResultContains(snap evalkit.TraceSnapshot, callID, token string) bool {
	result := toolResultOf(snap, callID)
	return result != "" && strings.Contains(result, token)
}

func partialEventContents(stream *evalkit.Stream) []string {
	if stream == nil {
		return nil
	}
	var out []string
	for _, rec := range stream.Events {
		if rec.IsPartial && rec.Content != "" {
			out = append(out, rec.Content)
		}
	}
	return out
}
