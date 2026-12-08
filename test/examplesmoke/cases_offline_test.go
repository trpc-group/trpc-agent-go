//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package examplesmoke

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func graphDAGEngine(t *testing.T, f fixture) {
	out := f.execute(t, "graph/dag_engine", "", "-engine", "both")
	if !dagEngineCompared(out) {
		t.Fatalf("expected both BSP (barrier before fast_b_next) and DAG (fast_b_next before slow_a end) execution:\n%s", f.diagnostic([]byte(out)))
	}
}

func dagEngineCompared(out string) bool {
	if strings.Contains(out, "ERROR") || strings.Contains(out, "failed") {
		return false
	}
	bsp, dag, ok := strings.Cut(out, "engine=dag start")
	if !ok || !strings.Contains(bsp, "engine=bsp done") || !strings.Contains(dag, "engine=dag done") {
		return false
	}
	bspSlowEnd := strings.Index(bsp, "slow_a end")
	bspFastNext := strings.Index(bsp, "fast_b_next start")
	dagSlowEnd := strings.Index(dag, "slow_a end")
	dagFastNext := strings.Index(dag, "fast_b_next start")
	return bspSlowEnd >= 0 && bspFastNext > bspSlowEnd &&
		dagFastNext >= 0 && dagSlowEnd > dagFastNext
}

func graphNodeCache(t *testing.T, f fixture) {
	out := f.execute(t, "graph/nodecache", "7\n7\nexit\n", "-ttl", "60")
	turns := strings.Split(out, "👤 Enter integer: ")
	if len(turns) < 3 {
		t.Fatalf("expected two interactive turns in graph/nodecache:\n%s", f.diagnostic([]byte(out)))
	}
	if strings.Contains(turns[1], "✅ Cache hit: skipped node function") {
		t.Fatalf("first invocation should not be a cache hit:\n%s", f.diagnostic([]byte(out)))
	}
	if !strings.Contains(turns[2], "✅ Cache hit: skipped node function") {
		t.Fatalf("second identical input must hit node cache:\n%s", f.diagnostic([]byte(out)))
	}
}

func graphStaticInterrupt(t *testing.T, f fixture) {
	out := f.execute(t, "graph/static_interrupt", "", "-lineage", "smoke-static-int")
	m1 := regexp.MustCompile(`(?m)^Interrupt #1: node=middle key=static_interrupt_before:middle checkpoint=(\S+)$`).FindStringSubmatch(out)
	m2 := regexp.MustCompile(`(?m)^Interrupt #2: node=middle key=static_interrupt_after:middle checkpoint=(\S+)$`).FindStringSubmatch(out)
	if !strings.Contains(out, "Lineage: smoke-static-int") || m1 == nil || m2 == nil || m1[1] == m2[1] ||
		!strings.Contains(out, "Final order: [start middle end]") {
		t.Fatalf("expected two distinct static interrupts and final order [start middle end]:\n%s", f.diagnostic([]byte(out)))
	}
}

func graphTimeTravel(t *testing.T, f fixture) {
	out := f.execute(t, "graph/time_travel_edit_state", "")
	for _, want := range []string{
		"Base checkpoint:",
		"Before edit: counter=",
		"Updated checkpoint:",
		"After edit: counter=",
		"Done.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in graph/time_travel_edit_state output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	mBefore := regexp.MustCompile(`Before edit: counter=(\S+)`).FindStringSubmatch(out)
	mAfter := regexp.MustCompile(`After edit: counter=(\S+)`).FindStringSubmatch(out)
	if mBefore == nil || mAfter == nil || mBefore[1] == mAfter[1] {
		t.Fatalf("expected counter to change after time-travel state edit:\n%s", f.diagnostic([]byte(out)))
	}
}

func graphStreamMode(t *testing.T, f fixture) {
	out := f.execute(t, "graph/stream_mode", "")
	if !streamModeVerified(out) {
		t.Fatalf("expected streamed incremental chunks before (final) and runner.completion in graph/stream_mode:\n%s", f.diagnostic([]byte(out)))
	}
}

func streamModeVerified(out string) bool {
	beforeFinal, afterFinal, ok := strings.Cut(out, "\n(final) Toy stream: hello\n")
	if !ok {
		return false
	}
	return strings.TrimSpace(beforeFinal) == "Toy stream: hello" &&
		strings.Contains(afterFinal, "[runner.completion]")
}

func graphMultiEnds(t *testing.T, f fixture) {
	outApprove := f.execute(t, "graph/multiends", "", "-choice", "approve")
	outReject := f.execute(t, "graph/multiends", "", "-choice", "reject")
	if !strings.Contains(outApprove, "✅ Finished. path=approved, result=completed via approved") {
		t.Fatalf("expected approved branch result:\n%s", f.diagnostic([]byte(outApprove)))
	}
	if !strings.Contains(outReject, "✅ Finished. path=rejected, result=completed via rejected") {
		t.Fatalf("expected rejected branch result:\n%s", f.diagnostic([]byte(outReject)))
	}
}

func graphAgentStateHandoff(t *testing.T, f fixture) {
	tag := randomSmokeToken(t, "HANDOFF")
	out := f.execute(t, "graph/agent_state_handoff", "", "-input", tag)
	if !agentStateHandoffVerified(out, tag) {
		t.Fatalf("expected exact child state value and parent final response for %s:\n%s", tag, f.diagnostic([]byte(out)))
	}
}

func agentStateHandoffVerified(out, tag string) bool {
	if strings.Contains(out, "failed") || strings.Contains(out, "ERROR") {
		return false
	}
	return strings.Contains(out, "Value from child (via state): computed: "+tag+"\n") &&
		strings.Contains(out, "Final response: parent received: computed: "+tag+"\n")
}

func graphExecutionTrace(t *testing.T, f fixture) {
	out := f.execute(t, "graph/execution_trace", "")
	for _, want := range []string{
		"GraphAgent execution trace",
		"Root Agent:",
		"Status: completed",
		"Step order",
		"predecessors: (root)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in graph/execution_trace output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	m := regexp.MustCompile(`Step Count: (\d+)`).FindStringSubmatch(out)
	if m == nil || m[1] == "0" {
		t.Fatalf("expected positive Step Count in graph/execution_trace:\n%s", f.diagnostic([]byte(out)))
	}
}

func graphCallOptionsGenCfg(t *testing.T, f fixture) {
	out := f.execute(t, "graph/call_options_generation_config", "")
	run1, run2, ok := strings.Cut(out, "Run 2: with call options (per-run overrides)")
	if !ok || !strings.Contains(run1, "[parent_llm] max_tokens=<nil> temperature=0.8 ") ||
		!strings.Contains(run1, "[llm] max_tokens=<nil> temperature=0.7 ") ||
		!strings.Contains(run2, "[parent_llm] max_tokens=111 temperature=0.2 ") ||
		!strings.Contains(run2, "[llm] max_tokens=222 temperature=0 ") {
		t.Fatalf("expected Run 1 defaults and Run 2 overrides output:\n%s", f.diagnostic([]byte(out)))
	}
}

func pluginErrorMessage(t *testing.T, f fixture) {
	out := f.execute(t, "plugin/errormessage", "")
	if !errorMessageRewritten(out) {
		t.Fatalf("expected [1] default fallback and [2] custom rewritten error message:\n%s", f.diagnostic([]byte(out)))
	}
}

func errorMessageRewritten(out string) bool {
	if strings.Contains(out, "run failed:") {
		return false
	}
	before, after, ok := strings.Cut(out, "[2] Runner with errormessage plugin")
	if !ok || !strings.Contains(before, "[1] Runner without errormessage plugin") {
		return false
	}
	return strings.Contains(before, "Visible Content     : An error occurred during execution.") &&
		strings.Contains(after, "Visible Content     : 本次执行已按策略停止，请稍后再试。")
}

func pluginIdentity(t *testing.T, f fixture) {
	out := f.execute(t, "plugin/identity", "")
	if !identityInjected(out) {
		t.Fatalf("expected [1] empty identity baseline and [2] injected headers/env vars:\n%s", f.diagnostic([]byte(out)))
	}
}

func identityInjected(out string) bool {
	if strings.Contains(out, "run failed:") {
		return false
	}
	before, after, ok := strings.Cut(out, "[2] Tools invoked with the identity plugin enabled.")
	if !ok || !strings.Contains(before, "[1] Tools invoked without the identity plugin.") {
		return false
	}
	return !strings.Contains(before, "Authorization=Bearer demo-token-for-alice") &&
		!strings.Contains(before, "USER_ACCESS_TOKEN=demo-token-for-alice") &&
		strings.Contains(after, "Authorization=Bearer demo-token-for-alice") &&
		strings.Contains(after, "X-User-Id=alice") &&
		strings.Contains(after, "USER_ACCESS_TOKEN=demo-token-for-alice") &&
		strings.Contains(after, "USER_ID=alice")
}

func sessionExternalization(t *testing.T, f fixture) {
	out := f.execute(t, "session/externalization", "")
	if strings.Contains(out, "session externalization example failed:") {
		t.Fatalf("session/externalization reported a failure:\n%s", f.diagnostic([]byte(out)))
	}
	first, rest, ok := strings.Cut(out, "Persisted session event:")
	if !ok {
		t.Fatalf("expected first model request and persisted session views:\n%s", f.diagnostic([]byte(out)))
	}
	persisted, second, ok := strings.Cut(rest, "Second model request after hydrate:")
	if !ok {
		t.Fatalf("expected a hydrated second model request view:\n%s", f.diagnostic([]byte(out)))
	}
	for _, want := range []string{
		"Step 1: enable session content externalization",
		"Step 2: first user turn stores compact session content",
		"Step 3: second user turn hydrates history for model request",
		"First model request:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in session/externalization output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	if imageBytesLen(first) == 0 || !strings.Contains(first, "- file data URL present: true") || !strings.Contains(first, "- contains ContentRef: false") {
		t.Fatalf("expected the first model request to carry inline image/file content:\n%s", f.diagnostic([]byte(first)))
	}
	for _, want := range []string{
		"- image bytes len: 0",
		"- image artifact ref: artifact://",
		"- file URL len: 0",
		"- file artifact ref: artifact://",
	} {
		if !strings.Contains(persisted, want) {
			t.Fatalf("expected %q in persisted session view:\n%s", want, f.diagnostic([]byte(persisted)))
		}
	}
	if imageBytesLen(second) == 0 || !strings.Contains(second, "- contains ContentRef: false") {
		t.Fatalf("expected the second model request to hydrate inline image content:\n%s", f.diagnostic([]byte(second)))
	}
}

func imageBytesLen(section string) int {
	m := regexp.MustCompile(`- image bytes len: (\d+)`).FindStringSubmatch(section)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func taskRunExample(t *testing.T, f fixture) {
	storePath := filepath.Join(f.dir, "taskrun-store.json")
	out := f.execute(t, "taskrun", "", "-store", storePath)
	runMatch := regexp.MustCompile(`(?m)^spawned run: (\S+)$`).FindStringSubmatch(out)
	if runMatch == nil || !regexp.MustCompile(`(?m)^status: completed$`).MatchString(out) || !regexp.MustCompile(`(?m)^result: \S+`).MatchString(out) {
		t.Fatalf("expected spawned run ID, completed status, and non-empty result:\n%s", f.diagnostic([]byte(out)))
	}
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read persisted taskrun store %s: %v", storePath, err)
	}
	var store struct {
		Runs []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(raw, &store); err != nil {
		t.Fatalf("parse persisted taskrun store %s: %v (raw=%q)", storePath, err, string(raw))
	}
	for _, run := range store.Runs {
		if run.ID == runMatch[1] && run.Status == "completed" {
			return
		}
	}
	t.Fatalf("expected persisted store %s to contain run %s with status completed (raw=%q)", storePath, runMatch[1], string(raw))
}

func skillLoadMode(t *testing.T, f fixture) {
	skillsRoot := filepath.Join(f.exampleDir(t, "skillloadmode"), "skills")
	out := f.execute(t, "skillloadmode", "", "-mode", "turn", "-skills-root", skillsRoot)
	first, second, ok := strings.Cut(out, "Turn 2: no tool calls (observe auto-clearing)")
	const loaded = "temp:skill:loaded_by_agent:skillloadmode-agent/demo-skill = "
	if !ok || !strings.Contains(first, "skill_load id=") || !strings.Contains(first, loaded+"1\n") ||
		strings.Contains(second, "skill_load id=") || !strings.Contains(second, loaded+"<cleared>\n") {
		t.Fatalf("expected demo-skill loaded on turn one and cleared on turn two:\n%s", f.diagnostic([]byte(out)))
	}
}

func skillToolProfile(t *testing.T, f fixture) {
	skillsRoot := filepath.Join(f.exampleDir(t, "skilltoolprofile"), "skills")
	out := f.execute(t, "skilltoolprofile", "", "-profile", "knowledge_only", "-skills-root", skillsRoot)
	for _, want := range []string{
		"Profile: knowledge_only",
		"Registered skill tools:",
		"  - skill_load",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in skilltoolprofile output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
	if strings.Contains(out, "  - skill_run") || strings.Contains(out, "  - workspace_exec") {
		t.Fatalf("knowledge_only profile must not expose execution tools:\n%s", f.diagnostic([]byte(out)))
	}
}

func knowledgeChunking(t *testing.T, f fixture) {
	inputFile := filepath.Join(f.exampleDir(t, "knowledge"), "exampledata", "file", "llm.md")
	out := f.execute(t, "knowledge/chunking/cmd", "", "-input", inputFile)
	if !knowledgeChunkingVerified(out) {
		t.Fatalf("expected positive chunk counts and document previews for both Source default and Custom strategy:\n%s", f.diagnostic([]byte(out)))
	}
}

func knowledgeChunkingVerified(out string) bool {
	if !strings.Contains(out, "Input:") {
		return false
	}
	_, rest, ok1 := strings.Cut(out, "\nSource default\n")
	if !ok1 {
		return false
	}
	defaultSec, customSec, ok2 := strings.Cut(rest, "\nCustom strategy\n")
	if !ok2 {
		return false
	}
	positiveChunks := regexp.MustCompile(`chunks: [1-9]\d*`)
	chunkHeader := regexp.MustCompile(`Chunk 1/[1-9]\d*`)
	return positiveChunks.MatchString(defaultSec) &&
		chunkHeader.MatchString(defaultSec) &&
		strings.Contains(defaultSec, "Large Language Model") &&
		positiveChunks.MatchString(customSec) &&
		chunkHeader.MatchString(customSec) &&
		strings.Contains(customSec, "Large Language Model")
}

func a2aErrorHandling(t *testing.T, f fixture) {
	addr := reserveLocalAddr(t)
	out := f.execute(t, "a2aagent/error_handling", "", "-host", addr)
	if !strings.Contains(out, "REMOTE_VALIDATION_FAILED") || !strings.Contains(out, "assistant content events:") {
		t.Fatalf("expected structured A2A error code REMOTE_VALIDATION_FAILED:\n%s", f.diagnostic([]byte(out)))
	}
}
