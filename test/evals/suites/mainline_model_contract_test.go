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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	openaiopt "github.com/openai/openai-go/option"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/failover"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/fakeopenai"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// Mainline 3: the tool-iteration cap must stop execution at exactly the limit
// and still produce a tool-free finalization request and an answer.
func TestModelToolIterationLimit(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "model_tool_iteration_limit",
		Name:     "工具调用上限触发收尾",
		Scenario: "MaxToolIterations=2 且脚本连续请求工具：工具恰好执行 2 次，第三次请求不带工具，调用方收到最终回答",
		Mainline: evalkit.MainlineModel,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"max_tool_iterations", "finalization"},
		RunExpectations: []evalkit.RunExpectation{
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
			{Terminal: evalkit.TerminalError, TrajectoryComplete: boolPtr(false)},
			{Terminal: evalkit.TerminalError, TrajectoryComplete: boolPtr(false)},
		},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		var calls atomic.Int32
		stepTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				n := calls.Add(1)
				return map[string]any{"completed_step": n}, nil
			},
			function.WithName("advance_step"),
			function.WithDescription("Advance the workflow by one step."),
		)
		ag := llmagent.New(
			"iteration-limit-agent",
			llmagent.WithModel(scripted.New("iteration-limit-model",
				scripted.ToolCall("call-1", "advance_step", map[string]any{"step": 1}),
				scripted.ToolCall("call-2", "advance_step", map[string]any{"step": 2}),
				scripted.Reply("FINAL-SUMMARY"),
			)),
			llmagent.WithTools([]tool.Tool{stepTool}),
			llmagent.WithMaxToolIterations(2),
			llmagent.WithToolIterationLimitFinalization(""),
		)
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("iteration-limit-app", ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		events, err := r.Run(ctx, "u1", "iteration-limit", model.NewUserMessage("run steps"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "tool_executed_exactly_at_limit",
			Passed:   calls.Load() == 2,
			Expected: 2,
			Actual:   calls.Load(),
			Message:  "the cap must stop the third tool execution",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "finalization_request_has_no_tools",
			Passed:   len(snap.RequestTools) >= 3 && len(snap.RequestTools[0]) > 0 && len(snap.RequestTools[1]) > 0 && len(snap.RequestTools[2]) == 0,
			Expected: "third request exposes no tools",
			Actual:   snap.RequestTools,
			Message:  "finalization must ask the model to answer without tools",
		})
		run.Assert(evalkit.AssertStreamContains(stream, "FINAL-SUMMARY"))
		run.Assert(evalkit.AssertionResult{
			Name:     "tool_calls_closed",
			Passed:   snap.TrajectoryComplete,
			Expected: "all executed tool calls have results",
			Actual:   snap.TrajectoryComplete,
			Message:  "a capped loop must not leave an open tool call",
		})

		runLimitScenario := func(label string, finalization bool) (*evalkit.Collector, *evalkit.Stream, error) {
			var limitCalls atomic.Int32
			limitTool := function.NewFunctionTool(
				func(_ context.Context, _ struct{}) (map[string]any, error) {
					limitCalls.Add(1)
					return map[string]any{"step": limitCalls.Load()}, nil
				},
				function.WithName("advance_step"),
				function.WithDescription("Advance the workflow by one step."),
			)
			scriptedModel := scripted.New("limit-"+label,
				scripted.ToolCall("call-1", "advance_step", map[string]any{"step": 1}),
				scripted.ToolCall("call-2", "advance_step", map[string]any{"step": 2}),
				scripted.ToolCall("call-3", "advance_step", map[string]any{"step": 3}),
			)
			opts := []llmagent.Option{
				llmagent.WithModel(scriptedModel),
				llmagent.WithTools([]tool.Tool{limitTool}),
				llmagent.WithMaxToolIterations(2),
			}
			if finalization {
				opts = append(opts, llmagent.WithToolIterationLimitFinalization(""))
			}
			limitAgent := llmagent.New("iteration-limit-"+label, opts...)
			limitRunner := newRunner(t, "iteration-limit-"+label, limitAgent)
			c, runOpts, err := run.NewRun(label)
			if err != nil {
				return nil, nil, err
			}
			events, err := limitRunner.Run(ctx, "u1", sessionID("iteration-limit-"+label),
				model.NewUserMessage("run steps"), runOpts...)
			if err != nil {
				return nil, nil, fmt.Errorf("%s run: %w", label, err)
			}
			stream := c.ConsumeContext(ctx, events)
			run.Assert(evalkit.AssertionResult{
				Name:     "tool_executed_at_limit:" + label,
				Passed:   limitCalls.Load() == 2,
				Expected: 2,
				Actual:   limitCalls.Load(),
				Message:  "the third tool call must be rejected before execution",
			})
			return c, stream, nil
		}

		cNoFinal, stNoFinal, err := runLimitScenario("no_finalization", false)
		if err != nil {
			return err
		}
		run.Assert(evalkit.AssertStreamTerminal(stNoFinal, evalkit.TerminalError))
		run.Assert(evalkit.AssertionResult{
			Name:     "over_limit_reports_flow_error",
			Passed:   streamErrorContains(stNoFinal, "max tool iterations (2) exceeded"),
			Expected: "max tool iterations (2) exceeded",
			Actual:   streamErrorMessages(stNoFinal),
			Message:  "exceeding the cap without finalization must end with a flow error",
		})

		cFinal, stFinal, err := runLimitScenario("finalization_rejects_tool", true)
		if err != nil {
			return err
		}
		run.Assert(evalkit.AssertStreamTerminal(stFinal, evalkit.TerminalError))
		run.Assert(evalkit.AssertionResult{
			Name:     "finalization_rejects_tool_call",
			Passed:   streamErrorContains(stFinal, "tool calls are disabled during call limit finalization"),
			Expected: "tool calls are disabled during call limit finalization",
			Actual:   streamErrorMessages(stFinal),
			Message:  "a model that ignores the tool-free finalization request must be rejected",
		})
		run.UseSnapshot(evalkit.MergeSnapshots(snap, cNoFinal.Snapshot(), cFinal.Snapshot()))
		return nil
	})
}

// Mainline 3 (protocol level): Chat Completions SSE tool call arguments split
// across 3 chunks must assemble into a single tool execution and roundtrip.
func TestModelSSEFragmentedToolCallsChat(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "model_sse_fragmented_tool_calls_chat",
		Name:     "Chat Completions SSE 分帧工具调用拼接",
		Scenario: "通过 httptest 假端点将单个 tool call 参数拆成 3 个 SSE chunk 返回，验证 openai 适配器拼成 1 次执行并正确回填",
		Mainline: evalkit.MainlineModel,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "chat_completions",
		Tags:     []string{"sse", "streaming", "protocol"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		invoiceCode := uniqueToken("INV")
		var toolExecs atomic.Int32
		var seenOrderID atomic.Value

		srv := fakeopenai.New(
			fakeopenai.ChatSSEToolCall("call-sse-chat", "lookup_order", `{"ord`, `er_id":"`, `ORD-7742"}`),
			fakeopenai.ChatSSEText("Invoice is ", invoiceCode),
		)
		t.Cleanup(srv.Close)

		lookupTool := function.NewFunctionTool(
			func(_ context.Context, args orderLookupArgs) (orderLookupResult, error) {
				toolExecs.Add(1)
				seenOrderID.Store(args.OrderID)
				return orderLookupResult{OrderID: args.OrderID, InvoiceCode: invoiceCode, TotalUSD: 741.83}, nil
			},
			function.WithName("lookup_order"),
			function.WithDescription("Look up an order."),
		)
		m := openai.New("fake-chat",
			openai.WithAPIKey("test-key"),
			openai.WithBaseURL(srv.BaseURLV1()),
		)
		ag := llmagent.New(
			"sse-chat-agent",
			llmagent.WithModel(m),
			llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
			llmagent.WithTools([]tool.Tool{lookupTool}),
		)
		r := newRunner(t, "sse-chat-app", ag)
		events, err := r.Run(ctx, "u1", sessionID("sse-chat"), model.NewUserMessage("lookup ORD-7742"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()
		httpReqs := srv.Requests()

		gotOrderID, _ := seenOrderID.Load().(string)
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "fragmented_tool_executed_once",
			Passed:   toolExecs.Load() == 1 && gotOrderID == "ORD-7742",
			Expected: "1 execution with order_id=ORD-7742",
			Actual:   fmt.Sprintf("execs=%d order_id=%q", toolExecs.Load(), gotOrderID),
			Message:  "3 SSE argument chunks must produce exactly one assembled tool invocation",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "chat_wire_tool_roundtrip",
			Passed:   len(httpReqs) == 2 && chatWireHasToolResult(httpReqs[1].RawBody, "call-sse-chat", invoiceCode),
			Expected: "2 HTTP requests; second has role=tool tool_call_id=call-sse-chat with invoice code",
			Actual:   chatWireSummary(httpReqs),
			Message:  "wire HTTP request 2 must serialize the tool result back to the provider",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-sse-chat", invoiceCode))
		run.Assert(evalkit.AssertStreamContains(stream, invoiceCode))
		return nil
	})
}

// Mainline 3 (protocol level): two tool calls in one Chat Completions SSE
// response with interleaved argument chunks must stay correlated by index.
func TestModelSSEInterleavedToolCallsChat(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "model_sse_interleaved_tool_calls_chat",
		Name:     "Chat Completions 多工具交错分帧",
		Scenario: "同一响应内两个 tool call 的参数分片按 index 0/1 交替到达，JSON 参数不得串线，两次执行按各自 call_id 回填",
		Mainline: evalkit.MainlineModel,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "chat_completions",
		Tags:     []string{"sse", "streaming", "protocol", "parallel_tools"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		var sumCalls, mulCalls atomic.Int32
		var sumResult, mulResult atomic.Value

		srv := fakeopenai.New(
			fakeopenai.ChatSSEToolCalls(
				fakeopenai.ToolCallChunks{ID: "call-add", Name: "add_numbers", ArgChunks: []string{`{"a":2,`, `"b":3}`}},
				fakeopenai.ToolCallChunks{ID: "call-mul", Name: "mul_numbers", ArgChunks: []string{`{"a":4,`, `"b":5}`}},
			),
			fakeopenai.ChatSSEText("BOTH-", "DONE"),
		)
		t.Cleanup(srv.Close)

		addTool := function.NewFunctionTool(
			func(_ context.Context, args struct {
				A int `json:"a"`
				B int `json:"b"`
			}) (int, error) {
				sumCalls.Add(1)
				sum := args.A + args.B
				sumResult.Store(sum)
				return sum, nil
			},
			function.WithName("add_numbers"),
			function.WithDescription("Add two numbers."),
		)
		mulTool := function.NewFunctionTool(
			func(_ context.Context, args struct {
				A int `json:"a"`
				B int `json:"b"`
			}) (int, error) {
				mulCalls.Add(1)
				product := args.A * args.B
				mulResult.Store(product)
				return product, nil
			},
			function.WithName("mul_numbers"),
			function.WithDescription("Multiply two numbers."),
		)
		m := openai.New("fake-interleaved",
			openai.WithAPIKey("test-key"),
			openai.WithBaseURL(srv.BaseURLV1()),
		)
		ag := llmagent.New(
			"interleaved-agent",
			llmagent.WithModel(m),
			llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
			llmagent.WithTools([]tool.Tool{addTool, mulTool}),
		)
		r := newRunner(t, "interleaved-app", ag)
		events, err := r.Run(ctx, "u1", sessionID("interleaved"), model.NewUserMessage("do both"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()
		httpReqs := srv.Requests()

		sum, _ := sumResult.Load().(int)
		product, _ := mulResult.Load().(int)
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "interleaved_arguments_not_mixed",
			Passed:   sumCalls.Load() == 1 && mulCalls.Load() == 1 && sum == 5 && product == 20,
			Expected: "add(2,3)=5 mul(4,5)=20 once each",
			Actual:   fmt.Sprintf("addCalls=%d sum=%d mulCalls=%d product=%d", sumCalls.Load(), sum, mulCalls.Load(), product),
			Message:  "interleaved chunks must be assembled by tool call index, not arrival order",
		})
		run.Assert(evalkit.AssertionResult{
			Name: "wire_results_correlated",
			Passed: len(httpReqs) == 2 &&
				chatWireToolResultContent(httpReqs[1].RawBody, "call-add") == "5" &&
				chatWireToolResultContent(httpReqs[1].RawBody, "call-mul") == "20",
			Expected: "role=tool call-add -> 5 and call-mul -> 20",
			Actual:   chatWireSummary(httpReqs),
			Message:  "each tool result must be serialized under its own call_id",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-add", "5"))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-mul", "20"))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		return nil
	})
}

// two-hop dependent tool roundtrip (function_call -> function_call_output).
func TestModelSSEFragmentedToolCallsResponses(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "model_sse_fragmented_tool_calls_responses",
		Name:     "Responses SSE 分帧拼接与两跳闭环",
		Scenario: "通过 httptest Responses 假端点分帧下发两跳 function_call，验证适配器只执行一次且两跳 function_call_output 完整回传",
		Mainline: evalkit.MainlineModel,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "responses",
		Tags:     []string{"sse", "streaming", "responses", "protocol"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		unlockCode := uniqueToken("CODE")
		finalSecret := uniqueToken("WIN")
		var lookupCalls, redeemCalls atomic.Int32

		srv := fakeopenai.New(
			fakeopenai.ResponsesSSEToolCall("resp-1", "fc-1", "call-r1", "lookup_ticket", `{"tick`, `et_id":"`, `TKT-904"}`),
			fakeopenai.ResponsesSSEToolCall("resp-2", "fc-2", "call-r2", "redeem_code", `{"unlock`, `_code":"`, unlockCode+`"}`),
			fakeopenai.ResponsesSSEText("resp-3", "msg-3", "Final: ", finalSecret),
		)
		t.Cleanup(srv.Close)

		lookupTicket := function.NewFunctionTool(
			func(_ context.Context, args struct {
				TicketID string `json:"ticket_id"`
			}) (map[string]any, error) {
				lookupCalls.Add(1)
				if args.TicketID != "TKT-904" {
					return nil, fmt.Errorf("unexpected ticket_id %q", args.TicketID)
				}
				return map[string]any{"ticket_id": args.TicketID, "unlock_code": unlockCode}, nil
			},
			function.WithName("lookup_ticket"),
			function.WithDescription("Look up a ticket."),
		)
		redeemCode := function.NewFunctionTool(
			func(_ context.Context, args struct {
				UnlockCode string `json:"unlock_code"`
			}) (map[string]any, error) {
				redeemCalls.Add(1)
				if args.UnlockCode != unlockCode {
					return nil, fmt.Errorf("unexpected unlock_code %q", args.UnlockCode)
				}
				return map[string]any{"final_secret": finalSecret}, nil
			},
			function.WithName("redeem_code"),
			function.WithDescription("Redeem an unlock code."),
		)

		m := responses.New("fake-responses",
			responses.WithAPIKey("test-key"),
			responses.WithBaseURL(srv.URL()),
		)
		ag := llmagent.New(
			"sse-responses-agent",
			llmagent.WithModel(m),
			llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
			llmagent.WithTools([]tool.Tool{lookupTicket, redeemCode}),
		)
		r := newRunner(t, "sse-responses-app", ag)
		events, err := r.Run(ctx, "u1", sessionID("sse-resp"), model.NewUserMessage("redeem TKT-904"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		httpReqs := srv.Requests()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "each_hop_executed_once",
			Passed:   lookupCalls.Load() == 1 && redeemCalls.Load() == 1,
			Expected: "lookup=1 redeem=1",
			Actual:   fmt.Sprintf("lookup=%d redeem=%d", lookupCalls.Load(), redeemCalls.Load()),
			Message:  "fragmented Responses tool calls must execute once per hop",
		})
		run.Assert(evalkit.AssertionResult{
			Name: "responses_wire_outputs_forwarded",
			Passed: len(httpReqs) == 3 &&
				responsesWireHasFunctionOutput(httpReqs[1].RawBody, "call-r1", unlockCode) &&
				responsesWireHasFunctionOutput(httpReqs[2].RawBody, "call-r2", finalSecret),
			Expected: "3 HTTP requests forwarding call-r1 output (unlock code) and call-r2 output (final secret)",
			Actual:   len(httpReqs),
			Message:  "Responses adapter must serialize function_call_output across hops",
		})
		run.Assert(evalkit.AssertStreamContains(stream, finalSecret))
		return nil
	})
}

// Mainline 3 (protocol level): a transient HTTP 5xx before the first frame must
// be retried by the OpenAI SDK and then deliver the successful SSE answer.
func TestModelOpenAIRetryContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "model_openai_retry_contract",
		Name:     "OpenAI 5xx 首帧前重试（契约）",
		Scenario: "首个 HTTP 请求返回 500，SDK 在同一运行内重试并完成流式回答；调用方只看到成功结果",
		Mainline: evalkit.MainlineModel,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "chat_completions",
		Tags:     []string{"retry", "protocol", "sse"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		token := uniqueToken("RETRIED")
		srv := fakeopenai.New(
			fakeopenai.ErrorJSON(500, "server_error", "transient upstream"),
			fakeopenai.ChatSSEText("ANSWER:", token),
		)
		t.Cleanup(srv.Close)
		m := openai.New("fake-retry",
			openai.WithAPIKey("test-key"),
			openai.WithBaseURL(srv.BaseURLV1()),
			openai.WithOpenAIOptions(openaiopt.WithMaxRetries(1)),
		)
		ag := llmagent.New("retry-agent",
			llmagent.WithModel(m),
			llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
		)
		r := newRunner(t, "retry-app", ag)
		events, err := r.Run(ctx, "u1", sessionID("retry"), model.NewUserMessage("hello"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, token))
		run.Assert(evalkit.AssertionResult{
			Name:     "sdk_retried_once",
			Passed:   len(srv.Requests()) == 2,
			Expected: 2,
			Actual:   len(srv.Requests()),
			Message:  "a pre-frame 500 must be retried exactly once by the SDK",
		})
		return nil
	})
}

// decode valid JSON into Event.StructuredOutput and OutputKey, and fail cleanly
// on invalid JSON without setting StructuredOutput.
func TestModelStructuredOutputContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "model_structured_output_contract",
		Name:     "结构化输出 Schema、反序列化与非法 JSON 处理",
		Scenario: "正例：下发 Schema、合法 JSON 填入 StructuredOutput 与 OutputKey；反例：非法 JSON 不误标 StructuredOutputSeen 且平稳结束",
		Mainline: evalkit.MainlineModel,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"structured_output", "schema"},
		RunExpectations: []evalkit.RunExpectation{
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
		},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		const validJSON = `{"name":"Shanghai Waterfront","address":"Zhongshan East 1st Rd","city":"Shanghai","category":"landmark","rating":4.8,"price_level":"free","notes":"riverfront"}`

		// Run 1: valid JSON populates Event.StructuredOutput and Session.State[output_key].
		agValid := llmagent.New(
			"so-valid-agent",
			llmagent.WithModel(scripted.New("so-valid-model", scripted.Reply(validJSON))),
			llmagent.WithStructuredOutputJSON(new(placeRecommendation), true, "Place recommendation"),
			llmagent.WithOutputKey("place_result"),
		)
		rValid, sessValid := newRunnerWithSessions(t, "so-valid-app", agValid)
		cValid, optsValid, err := run.NewRun("valid_json")
		if err != nil {
			return err
		}
		cValid.CaptureRequests(true)
		sidValid := sessionID("so-valid")
		evValid, err := rValid.Run(ctx, "u1", sidValid, model.NewUserMessage("recommend"), optsValid...)
		if err != nil {
			return fmt.Errorf("valid run: %w", err)
		}
		cValid.ConsumeContext(ctx, evValid)

		// Run 2: invalid JSON must fail structured output parsing.
		agInvalid := llmagent.New(
			"so-invalid-agent",
			llmagent.WithModel(scripted.New("so-invalid-model", scripted.Reply("{not valid json"))),
			llmagent.WithStructuredOutputJSON(new(placeRecommendation), true, "Place recommendation"),
		)
		rInvalid := newRunner(t, "so-invalid-app", agInvalid)
		cInvalid, optsInvalid, err := run.NewRun("invalid_json")
		if err != nil {
			return err
		}
		cInvalid.CaptureRequests(true)
		evInvalid, err := rInvalid.Run(ctx, "u1", sessionID("so-invalid"), model.NewUserMessage("recommend"), optsInvalid...)
		if err != nil {
			return fmt.Errorf("invalid run: %w", err)
		}
		streamInvalid := cInvalid.ConsumeContext(ctx, evInvalid)

		snapValid := cValid.Snapshot()
		snapInvalid := cInvalid.Snapshot()
		run.UseSnapshot(evalkit.MergeSnapshots(snapValid, snapInvalid))

		run.Assert(evalkit.AssertRequestStructuredOutput(&snapValid, 0, ""))
		run.Assert(evalkit.AssertStructuredOutputReceived(&snapValid))
		var decoded placeRecommendation
		run.Assert(evalkit.AssertStrictJSON(&snapValid, &decoded))
		sess := getSessionOrNil(ctx, sessValid, "so-valid-app", "u1", sidValid)
		var stateVal string
		if sess != nil {
			if raw, ok := sess.GetState("place_result"); ok {
				stateVal = string(raw)
			}
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "structured_output_persisted_to_output_key",
			Passed:   strings.Contains(stateVal, "Shanghai Waterfront"),
			Expected: "Session.State[place_result] contains Shanghai Waterfront",
			Actual:   stateVal,
			Message:  "OutputKey must persist structured output payload",
		})
		run.Assert(evalkit.AssertStreamTerminal(streamInvalid, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "invalid_json_not_marked_structured_output",
			Passed:   !snapInvalid.StructuredOutputSeen,
			Expected: false,
			Actual:   snapInvalid.StructuredOutputSeen,
			Message:  "invalid JSON must not populate Event.StructuredOutput",
		})
		return nil
	})
}

// Mainline 3: model/failover switches on pre-first-frame SystemError and
// APIError, and MUST NOT switch once the primary has emitted its first frame.
func TestModelFailoverContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "model_failover_contract",
		Name:                     "主备模型切换边界（首帧前切换、首帧后不切）",
		Scenario:                 "首帧前 SystemError 与 APIError 均切备成功；首帧已发出后中途断流绝不切备重放",
		Mainline:                 evalkit.MainlineModel,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"failover", "streaming"},
		ExpectTrajectoryComplete: boolPtr(false),
		RunExpectations: []evalkit.RunExpectation{
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
			{Terminal: evalkit.TerminalError, TrajectoryComplete: boolPtr(false)},
		},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		tok1 := uniqueToken("BACKUP-SYS")
		tok2 := uniqueToken("BACKUP-API")

		// Run 1: pre-first-frame SystemError -> switches to backup.
		p1 := scripted.New("primary-sys", scripted.SystemError(errors.New("503 primary down")))
		b1 := scripted.New("backup-sys", scripted.Reply(tok1))
		fm1, err := failover.New(failover.WithCandidates(p1, b1))
		if err != nil {
			return err
		}
		r1 := newRunner(t, "failover-sys-app", llmagent.New("failover-sys", llmagent.WithModel(fm1)))
		c1, opts1, err := run.NewRun("pre_frame_system_err")
		if err != nil {
			return err
		}
		ev1, err := r1.Run(ctx, "u1", sessionID("failover-1"), model.NewUserMessage("hi"), opts1...)
		if err != nil {
			return fmt.Errorf("run 1: %w", err)
		}
		st1 := c1.ConsumeContext(ctx, ev1)

		// Run 2: pre-first-frame APIError -> switches to backup.
		p2 := scripted.New("primary-api", scripted.APIError(model.ErrorTypeAPIError, "upstream overloaded"))
		b2 := scripted.New("backup-api", scripted.Reply(tok2))
		fm2, err := failover.New(failover.WithCandidates(p2, b2))
		if err != nil {
			return err
		}
		r2 := newRunner(t, "failover-api-app", llmagent.New("failover-api", llmagent.WithModel(fm2)))
		c2, opts2, err := run.NewRun("pre_frame_api_err")
		if err != nil {
			return err
		}
		ev2, err := r2.Run(ctx, "u1", sessionID("failover-2"), model.NewUserMessage("hi"), opts2...)
		if err != nil {
			return fmt.Errorf("run 2: %w", err)
		}
		st2 := c2.ConsumeContext(ctx, ev2)

		// Run 3: post-first-frame mid-stream error -> MUST NOT switch to backup.
		p3 := scripted.New("primary-mid", scripted.MidStreamError("partial-head", model.ErrorTypeAPIError, "stream interrupted"))
		b3 := scripted.New("backup-unused", scripted.Reply("MUST-NOT-BE-CALLED"))
		fm3, err := failover.New(failover.WithCandidates(p3, b3))
		if err != nil {
			return err
		}
		r3 := newRunner(t, "failover-mid-app", llmagent.New("failover-mid", llmagent.WithModel(fm3)))
		c3, opts3, err := run.NewRun("post_frame_no_failover")
		if err != nil {
			return err
		}
		ev3, err := r3.Run(ctx, "u1", sessionID("failover-3"), model.NewUserMessage("hi"), opts3...)
		if err != nil {
			return fmt.Errorf("run 3: %w", err)
		}
		st3 := c3.ConsumeContext(ctx, ev3)

		run.UseSnapshot(evalkit.MergeSnapshots(c1.Snapshot(), c2.Snapshot(), c3.Snapshot()))

		run.Assert(evalkit.AssertStreamContains(st1, tok1))
		run.Assert(evalkit.AssertionResult{
			Name:     "system_error_failover_counts",
			Passed:   p1.RequestCount() == 1 && b1.RequestCount() == 1,
			Expected: "primary=1 backup=1",
			Actual:   fmt.Sprintf("primary=%d backup=%d", p1.RequestCount(), b1.RequestCount()),
			Message:  "pre-first-frame system error must switch to backup once",
		})
		run.Assert(evalkit.AssertStreamContains(st2, tok2))
		run.Assert(evalkit.AssertionResult{
			Name:     "api_error_failover_counts",
			Passed:   p2.RequestCount() == 1 && b2.RequestCount() == 1,
			Expected: "primary=1 backup=1",
			Actual:   fmt.Sprintf("primary=%d backup=%d", p2.RequestCount(), b2.RequestCount()),
			Message:  "pre-first-frame API error must switch to backup once",
		})
		run.Assert(evalkit.AssertStreamHasError(st3))
		run.Assert(evalkit.AssertStreamExcludes(st3, "MUST-NOT-BE-CALLED"))
		run.Assert(evalkit.AssertionResult{
			Name:     "post_first_frame_does_not_failover",
			Passed:   p3.RequestCount() == 1 && b3.RequestCount() == 0,
			Expected: "primary=1 backup=0",
			Actual:   fmt.Sprintf("primary=%d backup=%d", p3.RequestCount(), b3.RequestCount()),
			Message:  "after emitting a partial frame, failover must not invoke the backup model",
		})
		return nil
	})
}

func streamErrorMessages(stream *evalkit.Stream) []string {
	if stream == nil {
		return nil
	}
	var out []string
	for _, rec := range stream.Errors() {
		out = append(out, rec.ErrorMessage)
	}
	return out
}

func streamErrorContains(stream *evalkit.Stream, substr string) bool {
	for _, msg := range streamErrorMessages(stream) {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	return false
}

type chatWireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID string `json:"id"`
	} `json:"tool_calls"`
}

func chatWireHasToolResult(body []byte, callID, token string) bool {
	var payload struct {
		Messages []chatWireMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	assistantCall := false
	toolResult := false
	for _, msg := range payload.Messages {
		for _, call := range msg.ToolCalls {
			if call.ID == callID {
				assistantCall = true
			}
		}
		if msg.Role == "tool" && msg.ToolCallID == callID &&
			strings.Contains(string(msg.Content), token) {
			toolResult = true
		}
	}
	return assistantCall && toolResult
}

func chatWireToolResultContent(body []byte, callID string) string {
	var payload struct {
		Messages []chatWireMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	for _, msg := range payload.Messages {
		if msg.Role == "tool" && msg.ToolCallID == callID {
			return strings.Trim(string(msg.Content), `"`)
		}
	}
	return ""
}

func chatWireSummary(requests []fakeopenai.RecordedRequest) []string {
	out := make([]string, 0, len(requests))
	for i, req := range requests {
		var payload struct {
			Messages []chatWireMessage `json:"messages"`
		}
		_ = json.Unmarshal(req.RawBody, &payload)
		var roles []string
		for _, msg := range payload.Messages {
			role := msg.Role
			if msg.ToolCallID != "" {
				role += ":" + msg.ToolCallID
			}
			for _, call := range msg.ToolCalls {
				role += "->" + call.ID
			}
			roles = append(roles, role)
		}
		out = append(out, fmt.Sprintf("req%d %v", i, roles))
	}
	return out
}

func responsesWireHasFunctionOutput(body []byte, callID, token string) bool {
	var payload struct {
		Input []struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	for _, item := range payload.Input {
		if item.Type == "function_call_output" && item.CallID == callID &&
			strings.Contains(string(item.Output), token) {
			return true
		}
	}
	return false
}
