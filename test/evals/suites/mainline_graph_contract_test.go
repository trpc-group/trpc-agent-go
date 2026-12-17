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
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/graphagent"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	checkpointinmemory "trpc.group/trpc-go/trpc-agent-go/graph/checkpoint/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// Mainline 6/8: a normal Graph run must satisfy the same delivery and
// persistence assertions as a plain LLM agent in both streaming and
// non-streaming modes.
func TestGraphNormalRunPersistence(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "graph_normal_run_persistence",
		Name:     "Graph 正常运行的交付与持久化（流式/非流式）",
		Scenario: "单节点 GraphAgent 在 Stream=true 与 Stream=false 下均交付答案且会话历史仅保留一份，partial 不落盘",
		Mainline: evalkit.MainlineGraph,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"graph", "delivery", "persistence", "streaming"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		runMode := func(label string, streamMode bool, step scripted.Step) (*evalkit.Collector, error) {
			stateGraph := graph.NewStateGraph(graph.MessagesStateSchema())
			stateGraph.AddLLMNode("answer",
				scripted.New("graph-model-"+label, step),
				"answer the question", nil,
				graph.WithGenerationConfig(model.GenerationConfig{Stream: streamMode}),
			)
			stateGraph.SetEntryPoint("answer")
			stateGraph.SetFinishPoint("answer")
			compiled, err := stateGraph.Compile()
			if err != nil {
				return nil, fmt.Errorf("compile graph: %w", err)
			}
			graphAgent, err := graphagent.New("graph-agent-"+label, compiled)
			if err != nil {
				return nil, fmt.Errorf("create graph agent: %w", err)
			}
			sessions := sessioninmemory.NewSessionService()
			t.Cleanup(func() { _ = sessions.Close() })
			appName := "graph-app-" + label
			r := runner.NewRunner(appName, graphAgent, runner.WithSessionService(sessions))
			t.Cleanup(func() { _ = r.Close() })

			c, opts, err := run.NewRun(label)
			if err != nil {
				return nil, err
			}
			sid := "graph-normal-" + label
			events, err := r.Run(ctx, "u1", sid, model.NewUserMessage("hi"), opts...)
			if err != nil {
				return nil, fmt.Errorf("run %s: %w", label, err)
			}
			stream := c.ConsumeContext(ctx, events)
			sess, err := sessions.GetSession(ctx, session.Key{
				AppName: appName, UserID: "u1", SessionID: sid,
			})
			if err != nil {
				return nil, fmt.Errorf("get session %s: %w", label, err)
			}
			run.Assert(evalkit.AssertStreamCompletions(stream, 1))
			run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
			run.Assert(evalkit.AssertStreamContains(stream, "GRAPH-ANSWER"))
			run.Assert(evalkit.AssertionResult{
				Name:     "graph_answer_persisted_once:" + label,
				Passed:   countSessionAnswers(sess, "GRAPH-ANSWER") == 1,
				Expected: 1,
				Actual:   countSessionAnswers(sess, "GRAPH-ANSWER"),
				Message:  "the caller answer must be retained exactly once in history",
			})
			for _, result := range evalkit.AssertSessionMatchesStream(stream, sess) {
				result.Name += ":" + label
				run.Assert(result)
			}
			return c, nil
		}

		cStream, err := runMode("stream", true, scripted.Text("GRAPH-", "ANSWER"))
		if err != nil {
			return err
		}
		cNonStream, err := runMode("non_stream", false, scripted.Reply("GRAPH-ANSWER"))
		if err != nil {
			return err
		}
		run.UseSnapshot(evalkit.MergeSnapshots(cStream.Snapshot(), cNonStream.Snapshot()))
		return nil
	})
}

// Mainline 6: deterministic conditional routing selects the exact matching
// branch (tech, sales, or fallback invalid_route) with zero sibling execution.
func TestGraphConditionalRoutingContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "graph_conditional_routing_contract",
		Name:     "Graph 条件边路由与兜底分支（契约）",
		Scenario: "确定性条件函数依次验证 tech、sales 与非法兜底分支路由，精确校验节点集合与未执行分支",
		Mainline: evalkit.MainlineGraph,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"graph", "routing", "conditional"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		techToken := uniqueToken("TECH")
		salesToken := uniqueToken("SALES")
		invalidToken := uniqueToken("INVALID")

		schema := graph.NewStateSchema()
		schema.AddField("route", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField("branch_output", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField(graph.StateKeyLastResponse, graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})

		sg := graph.NewStateGraph(schema)
		sg.AddNode("classify", func(_ context.Context, state graph.State) (any, error) {
			input, _ := state[graph.StateKeyUserInput].(string)
			switch strings.TrimSpace(strings.ToUpper(input)) {
			case "TECH":
				return graph.State{"route": "tech"}, nil
			case "SALES":
				return graph.State{"route": "sales"}, nil
			default:
				return graph.State{"route": "invalid"}, nil
			}
		})
		sg.AddNode("tech_branch", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"branch_output": techToken}, nil
		})
		sg.AddNode("sales_branch", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"branch_output": salesToken}, nil
		})
		sg.AddNode("invalid_route", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"branch_output": invalidToken}, nil
		})
		sg.AddNode("finish", func(_ context.Context, state graph.State) (any, error) {
			return graph.State{graph.StateKeyLastResponse: state["branch_output"]}, nil
		})
		sg.SetEntryPoint("classify")
		sg.AddConditionalEdges("classify", func(_ context.Context, state graph.State) (string, error) {
			switch state["route"] {
			case "tech":
				return "tech_branch", nil
			case "sales":
				return "sales_branch", nil
			default:
				return "invalid_route", nil
			}
		}, map[string]string{
			"tech_branch":   "tech_branch",
			"sales_branch":  "sales_branch",
			"invalid_route": "invalid_route",
		})
		sg.AddEdge("tech_branch", "finish")
		sg.AddEdge("sales_branch", "finish")
		sg.AddEdge("invalid_route", "finish")
		sg.SetFinishPoint("finish")

		compiled, err := sg.Compile()
		if err != nil {
			return fmt.Errorf("compile: %w", err)
		}
		ga, err := graphagent.New("cond-contract-graph", compiled)
		if err != nil {
			return fmt.Errorf("graphagent: %w", err)
		}
		r := newRunner(t, "cond-contract-app", ga)

		cases := []struct {
			label   string
			input   string
			want    string
			absent  []string
			wantTok string
		}{
			{"tech", "TECH", "tech_branch", []string{"sales_branch", "invalid_route"}, techToken},
			{"sales", "SALES", "sales_branch", []string{"tech_branch", "invalid_route"}, salesToken},
			{"fallback", "UNKNOWN", "invalid_route", []string{"tech_branch", "sales_branch"}, invalidToken},
		}
		var snaps []evalkit.TraceSnapshot
		for _, tc := range cases {
			c, opts, err := run.NewRun(tc.label)
			if err != nil {
				return err
			}
			ev, err := r.Run(ctx, "u1", sessionID("cond-"+tc.label), model.NewUserMessage(tc.input), opts...)
			if err != nil {
				return fmt.Errorf("run %s: %w", tc.label, err)
			}
			st := c.ConsumeContext(ctx, ev)
			snap := c.Snapshot()
			snaps = append(snaps, snap)
			run.Assert(evalkit.AssertGraphNodesExact(&snap, graphNodeID("cond-contract-graph", "classify"), graphNodeID("cond-contract-graph", tc.want), graphNodeID("cond-contract-graph", "finish")))
			run.Assert(evalkit.AssertGraphNodesAbsent(&snap, tc.absent...))
			run.Assert(evalkit.AssertStreamContains(st, tc.wantTok))
		}
		run.UseSnapshot(evalkit.MergeSnapshots(snaps...))
		return nil
	})
}

// Mainline 6: diamond fan-out/fan-in must truly overlap branch_a and branch_b
// (proven via cross-waiting gates), execute join strictly once, and merge both
// branch values into the final response.
func TestGraphDiamondTrueParallelJoinOnce(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "graph_diamond_true_parallel_join_once",
		Name:     "Graph 菱形真并发扇出与单次汇合（契约）",
		Scenario: "branch_a 与 branch_b 通过双向门闩互等证明真并发重叠；AddJoinEdge 汇合节点严格执行 1 次并合并双边状态",
		Mainline: evalkit.MainlineGraph,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"graph", "parallel", "join"},
		Timeout:  "15s",
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		alphaToken := uniqueToken("ALPHA-BR")
		betaToken := uniqueToken("BETA-BR")
		var joinCount atomic.Int32
		var joinedText atomic.Value

		aEntered, markAEntered := scripted.Gate()
		bEntered, markBEntered := scripted.Gate()
		t.Cleanup(markAEntered)
		t.Cleanup(markBEntered)

		schema := graph.NewStateSchema()
		schema.AddField("part_a", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField("part_b", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField(graph.StateKeyLastResponse, graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})

		sg := graph.NewStateGraph(schema)
		sg.AddNode("intake", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{}, nil
		})
		sg.AddNode("branch_a", func(nCtx context.Context, _ graph.State) (any, error) {
			markAEntered()
			select {
			case <-bEntered:
			case <-nCtx.Done():
				return nil, fmt.Errorf("branch_b did not overlap with branch_a: %w", nCtx.Err())
			}
			return graph.State{"part_a": alphaToken}, nil
		})
		sg.AddNode("branch_b", func(nCtx context.Context, _ graph.State) (any, error) {
			markBEntered()
			select {
			case <-aEntered:
			case <-nCtx.Done():
				return nil, fmt.Errorf("branch_a did not overlap with branch_b: %w", nCtx.Err())
			}
			return graph.State{"part_b": betaToken}, nil
		})
		sg.AddNode("join", func(_ context.Context, state graph.State) (any, error) {
			joinCount.Add(1)
			a, _ := state["part_a"].(string)
			b, _ := state["part_b"].(string)
			combined := fmt.Sprintf("JOINED(%s+%s)", a, b)
			joinedText.Store(combined)
			return graph.State{graph.StateKeyLastResponse: combined}, nil
		})
		sg.SetEntryPoint("intake")
		sg.AddEdge("intake", "branch_a")
		sg.AddEdge("intake", "branch_b")
		sg.AddJoinEdge([]string{"branch_a", "branch_b"}, "join")
		sg.SetFinishPoint("join")

		compiled, err := sg.Compile()
		if err != nil {
			return fmt.Errorf("compile: %w", err)
		}
		ga, err := graphagent.New("diamond-contract-graph", compiled)
		if err != nil {
			return fmt.Errorf("graphagent: %w", err)
		}
		r := newRunner(t, "diamond-contract-app", ga)
		ev, err := r.Run(ctx, "u1", sessionID("diamond"), model.NewUserMessage("go"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		joined, _ := joinedText.Load().(string)
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertGraphNodesExact(&snap,
			graphNodeID("diamond-contract-graph", "intake"),
			graphNodeID("diamond-contract-graph", "branch_a"),
			graphNodeID("diamond-contract-graph", "branch_b"),
			graphNodeID("diamond-contract-graph", "join")))
		run.Assert(evalkit.AssertionResult{
			Name:     "join_executed_strictly_once",
			Passed:   joinCount.Load() == 1,
			Expected: 1,
			Actual:   joinCount.Load(),
			Message:  "diamond fan-in join node must execute exactly once",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "join_merged_both_branches",
			Passed:   strings.Contains(joined, alphaToken) && strings.Contains(joined, betaToken),
			Expected: alphaToken + " and " + betaToken,
			Actual:   joined,
			Message:  "join must receive both parallel branch outputs",
		})
		run.Assert(evalkit.AssertStreamContains(stream, alphaToken))
		run.Assert(evalkit.AssertStreamContains(stream, betaToken))
		return nil
	})
}

// Mainline 6: multi-interrupt checkpoint resume must never replay pre-interrupt
// nodes, AND explicitly resuming from an earlier checkpoint ID must restore the
// state from that earlier checkpoint.
func TestGraphInterruptResumeAndCheckpointContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "graph_interrupt_resume_and_checkpoint",
		Name:         "Graph 多级中断、不重放与早期 Checkpoint 回溯（契约）",
		Scenario:     "两级 Interrupt 恢复时前置节点不重放、副作用严格 1 次；指定较早 Checkpoint ID 恢复时状态与早期断点一致",
		Mainline:     evalkit.MainlineGraph,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"graph", "interrupt", "checkpoint", "time_travel"},
		ExpectedRuns: intPtr(4),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		confirmToken := uniqueToken("APPROVED")
		var incrementCount, step2Count, effectCount atomic.Int32
		var lastStage1Choice atomic.Value

		schema := graph.NewStateSchema()
		schema.AddField("counter", graph.StateField{Type: reflect.TypeOf(0), Reducer: graph.DefaultReducer})
		schema.AddField("choice1", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField("choice2", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField(graph.StateKeyLastResponse, graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})

		sg := graph.NewStateGraph(schema)
		sg.AddNode("increment", func(_ context.Context, state graph.State) (any, error) {
			incrementCount.Add(1)
			counter, _ := state["counter"].(int)
			return graph.State{"counter": counter + 1}, nil
		})
		sg.AddNode("gate1", func(nCtx context.Context, state graph.State) (any, error) {
			v, err := graph.Interrupt(nCtx, state, "gate1", map[string]any{"stage": 1})
			if err != nil {
				return nil, err
			}
			return graph.State{"choice1": fmt.Sprint(v)}, nil
		})
		sg.AddNode("step2", func(_ context.Context, state graph.State) (any, error) {
			step2Count.Add(1)
			lastStage1Choice.Store(fmt.Sprint(state["choice1"]))
			return graph.State{}, nil
		})
		sg.AddNode("gate2", func(nCtx context.Context, state graph.State) (any, error) {
			v, err := graph.Interrupt(nCtx, state, "gate2", map[string]any{"stage": 2})
			if err != nil {
				return nil, err
			}
			return graph.State{"choice2": fmt.Sprint(v)}, nil
		})
		sg.AddNode("effect", func(_ context.Context, state graph.State) (any, error) {
			if fmt.Sprint(state["choice2"]) == "approve" {
				effectCount.Add(1)
			}
			return graph.State{}, nil
		})
		sg.AddLLMNode("confirm",
			scripted.New("confirm-model", scripted.Reply("DONE:"+confirmToken)),
			"confirm completion", nil,
		)
		sg.SetEntryPoint("increment")
		sg.AddEdge("increment", "gate1")
		sg.AddEdge("gate1", "step2")
		sg.AddEdge("step2", "gate2")
		sg.AddEdge("gate2", "effect")
		sg.AddEdge("effect", "confirm")
		sg.SetFinishPoint("confirm")

		compiled, err := sg.Compile()
		if err != nil {
			return fmt.Errorf("compile: %w", err)
		}
		saver := checkpointinmemory.NewSaver()
		ga, err := graphagent.New("interrupt-contract-graph", compiled, graphagent.WithCheckpointSaver(saver))
		if err != nil {
			return fmt.Errorf("graphagent: %w", err)
		}
		manager := ga.Executor().CheckpointManager()
		if manager == nil {
			return evalkit.Failf("checkpoint_manager", "checkpoint manager is nil")
		}
		r := newRunner(t, "interrupt-contract-app", ga)
		lineage := fmt.Sprintf("lineage-contract-%d", time.Now().UnixNano())
		const namespace = "default"
		sid := sessionID("gint")

		// Run 1: interrupts at gate1.
		c1, opts1, err := run.NewRun("interrupt_gate1")
		if err != nil {
			return err
		}
		ev1, err := r.Run(ctx, "u1", sid, model.NewUserMessage("start"),
			append(opts1, agent.WithRuntimeState(graph.State{
				graph.CfgKeyLineageID:    lineage,
				graph.CfgKeyCheckpointNS: namespace,
			}))...)
		if err != nil {
			return fmt.Errorf("run 1: %w", err)
		}
		st1 := c1.ConsumeContext(ctx, ev1)

		cp1Tuple, err := manager.Latest(ctx, lineage, namespace)
		if err != nil || cp1Tuple == nil || !cp1Tuple.Checkpoint.IsInterrupted() {
			return evalkit.Failf("gate1_checkpoint", "expected interrupted checkpoint at gate1: err=%v", err)
		}
		cp1ID := cp1Tuple.Checkpoint.ID
		gate1TaskID := cp1Tuple.Checkpoint.InterruptState.TaskID
		run.Assert(evalkit.AssertionResult{
			Name:     "caller_received_gate1_interrupt",
			Passed:   streamHasInterrupt(st1, "gate1", cp1ID),
			Expected: "caller stream carries gate1 interrupt metadata for checkpoint " + cp1ID,
			Actual:   streamInterruptSummary(st1),
			Message:  "an interrupt must be visible to the caller, not only in the checkpoint manager",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "counts_at_gate1",
			Passed:   incrementCount.Load() == 1 && step2Count.Load() == 0 && effectCount.Load() == 0,
			Expected: "increment=1 step2=0 effect=0",
			Actual:   fmt.Sprintf("increment=%d step2=%d effect=%d", incrementCount.Load(), step2Count.Load(), effectCount.Load()),
			Message:  "before gate1 resume, downstream nodes must not run",
		})

		// Run 2: resume gate1 with "primary-choice" -> interrupts at gate2.
		c2, opts2, err := run.NewRun("resume_to_gate2")
		if err != nil {
			return err
		}
		ev2, err := r.Run(ctx, "u1", sid, model.NewUserMessage("resume1"),
			append(opts2, agent.WithRuntimeState(graph.State{
				graph.StateKeyCommand:    &graph.Command{ResumeMap: map[string]any{gate1TaskID: "primary-choice"}},
				graph.CfgKeyLineageID:    lineage,
				graph.CfgKeyCheckpointNS: namespace,
			}))...)
		if err != nil {
			return fmt.Errorf("run 2: %w", err)
		}
		st2 := c2.ConsumeContext(ctx, ev2)

		cp2Tuple, err := manager.Latest(ctx, lineage, namespace)
		if err != nil || cp2Tuple == nil || !cp2Tuple.Checkpoint.IsInterrupted() {
			return evalkit.Failf("gate2_checkpoint", "expected interrupted checkpoint at gate2: err=%v", err)
		}
		gate2TaskID := cp2Tuple.Checkpoint.InterruptState.TaskID
		run.Assert(evalkit.AssertionResult{
			Name:     "caller_received_gate2_interrupt",
			Passed:   streamHasInterrupt(st2, "gate2", cp2Tuple.Checkpoint.ID),
			Expected: "caller stream carries gate2 interrupt metadata",
			Actual:   streamInterruptSummary(st2),
			Message:  "the second interrupt must also reach the caller",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "pre_interrupt_increment_not_replayed",
			Passed:   incrementCount.Load() == 1 && step2Count.Load() == 1 && effectCount.Load() == 0,
			Expected: "increment=1 step2=1 effect=0",
			Actual:   fmt.Sprintf("increment=%d step2=%d effect=%d", incrementCount.Load(), step2Count.Load(), effectCount.Load()),
			Message:  "resuming gate1 must not replay increment",
		})

		// Run 3: resume gate2 with "approve" -> completes effect + confirm.
		c3, opts3, err := run.NewRun("resume_finish")
		if err != nil {
			return err
		}
		ev3, err := r.Run(ctx, "u1", sid, model.NewUserMessage("resume2"),
			append(opts3, agent.WithRuntimeState(graph.State{
				graph.StateKeyCommand:    &graph.Command{ResumeMap: map[string]any{gate2TaskID: "approve"}},
				graph.CfgKeyLineageID:    lineage,
				graph.CfgKeyCheckpointNS: namespace,
			}))...)
		if err != nil {
			return fmt.Errorf("run 3: %w", err)
		}
		st3 := c3.ConsumeContext(ctx, ev3)
		run.Assert(evalkit.AssertionResult{
			Name:     "completed_once_without_replay",
			Passed:   incrementCount.Load() == 1 && step2Count.Load() == 1 && effectCount.Load() == 1,
			Expected: "increment=1 step2=1 effect=1",
			Actual:   fmt.Sprintf("increment=%d step2=%d effect=%d", incrementCount.Load(), step2Count.Load(), effectCount.Load()),
			Message:  "completing from gate2 must run effect once without replaying increment or step2",
		})
		run.Assert(evalkit.AssertStreamContains(st3, confirmToken))

		// Run 4: resume explicitly from earlier checkpoint cp1 with alternate choice.
		c4, opts4, err := run.NewRun("time_travel_cp1")
		if err != nil {
			return err
		}
		ev4, err := r.Run(ctx, "u1", sid, model.NewUserMessage("rewind"),
			append(opts4, agent.WithRuntimeState(graph.State{
				graph.StateKeyCommand:    &graph.Command{ResumeMap: map[string]any{gate1TaskID: "alt-choice"}},
				graph.CfgKeyLineageID:    lineage,
				graph.CfgKeyCheckpointNS: namespace,
				graph.CfgKeyCheckpointID: cp1ID,
			}))...)
		if err != nil {
			return fmt.Errorf("run 4 (cp1 rewind): %w", err)
		}
		st4 := c4.ConsumeContext(ctx, ev4)
		cp4Tuple, cp4Err := manager.Latest(ctx, lineage, namespace)
		gotChoice, _ := lastStage1Choice.Load().(string)
		run.Assert(evalkit.AssertionResult{
			Name:     "earlier_checkpoint_restored_state",
			Passed:   gotChoice == "alt-choice" && incrementCount.Load() == 1 && effectCount.Load() == 1,
			Expected: "choice1=alt-choice increment=1 effect=1",
			Actual:   fmt.Sprintf("choice1=%q increment=%d effect=%d", gotChoice, incrementCount.Load(), effectCount.Load()),
			Message:  "resuming from cp1 must restore gate1 state without replaying increment or running effect",
		})
		run.Assert(evalkit.AssertionResult{
			Name: "earlier_checkpoint_dropped_later_state",
			Passed: cp4Err == nil && cp4Tuple != nil && cp4Tuple.Checkpoint.IsInterrupted() &&
				fmt.Sprint(cp4Tuple.Checkpoint.ChannelValues["choice2"]) != "approve",
			Expected: "cp1 rewind interrupts at gate2 with no choice2=approve state",
			Actual:   checkpointStateSummary(cp4Tuple),
			Message:  "time travel must not merge state written after the restored checkpoint",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "caller_received_rewind_interrupt",
			Passed:   streamHasInterrupt(st4, "gate2", ""),
			Expected: "caller stream carries the gate2 interrupt after rewinding to cp1",
			Actual:   streamInterruptSummary(st4),
			Message:  "the rewound execution must report its new interrupt to the caller",
		})

		run.UseSnapshot(evalkit.MergeSnapshots(c1.Snapshot(), c2.Snapshot(), c3.Snapshot(), c4.Snapshot()))
		return nil
	})
}

// Mainline 6: the core Graph ReAct loop must execute an LLM node, route tool
// calls through AddToolsNode, feed the result back, and finish on the next
// tool-free LLM response.
func TestGraphReActToolLoopContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "graph_react_tool_loop_contract",
		Name:     "Graph ReAct 工具闭环（契约）",
		Scenario: "AddLLMNode + AddToolsNode + AddToolsConditionalEdges：工具执行一次、结果按 call_id 回填、第二轮无工具请求产出最终答案",
		Mainline: evalkit.MainlineGraph,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"graph", "react", "tool_loop"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		factToken := uniqueToken("GRAPH-FACT")
		var toolCalls atomic.Int32
		lookupTool := function.NewFunctionTool(
			func(_ context.Context, args struct {
				Key string `json:"key"`
			}) (map[string]any, error) {
				toolCalls.Add(1)
				return map[string]any{"key": args.Key, "fact": factToken}, nil
			},
			function.WithName("graph_lookup"),
			function.WithDescription("Look up a fact."),
		)
		tools := map[string]tool.Tool{"graph_lookup": lookupTool}
		reactModel := scripted.New("graph-react-model",
			scripted.ToolCall("call-graph", "graph_lookup", map[string]any{"key": "cluster"}),
			scripted.Reply("FINAL:"+factToken),
		)
		sg := graph.NewStateGraph(graph.MessagesStateSchema())
		sg.AddLLMNode("agent", reactModel, "use tools when needed", tools)
		sg.AddToolsNode("tools", tools)
		sg.AddNode("finish", func(_ context.Context, state graph.State) (any, error) {
			msgs, _ := state[graph.StateKeyMessages].([]model.Message)
			for i := len(msgs) - 1; i >= 0; i-- {
				if msgs[i].Role == model.RoleAssistant && msgs[i].Content != "" {
					return graph.State{graph.StateKeyLastResponse: msgs[i].Content}, nil
				}
			}
			return graph.State{graph.StateKeyLastResponse: ""}, nil
		})
		sg.SetEntryPoint("agent")
		sg.AddToolsConditionalEdges("agent", "tools", "finish")
		sg.AddEdge("tools", "agent")
		sg.SetFinishPoint("finish")
		compiled, err := sg.Compile()
		if err != nil {
			return fmt.Errorf("compile: %w", err)
		}
		ga, err := graphagent.New("react-contract-graph", compiled)
		if err != nil {
			return fmt.Errorf("graphagent: %w", err)
		}
		r := newRunner(t, "react-contract-app", ga)
		ev, err := r.Run(ctx, "u1", sessionID("react"), model.NewUserMessage("look up cluster"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, factToken))
		run.Assert(evalkit.AssertGraphNodesExact(&snap,
			graphNodeID("react-contract-graph", "agent"),
			graphNodeID("react-contract-graph", "tools"),
			graphNodeID("react-contract-graph", "finish")))
		run.Assert(evalkit.AssertionResult{
			Name:     "graph_tool_executed_once",
			Passed:   toolCalls.Load() == 1,
			Expected: 1,
			Actual:   toolCalls.Load(),
			Message:  "the tools node must execute each model tool call exactly once",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-graph", factToken))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		run.Assert(evalkit.AssertionResult{
			Name:     "second_llm_request_has_no_tools_after_answer",
			Passed:   len(snap.Requests) >= 2 && len(snap.RequestTools) >= 2 && len(snap.RequestTools[1]) > 0,
			Expected: "tool definitions remain available for the ReAct loop",
			Actual:   snap.RequestTools,
			Message:  "the graph LLM node must keep tools visible until the model answers without a call",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "graph_trajectory_complete",
			Passed:   snap.TrajectoryComplete,
			Expected: true,
			Actual:   snap.TrajectoryComplete,
			Message:  "the tool result event must close the graph tool call",
		})
		return nil
	})
}

// Mainline 6: two parallel branches writing the same state key must be merged
// by the custom reducer instead of silently overwriting one write.
func TestGraphSameKeyReducerContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "graph_same_key_reducer_contract",
		Name:     "并行分支同 Key Reducer 合并（契约）",
		Scenario: "branch_a 与 branch_b 同时写 merged key，自定义 reducer 必须收到两次更新并合并为包含双分支标记的值",
		Mainline: evalkit.MainlineGraph,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"graph", "parallel", "reducer"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		alpha := uniqueToken("RED-A")
		beta := uniqueToken("RED-B")
		var mergeCalls atomic.Int32
		schema := graph.NewStateSchema()
		schema.AddField("merged", graph.StateField{
			Type: reflect.TypeOf(""),
			Reducer: func(oldValue, newValue any) any {
				mergeCalls.Add(1)
				return fmt.Sprint(oldValue) + "|" + fmt.Sprint(newValue)
			},
		})
		schema.AddField(graph.StateKeyLastResponse, graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		sg := graph.NewStateGraph(schema)
		sg.AddNode("intake", func(_ context.Context, _ graph.State) (any, error) { return graph.State{}, nil })
		sg.AddNode("branch_a", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"merged": "A:" + alpha}, nil
		})
		sg.AddNode("branch_b", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"merged": "B:" + beta}, nil
		})
		sg.AddNode("finish", func(_ context.Context, state graph.State) (any, error) {
			merged, _ := state["merged"].(string)
			return graph.State{graph.StateKeyLastResponse: merged}, nil
		})
		sg.SetEntryPoint("intake")
		sg.AddEdge("intake", "branch_a")
		sg.AddEdge("intake", "branch_b")
		sg.AddJoinEdge([]string{"branch_a", "branch_b"}, "finish")
		sg.SetFinishPoint("finish")
		compiled, err := sg.Compile()
		if err != nil {
			return fmt.Errorf("compile: %w", err)
		}
		ga, err := graphagent.New("reducer-contract-graph", compiled)
		if err != nil {
			return fmt.Errorf("graphagent: %w", err)
		}
		r := newRunner(t, "reducer-contract-app", ga)
		ev, err := r.Run(ctx, "u1", sessionID("reducer"), model.NewUserMessage("go"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, alpha))
		run.Assert(evalkit.AssertStreamContains(stream, beta))
		run.Assert(evalkit.AssertionResult{
			Name:     "same_key_updates_merged",
			Passed:   mergeCalls.Load() >= 1,
			Expected: "at least one reducer merge for the second branch write",
			Actual:   mergeCalls.Load(),
			Message:  "parallel writes to one key must go through the reducer",
		})
		return nil
	})
}

func countSessionAnswers(sess *session.Session, answer string) int {
	if sess == nil {
		return 0
	}
	count := 0
	for _, evt := range sess.GetEvents() {
		for _, choice := range evt.Choices {
			if choice.Message.Content == answer || choice.Delta.Content == answer {
				count++
				break
			}
		}
	}
	return count
}

// Mainline 6: a parent graph must delegate to a compiled child GraphAgent
// through AddSubgraphNode and project the child's last response back to the
// parent result.
func TestGraphSubgraphDelegationContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "graph_subgraph_delegation_contract",
		Name:     "子图委派与输出映射（契约）",
		Scenario: "父图 AddSubgraphNode 调用子 GraphAgent，OutputMapper 把子图最后回答映射回父图，调用方收到子图答案",
		Mainline: evalkit.MainlineGraph,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Scope:    "tree",
		Tags:     []string{"graph", "subgraph", "output_mapper"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		childToken := uniqueToken("CHILD-GRAPH")
		childGraph := graph.NewStateGraph(graph.MessagesStateSchema())
		childGraph.AddLLMNode("child_answer",
			scripted.New("child-graph-model", scripted.Reply("CHILD:"+childToken)),
			"answer the child request", nil,
		)
		childGraph.SetEntryPoint("child_answer")
		childGraph.SetFinishPoint("child_answer")
		compiledChild, err := childGraph.Compile()
		if err != nil {
			return fmt.Errorf("compile child: %w", err)
		}
		childAgent, err := graphagent.New("child-graph-agent", compiledChild)
		if err != nil {
			return fmt.Errorf("child graphagent: %w", err)
		}
		parentGraph := graph.NewStateGraph(graph.MessagesStateSchema())
		parentGraph.AddSubgraphNode("child-graph-agent",
			graph.WithSubgraphOutputMapper(func(_ graph.State, result graph.SubgraphResult) graph.State {
				return graph.State{graph.StateKeyLastResponse: result.LastResponse}
			}),
		)
		parentGraph.SetEntryPoint("child-graph-agent")
		parentGraph.SetFinishPoint("child-graph-agent")
		compiledParent, err := parentGraph.Compile()
		if err != nil {
			return fmt.Errorf("compile parent: %w", err)
		}
		parentAgent, err := graphagent.New("parent-graph-agent", compiledParent,
			graphagent.WithSubAgents([]agent.Agent{childAgent}),
		)
		if err != nil {
			return fmt.Errorf("parent graphagent: %w", err)
		}
		r := newRunner(t, "subgraph-contract-app", parentAgent)
		ev, err := r.Run(ctx, "u1", sessionID("subgraph"), model.NewUserMessage("delegate"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, childToken))
		run.Assert(evalkit.AssertionResult{
			Name:     "subgraph_answer_projected",
			Passed:   strings.Contains(snap.FinalAnswer, childToken),
			Expected: "child answer mapped into the parent final response",
			Actual:   snap.FinalAnswer,
			Message:  "the parent must expose the child subgraph answer",
		})
		return nil
	})
}

func graphNodeID(graphName, node string) string {
	return graphName + "/" + node
}

func streamInterruptEvents(stream *evalkit.Stream) []graph.PregelStepMetadata {
	if stream == nil {
		return nil
	}
	var out []graph.PregelStepMetadata
	for _, rec := range stream.Events {
		raw, ok := rec.StateDelta[graph.MetadataKeyPregel]
		if !ok || raw == "" {
			continue
		}
		var metadata graph.PregelStepMetadata
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
			continue
		}
		if metadata.InterruptKey != "" {
			out = append(out, metadata)
		}
	}
	return out
}

func streamHasInterrupt(stream *evalkit.Stream, key, checkpointID string) bool {
	for _, metadata := range streamInterruptEvents(stream) {
		if metadata.InterruptKey != key {
			continue
		}
		if checkpointID == "" || metadata.CheckpointID == checkpointID {
			return true
		}
	}
	return false
}

func streamInterruptSummary(stream *evalkit.Stream) []string {
	var out []string
	for _, metadata := range streamInterruptEvents(stream) {
		out = append(out, fmt.Sprintf("key=%s node=%s checkpoint=%s", metadata.InterruptKey, metadata.NodeID, metadata.CheckpointID))
	}
	return out
}

func checkpointStateSummary(tuple *graph.CheckpointTuple) any {
	if tuple == nil || tuple.Checkpoint == nil {
		return nil
	}
	return map[string]any{
		"id":          tuple.Checkpoint.ID,
		"interrupted": tuple.Checkpoint.IsInterrupted(),
		"choice1":     tuple.Checkpoint.ChannelValues["choice1"],
		"choice2":     tuple.Checkpoint.ChannelValues["choice2"],
	}
}
