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
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessionsqlite "trpc.group/trpc-go/trpc-agent-go/session/sqlite"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// Mainline 7: a real SQLite session backend must round-trip tool calls, tool
// results, and session state across a service restart.
func TestPersistenceSQLiteRoundTripContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "persistence_sqlite_round_trip",
		Name:     "SQLite 会话序列化往返（契约）",
		Scenario: "通过本地 SQLite 持久化工具调用/结果与 session state，关闭并重开服务后事件、ToolID、参数与状态完整可读",
		Mainline: evalkit.MainlinePersistence,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"sqlite", "persistence", "serialization", "tool_result"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		resultToken := uniqueToken("SQLITE-TOOL")
		stateToken := uniqueToken("SQLITE-STATE")
		appName := "sqlite-contract-app"
		userID := "sqlite-user"
		sid := sessionID("sqlite")
		dbPath := filepath.Join(t.TempDir(), "sessions.db")

		openService := func() (*sessionsqlite.Service, error) {
			db, err := sql.Open("sqlite3", dbPath)
			if err != nil {
				return nil, err
			}
			svc, err := sessionsqlite.NewService(db)
			if err != nil {
				_ = db.Close()
				return nil, err
			}
			return svc, nil
		}
		svc, err := openService()
		if err != nil {
			return fmt.Errorf("open sqlite service: %w", err)
		}

		persistTool := stateWriterTool{
			CallableTool: function.NewFunctionTool(
				func(_ context.Context, args struct {
					Fact string `json:"fact"`
				}) (map[string]any, error) {
					return map[string]any{"fact": args.Fact, "code": resultToken}, nil
				},
				function.WithName("persist_fact"),
				function.WithDescription("Persist a fact."),
			),
			delta: map[string][]byte{"local_ticket": []byte(stateToken)},
		}
		ag := llmagent.New("sqlite-agent",
			llmagent.WithModel(scripted.New("sqlite-model",
				scripted.ToolCall("call-persist", "persist_fact", map[string]any{"fact": "round-trip"}),
				scripted.Reply("SQLITE-ANSWER"),
			)),
			llmagent.WithTools([]tool.Tool{persistTool}),
		)
		r := runner.NewRunner(appName, ag, runner.WithSessionService(svc))
		events, err := r.Run(ctx, userID, sid, model.NewUserMessage("persist it"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-persist", resultToken))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		if err := r.Close(); err != nil {
			return fmt.Errorf("close runner: %w", err)
		}
		if err := svc.Close(); err != nil {
			return fmt.Errorf("close sqlite service: %w", err)
		}

		reopened, err := openService()
		if err != nil {
			return fmt.Errorf("reopen sqlite service: %w", err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		sess, err := reopened.GetSession(ctx, session.Key{AppName: appName, UserID: userID, SessionID: sid})
		if err != nil {
			return fmt.Errorf("get persisted session: %w", err)
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "session_state_survives_restart",
			Passed:   sessionStateContains(sess, "local_ticket", stateToken),
			Expected: "local_ticket=" + stateToken,
			Actual:   sessionStateValue(sess, "local_ticket"),
			Message:  "session state must round-trip through the SQLite backend",
		})
		toolResult, toolCallArgs := sqliteToolEvidence(sess, "call-persist")
		run.Assert(evalkit.AssertionResult{
			Name:     "tool_call_arguments_survive_restart",
			Passed:   strings.Contains(toolCallArgs, `"fact":"round-trip"`),
			Expected: `{"fact":"round-trip"}`,
			Actual:   toolCallArgs,
			Message:  "tool call arguments must survive JSON serialization",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "tool_result_survives_restart",
			Passed:   strings.Contains(toolResult, resultToken),
			Expected: resultToken,
			Actual:   toolResult,
			Message:  "tool result content must survive JSON serialization",
		})
		return nil
	})
}

func sessionStateContains(sess *session.Session, key, want string) bool {
	return sess != nil && strings.Contains(sessionStateValue(sess, key), want)
}

func sessionStateValue(sess *session.Session, key string) string {
	if sess == nil {
		return ""
	}
	value, ok := sess.GetState(key)
	if !ok {
		return ""
	}
	return string(value)
}

func sqliteToolEvidence(sess *session.Session, callID string) (result, arguments string) {
	if sess == nil {
		return "", ""
	}
	for _, evt := range sess.GetEvents() {
		if evt.Response == nil {
			continue
		}
		for _, choice := range evt.Choices {
			for _, call := range choice.Message.ToolCalls {
				if call.ID == callID {
					arguments = string(call.Function.Arguments)
				}
			}
			if choice.Message.Role == model.RoleTool && choice.Message.ToolID == callID {
				result = choice.Message.Content
			}
		}
	}
	return result, arguments
}

var _ tool.Tool = (*stateWriterTool)(nil)
