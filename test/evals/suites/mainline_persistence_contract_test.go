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
	"fmt"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/artifact"
	artifactinmemory "trpc.group/trpc-go/trpc-agent-go/artifact/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	memoryinmemory "trpc.group/trpc-go/trpc-agent-go/memory/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// stateWriterTool implements tool.CallableTool and tool.StateDeltaProvider to
// write app:, user:, session, and temp: scoped keys in a single invocation.
type stateWriterTool struct {
	tool.CallableTool
	delta map[string][]byte
}

func (s stateWriterTool) StateDeltaForInvocation(_ *agent.Invocation, _ string, _ []byte, _ []byte) map[string][]byte {
	out := make(map[string][]byte, len(s.delta))
	for k, v := range s.delta {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

// Mainline 7: StateDelta persistence across all 4 scopes (app:, user:, session,
// temp:) plus real tool/todo session state persistence.
func TestPersistenceStateFourScopesContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "persistence_state_four_scopes",
		Name:         "四层 State 作用域与 Todo 状态持久化（契约）",
		Scenario:     "写入 app:/user:/session/temp: 四层状态与 todo 清单，校验跨轮、跨会话、跨用户可见性边界；temp: 仅在同会话内可见，跨会话/跨用户不残留",
		Mainline:     evalkit.MainlinePersistence,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"state", "scopes", "todo", "persistence"},
		ExpectedRuns: intPtr(4),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		appTok := uniqueToken("APP-VAL")
		userTok := uniqueToken("USER-VAL")
		sessTok := uniqueToken("SESS-VAL")
		tempTok := uniqueToken("TEMP-VAL")

		writer := stateWriterTool{
			CallableTool: function.NewFunctionTool(
				func(_ context.Context, _ struct{}) (map[string]any, error) {
					return map[string]any{"written": true}, nil
				},
				function.WithName("write_scopes"),
				function.WithDescription("Write session and temp state keys via StateDelta."),
			),
			delta: map[string][]byte{
				"local_ticket":                      []byte(sessTok),
				session.StateTempPrefix + "scratch": []byte(tempTok),
			},
		}
		todoTool := todo.New(todo.WithClearOnAllDone(false))
		const agentName = "state-scopes-agent"
		ag := llmagent.New(
			agentName,
			llmagent.WithModel(scripted.New("state-scopes-model",
				// Run 1: write session + temp scopes via StateDelta + todo checklist.
				scripted.ToolCalls(
					scripted.ToolCallSpec{ID: "call-scopes", Name: "write_scopes", Args: map[string]any{}},
					scripted.ToolCallSpec{ID: "call-todo", Name: todo.DefaultToolName, Args: map[string]any{
						"todos": []map[string]any{
							{"id": "1", "content": "Draft config", "activeForm": "Drafting config", "status": "completed"},
							{"id": "2", "content": "Verify config", "activeForm": "Verifying config", "status": "completed"},
						},
					}},
				),
				scripted.Reply("WRITTEN"),
				// Run 2 (same user, same session): verify all 4 scopes rendered.
				scripted.Reply("TURN2"),
				// Run 3 (same user, new session): verify app + user visible, session + temp absent.
				scripted.Reply("DIFF-SESS"),
				// Run 4 (different user, new session): verify only app visible.
				scripted.Reply("DIFF-USER"),
			)),
			llmagent.WithInstruction("APP=[{app:banner?}] USER=[{user:locale?}] SESS=[{local_ticket?}] TEMP=[{temp:scratch?}]"),
			llmagent.WithTools([]tool.Tool{writer, todoTool}),
		)
		const appName = "persistence-scopes-app"
		r, sessions := newRunnerWithSessions(t, appName, ag)
		sess1 := sessionID("scope-s1")
		sess2 := sessionID("scope-s2")
		sess3 := sessionID("scope-s3")

		// Write app: and user: scopes via their owning SessionService APIs.
		if err := sessions.UpdateAppState(ctx, appName, session.StateMap{
			"banner": []byte(appTok),
		}); err != nil {
			return fmt.Errorf("update app state: %w", err)
		}
		if err := sessions.UpdateUserState(ctx, session.UserKey{AppName: appName, UserID: "user-a"}, session.StateMap{
			"locale": []byte(userTok),
		}); err != nil {
			return fmt.Errorf("update user state: %w", err)
		}

		// Run 1: write session + temp state via StateDelta in (user-a, sess1).
		c1, opts1, err := run.NewRun("write_all_scopes")
		if err != nil {
			return err
		}
		ev1, err := r.Run(ctx, "user-a", sess1, model.NewUserMessage("write"), opts1...)
		if err != nil {
			return fmt.Errorf("run 1: %w", err)
		}
		c1.ConsumeContext(ctx, ev1)

		// Scope prefix guard checks on SessionService APIs.
		errUserRejectsTemp := sessions.UpdateUserState(ctx, session.UserKey{AppName: appName, UserID: "user-a"}, session.StateMap{
			session.StateTempPrefix + "bad": []byte("x"),
		})
		errSessRejectsApp := sessions.UpdateSessionState(ctx, session.Key{AppName: appName, UserID: "user-a", SessionID: sess1}, session.StateMap{
			session.StateAppPrefix + "bad": []byte("x"),
		})
		errSessRejectsUser := sessions.UpdateSessionState(ctx, session.Key{AppName: appName, UserID: "user-a", SessionID: sess1}, session.StateMap{
			session.StateUserPrefix + "bad": []byte("x"),
		})

		// Run 2: same user, same session.
		c2, opts2, err := run.NewRun("same_session_turn2")
		if err != nil {
			return err
		}
		c2.CaptureRequests(true)
		ev2, err := r.Run(ctx, "user-a", sess1, model.NewUserMessage("read same session"), opts2...)
		if err != nil {
			return fmt.Errorf("run 2: %w", err)
		}
		c2.ConsumeContext(ctx, ev2)

		// Run 3: same user, different session.
		c3, opts3, err := run.NewRun("same_user_diff_session")
		if err != nil {
			return err
		}
		c3.CaptureRequests(true)
		ev3, err := r.Run(ctx, "user-a", sess2, model.NewUserMessage("read diff session"), opts3...)
		if err != nil {
			return fmt.Errorf("run 3: %w", err)
		}
		c3.ConsumeContext(ctx, ev3)

		// Run 4: different user, different session.
		c4, opts4, err := run.NewRun("diff_user")
		if err != nil {
			return err
		}
		c4.CaptureRequests(true)
		ev4, err := r.Run(ctx, "user-b", sess3, model.NewUserMessage("read diff user"), opts4...)
		if err != nil {
			return fmt.Errorf("run 4: %w", err)
		}
		c4.ConsumeContext(ctx, ev4)

		s1, s2, s3, s4 := c1.Snapshot(), c2.Snapshot(), c3.Snapshot(), c4.Snapshot()
		run.UseSnapshot(evalkit.MergeSnapshots(s1, s2, s3, s4))

		// Verify todo state persisted in sess1.
		persistedSess1 := getSessionOrNil(ctx, sessions, appName, "user-a", sess1)
		items, todoErr := todo.GetTodos(persistedSess1, agentName)
		allCompleted := todoErr == nil && len(items) == 2 &&
			items[0].Status == todo.StatusCompleted && items[1].Status == todo.StatusCompleted
		run.Assert(evalkit.AssertionResult{
			Name:     "todo_state_persisted_completed",
			Passed:   allCompleted,
			Expected: "2 completed todo items",
			Actual:   items,
			Message:  "todo_write StateDelta must persist completed checklist to Session.State",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "scope_prefix_guards_enforced",
			Passed:   errUserRejectsTemp != nil && errSessRejectsApp != nil && errSessRejectsUser != nil,
			Expected: "UpdateUserState rejects temp:; UpdateSessionState rejects app:/user:",
			Actual: map[string]bool{
				"user_rejects_temp": errUserRejectsTemp != nil,
				"sess_rejects_app":  errSessRejectsApp != nil,
				"sess_rejects_user": errSessRejectsUser != nil,
			},
			Message: "SessionService must enforce state scope prefix boundaries",
		})

		// Run 2 (same user, same session): app, user, session, and temp all rendered.
		run.Assert(evalkit.AssertRequestRoleContains(&s2, 0, model.RoleSystem, "APP=["+appTok+"]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s2, 0, model.RoleSystem, "USER=["+userTok+"]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s2, 0, model.RoleSystem, "SESS=["+sessTok+"]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s2, 0, model.RoleSystem, "TEMP=["+tempTok+"]"))

		// Run 3 (same user, different session): app + user present; session + temp absent.
		run.Assert(evalkit.AssertRequestRoleContains(&s3, 0, model.RoleSystem, "APP=["+appTok+"]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s3, 0, model.RoleSystem, "USER=["+userTok+"]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s3, 0, model.RoleSystem, "SESS=[]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s3, 0, model.RoleSystem, "TEMP=[]"))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&s3, sessTok))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&s3, tempTok))

		// Run 4 (different user): app present; user + session + temp absent.
		run.Assert(evalkit.AssertRequestRoleContains(&s4, 0, model.RoleSystem, "APP=["+appTok+"]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s4, 0, model.RoleSystem, "USER=[]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s4, 0, model.RoleSystem, "SESS=[]"))
		run.Assert(evalkit.AssertRequestRoleContains(&s4, 0, model.RoleSystem, "TEMP=[]"))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&s4, userTok))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&s4, sessTok))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&s4, tempTok))
		return nil
	})
}

// Mainline 7: memory written via memory_add in Session 1 must be preloaded
// into RoleSystem on Session 2's first request without calling any memory tool.
func TestPersistenceMemoryPreloadCrossSessionContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "persistence_memory_preload_cross_session",
		Name:     "记忆工具写入与跨会话预加载（契约）",
		Scenario: "会话 1 通过 memory_add 工具写入记忆，会话 2 开启 WithPreloadMemory(-1) 无需调工具即在 RoleSystem 首条请求收到记忆",
		Mainline: evalkit.MainlinePersistence,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"memory", "preload", "cross_session"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		profToken := uniqueToken("PROF")
		svc := memoryinmemory.NewMemoryService()
		t.Cleanup(func() { _ = svc.Close() })

		ag := llmagent.New(
			"mem-preload-agent",
			llmagent.WithModel(scripted.New("mem-preload-model",
				// Session 1: write via real memory_add tool.
				scripted.ToolCall("call-mem-add", "memory_add", map[string]any{
					"memory": "User's preferred Go profiling tool is " + profToken,
					"topics": []string{"preference"},
				}),
				scripted.Reply("SAVED"),
				// Session 2: answer directly from preloaded system prompt with 0 tool calls.
				scripted.Reply("PROFILER:"+profToken),
			)),
			llmagent.WithPreloadMemory(-1),
			llmagent.WithTools(svc.Tools()),
		)
		r := newRunner(t, memoryAppName, ag, runner.WithMemoryService(svc))

		c1, opts1, err := run.NewRun("session1_write")
		if err != nil {
			return err
		}
		ev1, err := r.Run(ctx, memoryUserID, sessionID("mp-s1"), model.NewUserMessage("remember "+profToken), opts1...)
		if err != nil {
			return fmt.Errorf("session 1: %w", err)
		}
		c1.ConsumeContext(ctx, ev1)

		c2, opts2, err := run.NewRun("session2_preload")
		if err != nil {
			return err
		}
		c2.CaptureRequests(true)
		ev2, err := r.Run(ctx, memoryUserID, sessionID("mp-s2"), model.NewUserMessage("what is my profiler?"), opts2...)
		if err != nil {
			return fmt.Errorf("session 2: %w", err)
		}
		c2.ConsumeContext(ctx, ev2)

		snap1, snap2 := c1.Snapshot(), c2.Snapshot()
		run.UseSnapshot(evalkit.MergeSnapshots(snap1, snap2))

		run.Assert(evalkit.AssertToolCount(&snap1, "memory_add", 1))
		run.Assert(evalkit.AssertNoToolCalls(&snap2))
		run.Assert(evalkit.AssertRequestRoleContains(&snap2, 0, model.RoleSystem, profToken))
		return nil
	})
}

// Mainline 7: memory_search returns User A's memory to User A (positive control)
// and leaks zero entries to User B even when both share the exact same sessionID.
func TestPersistenceMemorySearchUserIsolationContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "persistence_memory_search_user_isolation",
		Name:         "记忆工具检索与跨用户同 SessionID 隔离（契约）",
		Scenario:     "关闭预加载：User A 经 memory_search 必能召回秘密（正向对照）；User B 使用相同 sessionID 检索零泄露",
		Mainline:     evalkit.MainlinePersistence,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"memory", "isolation", "search"},
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		secret := uniqueToken("CLUSTER")
		svc := memoryinmemory.NewMemoryService()
		t.Cleanup(func() { _ = svc.Close() })
		if err := svc.AddMemory(ctx, memory.UserKey{AppName: memoryAppName, UserID: "user-alpha"},
			"Deployment cluster codename is "+secret, []string{"infra"}); err != nil {
			return err
		}

		ag := llmagent.New(
			"mem-search-agent",
			llmagent.WithModel(scripted.New("mem-search-model",
				scripted.ToolCall("call-search-a", "memory_search", map[string]any{"query": "cluster codename"}),
				scripted.Reply("FOUND:"+secret),
				scripted.ToolCall("call-search-b", "memory_search", map[string]any{"query": "cluster codename"}),
				scripted.Reply("UNKNOWN"),
			)),
			llmagent.WithPreloadMemory(0),
			llmagent.WithTools(svc.Tools()),
		)
		r := newRunner(t, memoryAppName, ag, runner.WithMemoryService(svc))
		sharedSID := sessionID("shared-mem")

		cA, optsA, err := run.NewRun("user_alpha")
		if err != nil {
			return err
		}
		cA.CaptureRequests(true)
		evA, err := r.Run(ctx, "user-alpha", sharedSID, model.NewUserMessage("lookup cluster"), optsA...)
		if err != nil {
			return fmt.Errorf("user-alpha: %w", err)
		}
		cA.ConsumeContext(ctx, evA)

		cB, optsB, err := run.NewRun("user_beta")
		if err != nil {
			return err
		}
		cB.CaptureRequests(true)
		evB, err := r.Run(ctx, "user-beta", sharedSID, model.NewUserMessage("lookup cluster"), optsB...)
		if err != nil {
			return fmt.Errorf("user-beta: %w", err)
		}
		cB.ConsumeContext(ctx, evB)

		snapA, snapB := cA.Snapshot(), cB.Snapshot()
		run.UseSnapshot(evalkit.MergeSnapshots(snapA, snapB))

		// Positive control: User A retrieves own secret via memory_search.
		run.Assert(evalkit.AssertToolResultInRequest(&snapA, 1, "call-search-a", secret))

		// Negative isolation: User B's tool result, ALL requests, and answer exclude secret.
		run.Assert(evalkit.AssertRequestEvidence(&snapB, 2))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snapB, secret))
		run.Assert(evalkit.AssertionResult{
			Name:     "memory_search_result_omits_secret",
			Passed:   toolResultOf(snapB, "call-search-b") != "" && !strings.Contains(toolResultOf(snapB, "call-search-b"), secret),
			Expected: "non-empty result without the other user's secret",
			Actual:   toolResultOf(snapB, "call-search-b"),
			Message:  "User B's memory_search must return no entry owned by User A",
		})
		return nil
	})
}

// Mainline 7: memory_delete must remove the target memory from the backing
// service and report the deleted ID back to the model.
func TestPersistenceMemoryDeleteContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "persistence_memory_delete_contract",
		Name:     "记忆删除工具闭环（契约）",
		Scenario: "预置一条记忆，脚本调用 memory_delete 指定其 ID：服务端记录被删除，工具结果按 call_id 回填成功消息",
		Mainline: evalkit.MainlinePersistence,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"memory", "delete", "persistence"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		secret := uniqueToken("DELETE-MEM")
		svc := memoryinmemory.NewMemoryService(
			memoryinmemory.WithToolEnabled(memory.DeleteToolName, true),
			memoryinmemory.WithToolExposed(memory.DeleteToolName, true),
		)
		t.Cleanup(func() { _ = svc.Close() })
		userKey := memory.UserKey{AppName: memoryAppName, UserID: "user-delete"}
		if err := svc.AddMemory(ctx, userKey, "Memory to delete "+secret, []string{"cleanup"}); err != nil {
			return err
		}
		entries, err := svc.ReadMemories(ctx, userKey, 10)
		if err != nil || len(entries) != 1 {
			return fmt.Errorf("seed memory: entries=%d err=%v", len(entries), err)
		}
		memoryID := entries[0].ID
		deleteModel := scripted.New("mem-delete-model",
			scripted.ToolCall("call-delete", "memory_delete", map[string]any{"memory_id": memoryID}),
			scripted.Reply("DELETED-"+memoryID),
		)
		ag := llmagent.New("mem-delete-agent",
			llmagent.WithModel(deleteModel),
			llmagent.WithPreloadMemory(0),
			llmagent.WithTools(svc.Tools()),
		)
		r := newRunner(t, memoryAppName, ag, runner.WithMemoryService(svc))
		c, opts, err := run.NewRun("delete_memory")
		if err != nil {
			return err
		}
		c.CaptureRequests(true)
		events, err := r.Run(ctx, "user-delete", sessionID("mem-del"), model.NewUserMessage("delete it"), opts...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := c.ConsumeContext(ctx, events)
		snap := c.Snapshot()
		run.UseSnapshot(snap)

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-delete", memoryID))
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 1))
		after, err := svc.ReadMemories(ctx, userKey, 10)
		run.Assert(evalkit.AssertionResult{
			Name:     "memory_deleted_from_service",
			Passed:   err == nil && len(after) == 0,
			Expected: "0 memories after delete",
			Actual:   fmt.Sprintf("count=%d err=%v", len(after), err),
			Message:  "memory_delete must remove the record from the backing service",
		})
		return nil
	})
}

// Mainline 7: Artifact service saves multiple versions under the same key and
// loads both the latest version (nil) and an explicit earlier version (v0).
func TestPersistenceArtifactVersioningContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "persistence_artifact_versioning",
		Name:     "Artifact 多版本保存与按版本号读回（契约）",
		Scenario: "同名保存两版 Artifact（v0、v1），核验返回版本号递增、ListArtifactKeys、默认读最新 v1 及按版本读回 v0 原始字节",
		Mainline: evalkit.MainlinePersistence,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"artifact", "versioning"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		v0Body := uniqueToken("ART-V0")
		v1Body := uniqueToken("ART-V1")
		const artifactName = "report.txt"
		var savedVersions []int

		artSvc := artifactinmemory.NewService()
		saveTool := function.NewFunctionTool(
			func(tctx context.Context, args struct {
				Content string `json:"content"`
			}) (map[string]any, error) {
				toolCtx, err := agent.NewToolContext(tctx)
				if err != nil {
					return nil, err
				}
				ver, err := toolCtx.SaveArtifact(artifactName, &artifact.Artifact{
					Data:     []byte(args.Content),
					MimeType: "text/plain",
				})
				if err != nil {
					return nil, err
				}
				savedVersions = append(savedVersions, ver)
				return map[string]any{"name": artifactName, "version": ver}, nil
			},
			function.WithName("save_report"),
			function.WithDescription("Save report artifact."),
		)

		ag := llmagent.New(
			"artifact-contract-agent",
			llmagent.WithModel(scripted.New("artifact-model",
				scripted.ToolCall("call-v0", "save_report", map[string]any{"content": v0Body}),
				scripted.ToolCall("call-v1", "save_report", map[string]any{"content": v1Body}),
				scripted.Reply("SAVED-2-VERSIONS"),
			)),
			llmagent.WithTools([]tool.Tool{saveTool}),
		)
		const appName = "artifact-contract-app"
		r := newRunner(t, appName, ag, runner.WithArtifactService(artSvc))
		sid := sessionID("art")

		ev, err := r.Run(ctx, "u1", sid, model.NewUserMessage("save v0 and v1"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		run.Consume(ev)

		sessInfo := artifact.SessionInfo{AppName: appName, UserID: "u1", SessionID: sid}
		keys, listErr := artSvc.ListArtifactKeys(ctx, sessInfo)
		latest, latestErr := artSvc.LoadArtifact(ctx, sessInfo, artifactName, nil)
		v0 := 0
		loadedV0, v0Err := artSvc.LoadArtifact(ctx, sessInfo, artifactName, &v0)

		run.Assert(evalkit.AssertionResult{
			Name:     "artifact_versions_increment_from_zero",
			Passed:   len(savedVersions) == 2 && savedVersions[0] == 0 && savedVersions[1] == 1,
			Expected: "[0 1]",
			Actual:   savedVersions,
			Message:  "SaveArtifact must return 0-based incrementing version numbers",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "artifact_key_listed_once",
			Passed:   listErr == nil && len(keys) == 1 && keys[0] == artifactName,
			Expected: []string{artifactName},
			Actual:   keys,
			Message:  "ListArtifactKeys must list the artifact name once across versions",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "artifact_latest_returns_v1",
			Passed:   latestErr == nil && latest != nil && string(latest.Data) == v1Body && latest.MimeType == "text/plain",
			Expected: v1Body,
			Actual:   fmt.Sprintf("err=%v data=%q", latestErr, artifactData(latest)),
			Message:  "LoadArtifact with nil version must return the latest version (v1)",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "artifact_explicit_v0_returns_v0",
			Passed:   v0Err == nil && loadedV0 != nil && string(loadedV0.Data) == v0Body && loadedV0.MimeType == "text/plain",
			Expected: v0Body,
			Actual:   fmt.Sprintf("err=%v data=%q", v0Err, artifactData(loadedV0)),
			Message:  "LoadArtifact with explicit version 0 must return v0 bytes intact",
		})
		return nil
	})
}

func artifactData(a *artifact.Artifact) string {
	if a == nil {
		return ""
	}
	return string(a.Data)
}
