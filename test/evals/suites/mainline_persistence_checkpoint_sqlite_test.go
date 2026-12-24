//go:build cgo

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
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/graphagent"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	checkpointsqlite "trpc.group/trpc-go/trpc-agent-go/graph/checkpoint/sqlite"
	"trpc.group/trpc-go/trpc-agent-go/model"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

// Mainline 6/7: a SQLite checkpoint must survive a process-style restart and
// still resume the interrupted graph exactly once.
func TestGraphCheckpointSQLiteResumeContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "graph_checkpoint_sqlite_resume",
		Name:                     "SQLite Checkpoint 重启续跑（契约）",
		Scenario:                 "中断检查点写入本地 SQLite，关闭并重开 Saver 后仍能读回同一 checkpoint 并恢复完成，前置节点不重放",
		Mainline:                 evalkit.MainlineGraph,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"graph", "checkpoint", "sqlite", "resume"},
		ExpectedRuns:             intPtr(2),
		ExpectTrajectoryComplete: boolPtr(false),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		lineage := uniqueToken("sqlite-lineage")
		const namespace = "default"
		sid := sessionID("checkpoint-sqlite")
		dbPath := filepath.Join(t.TempDir(), "checkpoints.db")

		schema := graph.NewStateSchema()
		schema.AddField("choice", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		sg := graph.NewStateGraph(schema)
		sg.AddNode("gate", func(nCtx context.Context, state graph.State) (any, error) {
			value, err := graph.Interrupt(nCtx, state, "sqlite-gate", map[string]any{"stage": "approval"})
			if err != nil {
				return nil, err
			}
			return graph.State{"choice": fmt.Sprint(value)}, nil
		})
		sg.AddNode("finish", func(_ context.Context, state graph.State) (any, error) {
			return graph.State{graph.StateKeyLastResponse: "CHECKPOINT-RESUMED-" + fmt.Sprint(state["choice"])}, nil
		})
		sg.SetEntryPoint("gate")
		sg.AddEdge("gate", "finish")
		sg.SetFinishPoint("finish")
		compiled, err := sg.Compile()
		if err != nil {
			return fmt.Errorf("compile: %w", err)
		}

		openSaver := func() (*checkpointsqlite.Saver, *sql.DB, error) {
			db, err := sql.Open("sqlite3", dbPath)
			if err != nil {
				return nil, nil, err
			}
			saver, err := checkpointsqlite.NewSaver(db)
			if err != nil {
				_ = db.Close()
				return nil, nil, err
			}
			return saver, db, nil
		}
		saver1, db1, err := openSaver()
		if err != nil {
			return fmt.Errorf("open saver 1: %w", err)
		}
		ga1, err := graphagent.New("checkpoint-sqlite-graph", compiled, graphagent.WithCheckpointSaver(saver1))
		if err != nil {
			return fmt.Errorf("graphagent 1: %w", err)
		}
		r1 := newRunner(t, "checkpoint-sqlite-app", ga1)
		ev1, err := r1.Run(ctx, "u1", sid, model.NewUserMessage("start"),
			append(run.RunOptions(), agent.WithRuntimeState(graph.State{
				graph.CfgKeyLineageID:    lineage,
				graph.CfgKeyCheckpointNS: namespace,
			}))...)
		if err != nil {
			return fmt.Errorf("interrupt run: %w", err)
		}
		run.Consume(ev1)
		cp1, err := ga1.Executor().CheckpointManager().Latest(ctx, lineage, namespace)
		if err != nil || cp1 == nil || !cp1.Checkpoint.IsInterrupted() {
			return evalkit.Failf("sqlite_interrupt_checkpoint", "expected interrupted checkpoint: err=%v", err)
		}
		resumeTaskID := cp1.Checkpoint.InterruptState.TaskID
		checkpointID := cp1.Checkpoint.ID
		if err := r1.Close(); err != nil {
			return fmt.Errorf("close runner 1: %w", err)
		}
		if err := db1.Close(); err != nil {
			return fmt.Errorf("close db 1: %w", err)
		}

		saver2, db2, err := openSaver()
		if err != nil {
			return fmt.Errorf("open saver 2: %w", err)
		}
		t.Cleanup(func() { _ = db2.Close() })
		manager2 := graph.NewCheckpointManager(saver2)
		cp2, err := manager2.Latest(ctx, lineage, namespace)
		run.Assert(evalkit.AssertionResult{
			Name:     "sqlite_checkpoint_survives_restart",
			Passed:   err == nil && cp2 != nil && cp2.Checkpoint.IsInterrupted() && cp2.Checkpoint.ID == checkpointID,
			Expected: "interrupted checkpoint " + checkpointID + " after restart",
			Actual:   checkpointStateSummary(cp2),
			Message:  "the checkpoint payload must round-trip through SQLite",
		})
		ga2, err := graphagent.New("checkpoint-sqlite-graph", compiled, graphagent.WithCheckpointSaver(saver2))
		if err != nil {
			return fmt.Errorf("graphagent 2: %w", err)
		}
		r2 := newRunner(t, "checkpoint-sqlite-app", ga2)
		ev2, err := r2.Run(ctx, "u1", sid, model.NewUserMessage("resume"),
			append(run.RunOptions(), agent.WithRuntimeState(graph.State{
				graph.StateKeyCommand:    &graph.Command{ResumeMap: map[string]any{resumeTaskID: "approved"}},
				graph.CfgKeyLineageID:    lineage,
				graph.CfgKeyCheckpointNS: namespace,
			}))...)
		if err != nil {
			return fmt.Errorf("resume run: %w", err)
		}
		stream := run.Consume(ev2)
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamContains(stream, "CHECKPOINT-RESUMED-approved"))
		return nil
	})
}
