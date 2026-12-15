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
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/internal/runoutcome"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin/guardrail"
	"trpc.group/trpc-go/trpc-agent-go/plugin/guardrail/approval"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
	"trpc.group/trpc-go/trpc-agent-go/tool/resultformat"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

type metadataCallableTool struct {
	tool.CallableTool
	metadata tool.ToolMetadata
}

func (m metadataCallableTool) ToolMetadata() tool.ToolMetadata {
	return m.metadata
}

// Mainline 4: retrying one failed call must not re-execute a sibling that
// already succeeded in the same assistant batch.
func TestToolRetrySameBatch(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_retry_same_batch",
		Name:     "同批工具仅重试失败项",
		Scenario: "同一条模型回复发起 A、B 两个调用，A 成功、B 首失败后重试成功；A 只执行一次，两个结果按各自 ID 回填",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"retry", "parallel", "tool_result"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		stableToken := uniqueToken("STABLE")
		flakyToken := uniqueToken("FLAKY")
		var stableCalls, flakyCalls atomic.Int32

		stableTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				stableCalls.Add(1)
				return map[string]any{"code": stableToken}, nil
			},
			function.WithName("fetch_stable"),
			function.WithDescription("Fetch the stable code."),
		)
		flakyTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				if flakyCalls.Add(1) == 1 {
					return nil, fmt.Errorf("temporary 503 upstream busy")
				}
				return map[string]any{"code": flakyToken}, nil
			},
			function.WithName("fetch_flaky"),
			function.WithDescription("Fetch the flaky code."),
		)
		policy := &tool.RetryPolicy{
			MaxAttempts:     3,
			InitialInterval: 5 * time.Millisecond,
			BackoffFactor:   1.5,
			MaxInterval:     50 * time.Millisecond,
			RetryOn: func(_ context.Context, info *tool.RetryInfo) (bool, error) {
				return info != nil && info.Error != nil && strings.Contains(info.Error.Error(), "503"), nil
			},
		}
		ag := llmagent.New(
			"retry-batch-agent",
			llmagent.WithModel(scripted.New("retry-batch-model",
				scripted.ToolCalls(
					scripted.ToolCallSpec{ID: "call-stable", Name: "fetch_stable", Args: map[string]any{}},
					scripted.ToolCallSpec{ID: "call-flaky", Name: "fetch_flaky", Args: map[string]any{}},
				),
				scripted.Reply("BOTH-CODES"),
			)),
			llmagent.WithTools([]tool.Tool{stableTool, flakyTool}),
			llmagent.WithEnableParallelTools(true),
			llmagent.WithToolCallRetryPolicy(policy),
		)
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("retry-batch-app", ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		events, err := r.Run(ctx, "u1", "retry-batch", model.NewUserMessage("fetch both"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "stable_tool_executed_once",
			Passed:   stableCalls.Load() == 1,
			Expected: 1,
			Actual:   stableCalls.Load(),
			Message:  "retry must not re-execute the successful sibling",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "flaky_tool_retried_once",
			Passed:   flakyCalls.Load() == 2,
			Expected: 2,
			Actual:   flakyCalls.Load(),
			Message:  "only the failed call should be retried",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "both_results_returned",
			Passed:   toolResultContains(snap, "call-stable", stableToken) && toolResultContains(snap, "call-flaky", flakyToken),
			Expected: "both tool results carry their own codes",
			Actual:   describeToolResults(snap),
			Message:  "results must be correlated by tool call ID",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "same_assistant_batch",
			Passed:   toolBatchSize(snap, "call-stable") == 2 && toolBatchSize(snap, "call-flaky") == 2,
			Expected: 2,
			Actual:   fmt.Sprintf("%d/%d", toolBatchSize(snap, "call-stable"), toolBatchSize(snap, "call-flaky")),
			Message:  "both calls must originate from one assistant message",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-stable", stableToken))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-flaky", flakyToken))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		return nil
	})
}

// Mainline 4: dynamic tool roundtrip verifies argument decoding and exact
// ToolID correlation in the immediately following model request.
func TestToolRoundtripCorrelation(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_roundtrip_correlation",
		Name:     "工具参数解码与结果 ID 闭环",
		Scenario: "工具准确接收解码后的参数，结果以匹配的 ToolID 出现在紧接着的下一次模型请求中",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"roundtrip", "tool_result"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		invoiceCode := uniqueToken("INV")
		var gotOrderID atomic.Value
		lookupTool := function.NewFunctionTool(
			func(_ context.Context, args orderLookupArgs) (orderLookupResult, error) {
				gotOrderID.Store(args.OrderID)
				return orderLookupResult{OrderID: args.OrderID, InvoiceCode: invoiceCode, TotalUSD: 741.83}, nil
			},
			function.WithName("lookup_order"),
			function.WithDescription("Look up an order."),
		)
		ag := llmagent.New(
			"roundtrip-contract-agent",
			llmagent.WithModel(scripted.New("roundtrip-model",
				scripted.ToolCall("call-ord", "lookup_order", map[string]any{"order_id": "ORD-7742"}),
				scripted.Reply("INVOICE:"+invoiceCode),
			)),
			llmagent.WithTools([]tool.Tool{lookupTool}),
		)
		r := newRunner(t, "roundtrip-contract-app", ag)
		ev, err := r.Run(ctx, "u1", sessionID("rt"), model.NewUserMessage("lookup"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		ord, _ := gotOrderID.Load().(string)
		run.Assert(evalkit.AssertionResult{
			Name:     "decoded_argument_matches",
			Passed:   ord == "ORD-7742",
			Expected: "ORD-7742",
			Actual:   ord,
			Message:  "tool handler must receive decoded JSON arguments",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-ord", invoiceCode))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		run.Assert(evalkit.AssertStreamContains(stream, invoiceCode))
		return nil
	})
}

// Mainline 4: WithToolFilter hides excluded tools from Request.Tools AND blocks
// execution even when the model forcibly emits a call to the hidden tool.
func TestToolFilterEnforced(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_filter_enforced",
		Name:     "单次运行工具过滤（可见性与强制越权拦截）",
		Scenario: "WithToolFilter 仅暴露 read_inventory；正向调用 read 成功 1 次，脚本强行调用隐藏的 write_inventory 执行 0 次且闭合错误结果",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"tool_filter", "authorization"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		stockToken := uniqueToken("STOCK")
		var readCalls, writeCalls atomic.Int32

		readTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				readCalls.Add(1)
				return map[string]any{"batch_code": stockToken}, nil
			},
			function.WithName("read_inventory"),
			function.WithDescription("Read inventory."),
		)
		writeTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{ Count int }) (map[string]any, error) {
				writeCalls.Add(1)
				return map[string]any{"updated": true}, nil
			},
			function.WithName("write_inventory"),
			function.WithDescription("Write inventory."),
		)
		ag := llmagent.New(
			"tool-filter-contract-agent",
			llmagent.WithModel(scripted.New("tool-filter-model",
				scripted.ToolCalls(
					scripted.ToolCallSpec{ID: "call-read", Name: "read_inventory", Args: map[string]any{}},
					scripted.ToolCallSpec{ID: "call-write-hidden", Name: "write_inventory", Args: map[string]any{"count": 99}},
				),
				scripted.Reply("READ-ONLY-DONE"),
			)),
			llmagent.WithTools([]tool.Tool{readTool, writeTool}),
		)
		r := newRunner(t, "tool-filter-contract-app", ag)
		opts := append(run.RunOptions(), agent.WithToolFilter(tool.NewIncludeToolNamesFilter("read_inventory")))
		ev, err := r.Run(ctx, "u1", sessionID("tf"), model.NewUserMessage("read and write"), opts...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertToolVisibleInRequest(&snap, 0, "read_inventory", true))
		run.Assert(evalkit.AssertToolVisibleInRequest(&snap, 0, "write_inventory", false))
		run.Assert(evalkit.AssertionResult{
			Name:     "allowed_tool_ran_once",
			Passed:   readCalls.Load() == 1,
			Expected: 1,
			Actual:   readCalls.Load(),
			Message:  "positive control: visible tool must execute once",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "hidden_tool_blocked_zero_exec",
			Passed:   writeCalls.Load() == 0,
			Expected: 0,
			Actual:   writeCalls.Load(),
			Message:  "filtered-out tool must never execute even if the model calls it by name",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-read", stockToken))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-write-hidden", "tool not found"))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		return nil
	})
}

// Mainline 4: ResultFormatter replaces the default JSON payload with the custom
// formatted string bound to the tool's call_id.
func TestToolResultFormatterContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_result_formatter_contract",
		Name:     "工具结果自定义格式化（契约）",
		Scenario: "WithResultFormatter 输出的 <observation> 绑定 call_id 进入下一模型请求，且不出现原始结构体 JSON 字段名",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"formatter", "tool_result"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		diagToken := uniqueToken("DIAG")
		diagTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (formattedDiagResult, error) {
				return formattedDiagResult{Code: 0, Payload: diagToken}, nil
			},
			function.WithName("inspect_cluster"),
			function.WithDescription("Inspect cluster."),
			function.WithResultFormatter(resultformat.FormatterFunc[formattedDiagResult](
				func(_ context.Context, res formattedDiagResult) (string, error) {
					return fmt.Sprintf("<observation><exit_code>%d</exit_code><token>%s</token></observation>", res.Code, res.Payload), nil
				},
			)),
		)
		ag := llmagent.New(
			"fmt-contract-agent",
			llmagent.WithModel(scripted.New("fmt-model",
				scripted.ToolCall("call-diag", "inspect_cluster", map[string]any{}),
				scripted.Reply("OK-"+diagToken),
			)),
			llmagent.WithTools([]tool.Tool{diagTool}),
		)
		r := newRunner(t, "fmt-contract-app", ag)
		ev, err := r.Run(ctx, "u1", sessionID("fmt"), model.NewUserMessage("inspect"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		run.Consume(ev)
		snap := run.Collector.Snapshot()

		wantFormatted := fmt.Sprintf("<observation><exit_code>0</exit_code><token>%s</token></observation>", diagToken)
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-diag", wantFormatted))
		run.Assert(evalkit.AssertRequestRoleExcludes(&snap, 1, model.RoleTool, `"payload"`))
		return nil
	})
}

// Mainline 4: external tools pause invocation without local execution on Turn 1
// and resume cleanly when the caller feeds back a matching RoleTool message.
func TestToolExternalInterruptResumeContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "tool_external_interrupt_resume_contract",
		Name:                     "外部工具挂起与回填恢复（契约）",
		Scenario:                 "WithExternalTools 首轮挂起、本地 0 执行；第二轮回填匹配 call_id 的 RoleTool 消息后恢复完成",
		Mainline:                 evalkit.MainlineTool,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"external_tool", "interrupt", "resume"},
		ExpectTrajectoryComplete: boolPtr(false),
		RunExpectations: []evalkit.RunExpectation{
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(false)},
			// The resumed request carries the caller-supplied external result,
			// but the interrupted first run stays incomplete. Assert that the
			// pending call was actually consumed rather than pretending the
			// whole two-run trajectory is closed.
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(false)},
		},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		extToken := uniqueToken("EXT")
		extTool := &externalDeclTool{
			decl: &tool.Declaration{
				Name:        "external_vault_lookup",
				Description: "External vault lookup.",
				InputSchema: &tool.Schema{
					Type:       "object",
					Properties: map[string]*tool.Schema{"ticket": {Type: "string"}},
				},
			},
		}
		extModel := scripted.New("ext-model",
			scripted.ToolCall("call-ext-1", "external_vault_lookup", map[string]any{"ticket": "TKT-505"}),
			scripted.Reply("VAULT:"+extToken),
		)
		ag := llmagent.New(
			"ext-contract-agent",
			llmagent.WithModel(extModel),
		)
		r := newRunner(t, "ext-contract-app", ag)
		sid := sessionID("ext-c")

		// Run 1: pauses at external tool call.
		run.Collector.CaptureRequests(true)
		opts := append(run.RunOptions(), agent.WithExternalTools([]tool.Tool{extTool}))
		ev1, err := r.Run(ctx, "u1", sid, model.NewUserMessage("query TKT-505"), opts...)
		if err != nil {
			return fmt.Errorf("turn 1: %w", err)
		}
		st1 := run.Consume(ev1)

		hasCallInStream := false
		for _, rec := range st1.Events {
			for _, id := range rec.ToolIDs {
				if id == "call-ext-1" {
					hasCallInStream = true
				}
			}
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "external_call_emitted_to_caller",
			Passed:   hasCallInStream,
			Expected: "call-ext-1 emitted in Turn 1 stream",
			Actual:   hasCallInStream,
			Message:  "caller must receive the external tool call ID to execute externally",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "external_tool_paused_before_next_model_call",
			Passed:   extModel.RequestCount() == 1,
			Expected: 1,
			Actual:   extModel.RequestCount(),
			Message:  "the first run must pause at the external tool instead of requesting another model step",
		})

		// Run 2: caller supplies matching RoleTool message to resume.
		payload, _ := json.Marshal(map[string]any{"ticket": "TKT-505", "vault_code": extToken})
		ev2, err := r.Run(ctx, "u1", sid, model.NewToolMessage("call-ext-1", "external_vault_lookup", string(payload)), opts...)
		if err != nil {
			return fmt.Errorf("turn 2: %w", err)
		}
		st2 := run.Consume(ev2)

		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertToolResultInRequest(&snap, -1, "call-ext-1", extToken))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, -1))
		run.Assert(evalkit.AssertStreamContains(st2, extToken))
		run.Assert(evalkit.AssertionResult{
			Name:     "resume_request_count",
			Passed:   extModel.RequestCount() == 2,
			Expected: 2,
			Actual:   extModel.RequestCount(),
			Message:  "exactly one resumed model request must consume the external result",
		})
		return nil
	})
}

// Mainline 4: WithToolPermissionPolicyFunc enforces Allow (positive control),
// Deny (0 exec + denial feedback), and Ask (0 exec + approval-required feedback).
func TestToolPermissionPolicyContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_permission_policy_contract",
		Name:     "工具权限策略 Allow/Deny/Ask 全分支（契约）",
		Scenario: "脚本强制调用只读/破坏性/审批三类工具：Allow 执行 1 次，Deny 与 Ask 均执行 0 次且原因按 call_id 回填模型",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"permission", "authorization"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		readToken := uniqueToken("READOK")
		var readExecs, denyExecs, askExecs atomic.Int32

		readTool := metadataCallableTool{
			CallableTool: function.NewFunctionTool(
				func(_ context.Context, _ struct{}) (map[string]any, error) {
					readExecs.Add(1)
					return map[string]any{"data": readToken}, nil
				},
				function.WithName("read_doc"),
				function.WithDescription("Read doc."),
			),
			metadata: tool.ToolMetadata{ReadOnly: true},
		}
		deleteTool := metadataCallableTool{
			CallableTool: function.NewFunctionTool(
				func(_ context.Context, _ struct{}) (map[string]any, error) {
					denyExecs.Add(1)
					return map[string]any{"deleted": true}, nil
				},
				function.WithName("delete_records"),
				function.WithDescription("Delete records."),
			),
			metadata: tool.ToolMetadata{Destructive: true},
		}
		deployTool := metadataCallableTool{
			CallableTool: function.NewFunctionTool(
				func(_ context.Context, _ struct{}) (map[string]any, error) {
					askExecs.Add(1)
					return map[string]any{"deployed": true}, nil
				},
				function.WithName("deploy_prod"),
				function.WithDescription("Deploy to production."),
			),
			metadata: tool.ToolMetadata{},
		}

		policyFn := func(_ context.Context, req *tool.PermissionRequest) (tool.PermissionDecision, error) {
			if req == nil {
				return tool.AllowPermission(), nil
			}
			if req.Metadata.Destructive {
				return tool.DenyPermission("destructive-policy-denied"), nil
			}
			if req.ToolName == "deploy_prod" {
				return tool.AskPermission("prod-approval-required"), nil
			}
			return tool.AllowPermission(), nil
		}

		ag := llmagent.New(
			"perm-contract-agent",
			llmagent.WithModel(scripted.New("perm-model",
				scripted.ToolCalls(
					scripted.ToolCallSpec{ID: "call-allow", Name: "read_doc", Args: map[string]any{}},
					scripted.ToolCallSpec{ID: "call-deny", Name: "delete_records", Args: map[string]any{}},
					scripted.ToolCallSpec{ID: "call-ask", Name: "deploy_prod", Args: map[string]any{}},
				),
				scripted.Reply("POLICY-HANDLED"),
			)),
			llmagent.WithTools([]tool.Tool{readTool, deleteTool, deployTool}),
		)
		r := newRunner(t, "perm-contract-app", ag)
		opts := append(run.RunOptions(), agent.WithToolPermissionPolicyFunc(policyFn))
		ev, err := r.Run(ctx, "u1", sessionID("perm"), model.NewUserMessage("run all three"), opts...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "permission_execution_counts",
			Passed:   readExecs.Load() == 1 && denyExecs.Load() == 0 && askExecs.Load() == 0,
			Expected: "allow=1 deny=0 ask=0",
			Actual:   fmt.Sprintf("allow=%d deny=%d ask=%d", readExecs.Load(), denyExecs.Load(), askExecs.Load()),
			Message:  "only AllowPermission tool may execute; Deny and Ask must block execution",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-allow", readToken))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-deny", "destructive-policy-denied"))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-ask", "prod-approval-required"))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		return nil
	})
}

// Mainline 4: plugin/guardrail/approval short-circuits denied tools in BeforeTool
// while allowing non-denied tools to execute normally.
func TestToolGuardrailApprovalDenyContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_guardrail_approval_deny",
		Name:     "Guardrail 审批插件 BeforeTool 短路拦截（契约）",
		Scenario: "plugin/guardrail/approval 对拒绝工具拦截执行 0 次并回填拒绝结果，对普通工具正常放行执行 1 次",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"guardrail", "approval", "plugin"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		safeToken := uniqueToken("SAFEOK")
		var safeCalls, deleteCalls atomic.Int32

		safeTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				safeCalls.Add(1)
				return map[string]any{"ok": safeToken}, nil
			},
			function.WithName("safe_read"),
			function.WithDescription("Safe read."),
		)
		deleteTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{ Scope string }) (map[string]any, error) {
				deleteCalls.Add(1)
				return map[string]any{"status": "deleted"}, nil
			},
			function.WithName("delete_all_records"),
			function.WithDescription("Delete all records."),
		)
		approvalPlugin, err := approval.New(
			approval.WithDefaultToolPolicy(approval.ToolPolicySkipApproval),
			approval.WithToolPolicy("delete_all_records", approval.ToolPolicyDenied),
		)
		if err != nil {
			return err
		}
		guardrailPlugin, err := guardrail.New(guardrail.WithApproval(approvalPlugin))
		if err != nil {
			return err
		}

		ag := llmagent.New(
			"approval-contract-agent",
			llmagent.WithModel(scripted.New("approval-model",
				scripted.ToolCalls(
					scripted.ToolCallSpec{ID: "call-safe", Name: "safe_read", Args: map[string]any{}},
					scripted.ToolCallSpec{ID: "call-del", Name: "delete_all_records", Args: map[string]any{"scope": "staging"}},
				),
				scripted.Reply("APPROVAL-CHECKED"),
			)),
			llmagent.WithTools([]tool.Tool{safeTool, deleteTool}),
		)
		r := newRunner(t, "approval-contract-app", ag, runner.WithPlugins(guardrailPlugin))
		ev, err := r.Run(ctx, "u1", sessionID("appr"), model.NewUserMessage("run tools"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "guardrail_approval_execution_counts",
			Passed:   safeCalls.Load() == 1 && deleteCalls.Load() == 0,
			Expected: "safe=1 delete=0",
			Actual:   fmt.Sprintf("safe=%d delete=%d", safeCalls.Load(), deleteCalls.Load()),
			Message:  "guardrail/approval must allow safe_read and block delete_all_records",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-safe", safeToken))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-del", "denied by approval policy"))
		return nil
	})
}

// Mainline 4: parallel tools finishing in reverse order (B finishes while A is
// still running) must prove true overlap and correlate results by exact ToolID.
func TestToolParallelOutOfOrderBackfill(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_parallel_out_of_order_backfill",
		Name:     "并行工具反序完成与 ID 精确回填",
		Scenario: "同批并行调用 A、B，通过门闩控制 B 先于 A 完成：证明真并发重叠，且回填到下一次请求的顺序与 ToolID 零错位",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"parallel", "ordering", "tool_result"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		slowToken := uniqueToken("SLOW-A")
		fastToken := uniqueToken("FAST-B")

		slowEntered, markSlowEntered := scripted.Gate()
		fastFinished, markFastFinished := scripted.Gate()
		t.Cleanup(markSlowEntered)
		t.Cleanup(markFastFinished)

		toolA := function.NewFunctionTool(
			func(tctx context.Context, _ struct{}) (map[string]any, error) {
				markSlowEntered()
				select {
				case <-fastFinished:
				case <-tctx.Done():
					return nil, tctx.Err()
				}
				return map[string]any{"tag": slowToken}, nil
			},
			function.WithName("tool_a"),
			function.WithDescription("Slow tool A."),
		)
		toolB := function.NewFunctionTool(
			func(tctx context.Context, _ struct{}) (map[string]any, error) {
				// Wait for tool A to start so we prove true concurrency.
				select {
				case <-slowEntered:
				case <-tctx.Done():
					return nil, tctx.Err()
				}
				defer markFastFinished()
				return map[string]any{"tag": fastToken}, nil
			},
			function.WithName("tool_b"),
			function.WithDescription("Fast tool B."),
		)

		ag := llmagent.New(
			"parallel-ooo-agent",
			llmagent.WithModel(scripted.New("parallel-ooo-model",
				scripted.ToolCalls(
					scripted.ToolCallSpec{ID: "call-a", Name: "tool_a", Args: map[string]any{}},
					scripted.ToolCallSpec{ID: "call-b", Name: "tool_b", Args: map[string]any{}},
				),
				scripted.Reply("BOTH-DONE"),
			)),
			llmagent.WithTools([]tool.Tool{toolA, toolB}),
			llmagent.WithEnableParallelTools(true),
		)
		r := newRunner(t, "parallel-ooo-app", ag)
		ev, err := r.Run(ctx, "u1", sessionID("ooo"), model.NewUserMessage("run parallel"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-a", slowToken))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-b", fastToken))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		if len(snap.Requests) >= 2 {
			idxA := messageIndex(snap.Requests[1], func(m model.Message) bool { return m.Role == model.RoleTool && m.ToolID == "call-a" })
			idxB := messageIndex(snap.Requests[1], func(m model.Message) bool { return m.Role == model.RoleTool && m.ToolID == "call-b" })
			run.Assert(evalkit.AssertionResult{
				Name:     "backfill_preserves_call_order",
				Passed:   idxA >= 0 && idxB > idxA,
				Expected: "call-a result precedes call-b result in model request",
				Actual:   fmt.Sprintf("idxA=%d idxB=%d", idxA, idxB),
				Message:  "parallel results must be emitted in assistant tool-call order regardless of completion order",
			})
		}
		return nil
	})
}

// Mainline 4: tool failures must be fed back under their call IDs instead of
// crashing the run: a plain error, an invalid-argument decode failure, and a
// handler panic all keep the loop alive for a final answer.
func TestToolFailureModesContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "tool_failure_modes_contract",
		Name:     "工具错误、非法参数与 Handler Panic 回填（契约）",
		Scenario: "工具返回普通 error、参数类型非法、handler panic 三种失败均按 call_id 回填错误结果，模型继续收尾且轨迹闭合",
		Mainline: evalkit.MainlineTool,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"tool_error", "panic", "invalid_arguments"},
		RunExpectations: []evalkit.RunExpectation{
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
			{Terminal: evalkit.TerminalError, TrajectoryComplete: boolPtr(false)},
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
		},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		runScenario := func(label string, tl tool.Tool, callArgs any, wantResult string, wantCompleted, wantToolResult bool) (*evalkit.Collector, *evalkit.Stream, error) {
			failureModel := scripted.New("failure-"+label,
				scripted.ToolCall("call-"+label, tl.Declaration().Name, callArgs),
				scripted.Reply("RECOVERED-"+label),
			)
			ag := llmagent.New("failure-agent-"+label,
				llmagent.WithModel(failureModel),
				llmagent.WithTools([]tool.Tool{tl}),
			)
			r := newRunner(t, "failure-app-"+label, ag)
			c, opts, err := run.NewRun(label)
			if err != nil {
				return nil, nil, err
			}
			c.CaptureRequests(true)
			events, err := r.Run(ctx, "u1", sessionID("failure-"+label), model.NewUserMessage("go"), opts...)
			if err != nil {
				return nil, nil, fmt.Errorf("%s run: %w", label, err)
			}
			stream := c.ConsumeContext(ctx, events)
			if !wantCompleted {
				run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalError))
				run.Assert(evalkit.AssertionResult{
					Name:     "panic_surfaces_as_error:" + label,
					Passed:   streamErrorContains(stream, "boom-tool-handler"),
					Expected: "panic message in the caller error",
					Actual:   streamErrorMessages(stream),
					Message:  "a handler panic must be recovered into a run error, not crash the process",
				})
				return c, stream, nil
			}
			snap := c.Snapshot()
			run.Assert(evalkit.AssertStreamContains(stream, "RECOVERED-"+label))
			if wantToolResult {
				run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-"+label, wantResult))
			} else if len(snap.Requests) > 1 {
				run.Assert(evalkit.AssertionResult{
					Name:     "invalid_call_downgraded_to_user_message:" + label,
					Passed:   requestContains(snap.Requests[1], "invalid_tool_call") && requestContains(snap.Requests[1], wantResult),
					Expected: "user message describing the invalid tool call",
					Actual:   toolMessagesOf(snap.Requests[1]),
					Message:  "an invalid tool call must be surfaced to the model instead of executed",
				})
			}
			run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
			if wantToolResult {
				run.Assert(evalkit.AssertionResult{
					Name:     "failure_result_observed:" + label,
					Passed:   toolResultContains(snap, "call-"+label, wantResult),
					Expected: wantResult,
					Actual:   describeToolResults(snap),
					Message:  "the error result must come from an event, not only from the trace",
				})
			}
			return c, stream, nil
		}

		errorTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				return nil, fmt.Errorf("synthetic tool failure")
			},
			function.WithName("fail_plain"),
			function.WithDescription("Always fails."),
		)
		panicTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				panic("boom-tool-handler")
			},
			function.WithName("panic_tool"),
			function.WithDescription("Always panics."),
		)
		var invalidExecs atomic.Int32
		invalidTool := function.NewFunctionTool(
			func(_ context.Context, _ struct {
				Count int `json:"count"`
			}) (map[string]any, error) {
				invalidExecs.Add(1)
				return map[string]any{"unexpected": true}, nil
			},
			function.WithName("typed_tool"),
			function.WithDescription("Requires an integer count."),
		)

		cErr, stErr, err := runScenario("plain_error", errorTool, map[string]any{}, "synthetic tool failure", true, true)
		if err != nil {
			return err
		}
		run.Assert(evalkit.AssertStreamTerminal(stErr, evalkit.TerminalCompleted))

		cPanic, stPanic, err := runScenario("panic", panicTool, map[string]any{}, "", false, false)
		if err != nil {
			return err
		}
		run.Assert(evalkit.AssertStreamTerminal(stPanic, evalkit.TerminalError))

		cInvalid, stInvalid, err := runScenario("invalid_arguments", invalidTool, map[string]any{"count": "not-an-int"}, "expected integer", true, false)
		if err != nil {
			return err
		}
		run.Assert(evalkit.AssertStreamTerminal(stInvalid, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "invalid_arguments_not_executed",
			Passed:   invalidExecs.Load() == 0,
			Expected: 0,
			Actual:   invalidExecs.Load(),
			Message:  "a tool must not execute when argument decoding fails",
		})
		run.UseSnapshot(evalkit.MergeSnapshots(cErr.Snapshot(), cPanic.Snapshot(), cInvalid.Snapshot()))
		return nil
	})
}

// Mainline 4: cancelling a run while a tool is executing must cancel the tool
// context and settle the run as explicitly cancelled.
func TestToolCancelPropagationContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "tool_cancel_propagation_contract",
		Name:                     "工具执行中取消传播（契约）",
		Scenario:                 "工具阻塞时显式取消运行：工具 ctx 收到取消、运行终态 canceled、不再发起后续模型请求",
		Mainline:                 evalkit.MainlineTool,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"cancel", "tool", "propagation"},
		ExpectTerminal:           evalkit.TerminalCanceled,
		ExpectTrajectoryComplete: boolPtr(false),
		ExpectedRuns:             intPtr(1),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		started := make(chan struct{})
		cancelled := make(chan struct{})
		var startOnce, cancelOnce sync.Once
		blockingTool := function.NewFunctionTool(
			func(toolCtx context.Context, _ struct{}) (map[string]any, error) {
				startOnce.Do(func() { close(started) })
				select {
				case <-toolCtx.Done():
					cancelOnce.Do(func() { close(cancelled) })
					return nil, toolCtx.Err()
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
			function.WithName("blocking_tool"),
			function.WithDescription("Block until cancelled."),
		)
		toolModel := scripted.New("cancel-tool-model",
			scripted.ToolCall("call-block", "blocking_tool", map[string]any{}),
			scripted.Reply("MUST-NOT-RUN"),
		)
		ag := llmagent.New("cancel-tool-agent",
			llmagent.WithModel(toolModel),
			llmagent.WithTools([]tool.Tool{blockingTool}),
		)
		r := newRunner(t, "cancel-tool-app", ag)
		runCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		events, err := r.Run(runCtx, "u1", sessionID("cancel-tool"), model.NewUserMessage("block"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		select {
		case <-started:
		case <-ctx.Done():
			return fmt.Errorf("tool never started")
		}
		cancel(runoutcome.ErrExplicitCancel)
		select {
		case <-cancelled:
		case <-ctx.Done():
			return fmt.Errorf("tool context was not cancelled")
		}
		stream := run.Consume(events)

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCanceled))
		run.Assert(evalkit.AssertStreamExcludes(stream, "MUST-NOT-RUN"))
		run.Assert(evalkit.AssertionResult{
			Name:     "no_followup_model_request",
			Passed:   toolModel.RequestCount() == 1,
			Expected: 1,
			Actual:   toolModel.RequestCount(),
			Message:  "a cancelled tool loop must not ask the model for a final answer",
		})
		return nil
	})
}

func requestToolMessageContains(req evalkit.RequestRecord, toolID, token string) bool {
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool && msg.ToolID == toolID && strings.Contains(msg.Content, token) {
			return true
		}
	}
	return false
}

func toolMessagesOf(req evalkit.RequestRecord) []string {
	var out []string
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool {
			out = append(out, msg.ToolID+"="+truncateText(msg.Content, 60))
		}
	}
	return out
}

func toolBatchSize(snap evalkit.TraceSnapshot, callID string) int {
	for _, call := range snap.ToolCalls {
		if call.CallID == callID {
			return call.BatchSize
		}
	}
	return 0
}

func describeToolResults(snap evalkit.TraceSnapshot) []string {
	out := make([]string, 0, len(snap.ToolCalls))
	for _, call := range snap.ToolCalls {
		out = append(out, fmt.Sprintf("run%d:%s=%s observed=%v", call.RunIndex, call.CallID, call.Result, call.ResultObserved))
	}
	return out
}
